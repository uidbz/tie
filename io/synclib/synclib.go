// Package synclib replicates one tie filehost's blob store into another's
// (ADR-0001 P1, the blob half of #159): a set difference computed with the
// read-side primitives (Keys paging plus Has batching), then ordinary
// content-addressed uploads of what the target is missing.
//
// Blobs are immutable, so the diff can be re-run any time and a concurrent
// change on either side costs at most one round: a blob reaped from the source
// mid-run surfaces as a clean "vanished" error, and a blob added to the source
// is caught by the next run. Retention is not replicated by the primitives
// themselves — the ADR requires the replicator to set it on the target
// explicitly, so each missing blob's expiry is read from the source and
// carried over as the upload's Tie-Retention header.
package synclib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/uidbz/tie/io/fhclient"
)

const (
	// DefaultBatch is the Has batch size and Keys page size when the caller
	// does not pick one.
	DefaultBatch = 1000
	// maxBatch is the filehost's own cap: POST /-/has refuses more than
	// 10000 hashes and GET /-/keys clamps the limit to the same number.
	maxBatch = 10000
	// maxCarryDuration bounds the expiry difference expressed as a
	// Tie-Retention duration. Anything beyond this is indistinguishable from
	// permanent for any reaper, and a bigger literal would be a string
	// time.ParseDuration refuses near the Duration limit.
	maxCarryDuration = 250 * 365 * 24 * time.Hour
)

// Options tunes one sync run. The zero value is the standard run.
type Options struct {
	// Batch is both the Keys page size and the Has batch size, clamped to
	// [1, 10000]. Zero selects DefaultBatch.
	Batch int
	// DryRun computes and reports the difference — including the bytes a
	// push would move — without fetching or uploading anything.
	DryRun bool
	// Now supplies the clock used to turn an absolute source expiry into the
	// relative Tie-Retention duration the target expects. Nil selects
	// time.Now; tests substitute a fixed clock.
	Now func() time.Time
}

// Summary is what one Sync run did (or, with DryRun, would do).
type Summary struct {
	// Store is the store name the run addressed ("" = the default store).
	Store string
	// Scanned counts the source keys the run walked.
	Scanned int
	// Missing counts the scanned keys the target did not hold.
	Missing int
	// Pushed counts the uploads actually sent (0 with DryRun).
	Pushed int
	// Bytes is the blob size pushed, or the size a dry run planned to push.
	Bytes int64
	// Failed lists blobs that could not be copied but did not stop the run:
	// the source's bytes no longer match their address (rot the source's
	// scrub has not quarantined yet), or the source reaped the blob between
	// listing and fetching it. Sync returns an error when this is non-empty,
	// after copying everything else.
	Failed []Failure
}

// Failure is one blob a run skipped, and why.
type Failure struct {
	Hash string
	Err  error
}

// ErrIncomplete is wrapped by Sync's error when the run finished but skipped
// blobs (Summary.Failed).
var ErrIncomplete = errors.New("synclib: some blobs could not be copied")

// Sync makes the target hold every blob the source's store holds. src and dst
// are fhclient clients for the two filehosts (with credentials in their
// http.Client if the endpoints require auth). The store is named by
// src.Store on the source side and must match dst.Store on the target side;
// empty means each filehost's default store.
//
// Keys arrive in ascending order and every push follows that order, so a run
// is deterministic given an unchanged source. A blob that the source listed
// but no longer serves by the time it is fetched returns an error wrapping
// fhclient.ErrNotFound — a reaper race, not a panic, and the next run's diff
// simply leaves it out.
func Sync(ctx context.Context, src, dst *fhclient.Client, opts Options) (Summary, error) {
	store := src.Store
	if store == "" && dst.Store != "" {
		return Summary{}, fmt.Errorf("synclib: target names store %q but source names no store", dst.Store)
	}
	if store != "" && dst.Store != "" && dst.Store != store {
		return Summary{}, fmt.Errorf("synclib: source store %q and target store %q differ; a store syncs to the same-named store", store, dst.Store)
	}
	batch := opts.Batch
	switch {
	case batch <= 0:
		batch = DefaultBatch
	case batch > maxBatch:
		batch = maxBatch
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	sum := Summary{Store: store}
	var cursor string
	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		// The listing is the endpoint's documented point-in-time walk:
		// paging is stable, but the run never claims more than it saw.
		page, err := src.Keys(ctx, store, cursor, batch)
		if err != nil {
			return sum, fmt.Errorf("synclib: listing source store %q: %w", store, err)
		}
		sum.Scanned += len(page.Keys)
		for chunk := range slices.Chunk(page.Keys, batch) {
			_, absent, err := dst.Has(ctx, chunk)
			if err != nil {
				return sum, fmt.Errorf("synclib: probing target store %q: %w", store, err)
			}
			for _, hash := range absent {
				if opts.DryRun {
					// Size only: a blob reaped from the source between the
					// listing and this stat is gone, and a dry run must not
					// plan a push for it.
					exists, size, err := src.StatContext(ctx, hash)
					if err != nil {
						return sum, fmt.Errorf("synclib: sizing %s: %w", hash, err)
					}
					if !exists {
						continue
					}
					sum.Missing++
					sum.Bytes += size
					continue
				}
				n, err := push(ctx, src, dst, store, hash, now)
				if err != nil {
					// One bad or vanished blob must not stall a backup of
					// everything after it in hash order: note it and go on.
					// Anything else (the target refusing, the network) still
					// ends the run.
					if errors.Is(err, fhclient.ErrChecksumMismatch) || errors.Is(err, fhclient.ErrNotFound) {
						sum.Failed = append(sum.Failed, Failure{Hash: hash, Err: err})
						continue
					}
					return sum, err
				}
				sum.Missing++
				sum.Pushed++
				sum.Bytes += n
			}
		}
		if page.Next == "" {
			if len(sum.Failed) > 0 {
				// Wrap the first cause too, so callers can still tell a reaper
				// race (fhclient.ErrNotFound) from rot (ErrChecksumMismatch).
				return sum, fmt.Errorf("%w: %d skipped (first: %s: %w)", ErrIncomplete, len(sum.Failed), sum.Failed[0].Hash, sum.Failed[0].Err)
			}
			return sum, nil
		}
		if page.Next == cursor { // defensive: a non-advancing cursor would hang
			return sum, fmt.Errorf("synclib: cursor %q did not advance", cursor)
		}
		cursor = page.Next
	}
}

// push copies one blob from src to dst and returns the bytes written. The
// target re-hashes the body against the claimed address (a mismatch is a 40x
// upload error), so transit corruption cannot land under the wrong address;
// the source's retention is carried over explicitly so the target's reaper
// sees the same deadline the source set.
func push(ctx context.Context, src, dst *fhclient.Client, store, hash string, now func() time.Time) (int64, error) {
	ret, err := src.RetentionContext(ctx, hash)
	if err != nil {
		return 0, fmt.Errorf("synclib: reading source retention for %s: %w", hash, err)
	}
	body, size, err := src.GetContentContext(ctx, hash)
	if err != nil {
		if errors.Is(err, fhclient.ErrNotFound) {
			// Keys listed it, Has said the target lacked it, and the source
			// reaped it in between. Clean error, not a panic.
			return 0, fmt.Errorf("synclib: source blob %s vanished mid-sync (listed, then gone at fetch): %w", hash, err)
		}
		return 0, fmt.Errorf("synclib: fetching %s: %w", hash, err)
	}
	defer body.Close()

	counter := &countingReader{r: body}
	got, err := dst.PutContext(ctx, hash, counter, size, fhclient.PutOptions{
		Store:     store,
		Retention: retentionHeader(ret.ExpiresAt, now()),
	})
	if err != nil {
		return 0, fmt.Errorf("synclib: pushing %s: %w", hash, err)
	}
	if got != hash {
		return 0, fmt.Errorf("synclib: target answered %q for content address %q", got, hash)
	}
	return counter.n, nil
}

// retentionHeader turns the source's absolute expiry into the relative
// Tie-Retention duration the target expects. Permanent (0) is sent as the
// literal "infinite" rather than omitted, so a target store's
// DefaultRetention cannot quietly stamp replicated blobs with a local
// policy. An expiry that has already passed is carried as-is (a negative
// duration): the source still serves the blob, the target mirrors it, and the
// target's own reaper removes it — mirroring the source rather than silently
// skipping data the source publishes.
func retentionHeader(expiresAt int64, now time.Time) string {
	if expiresAt <= 0 {
		return "infinite"
	}
	d := time.Unix(expiresAt, 0).Sub(now).Round(time.Second)
	if d >= maxCarryDuration {
		return "infinite"
	}
	return d.String()
}

// countingReader tallies the bytes read, so the summary can report the real
// transfer size when the source omitted a Content-Length (-1).
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
