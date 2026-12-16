package main

// Scrub: the filehost re-reads its own bytes and checks them against their
// content address, so bit rot is found while a good copy still exists
// elsewhere (the backup filehost).
//
// A pass walks every online branch in hash order, a page at a time, hashing
// each blob through a rate-limited reader (ScrubBandwidthMB) so serving is not
// starved. A blob whose bytes no longer hash to its name is moved, under the
// retention lock, to <branch>/.quarantine/<hash>: from then on it is simply
// missing, so every read answers 404 rather than corrupt bytes, and healing
// is an ordinary replication from the backup (`tie sync-blobs --from <backup>
// --to <this filehost>`), whose upload re-verifies the hash. The retention
// entry is kept, so a healed blob keeps its expiry. Quarantined files are
// never deleted by the filehost; an operator removes them after healing.
//
// Progress is saved per branch in .tie-scrub.json after every page, so a
// restart resumes the pass where it stopped instead of starting over.
//
// While a quarantined blob is a directory manifest that has not been healed,
// the reaper does not sweep: the manifest's children are unprotected until it
// is readable again (see reapOnce).

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/uidbz/tie/metadata"
)

const (
	// quarantineDirName holds blobs that failed the scrub, per branch.
	quarantineDirName = ".quarantine"
	// scrubStateName is the per-branch scrub progress file.
	scrubStateName = ".tie-scrub.json"
	// scrubPage is how many blobs a pass checks between progress saves.
	scrubPage = 500
	// defaultScrubBandwidthMB is the read rate when ScrubBandwidthMB is unset.
	defaultScrubBandwidthMB = 20
)

// scrubState is one branch's progress, persisted in .tie-scrub.json.
type scrubState struct {
	// PassStarted is when the current (or last) pass began; zero before the
	// first pass.
	PassStarted time.Time `json:"pass_started"`
	// Cursor is the last hash checked in the current pass ("" = from the
	// start; meaningless once Complete).
	Cursor string `json:"cursor"`
	// Complete is set when the pass reached the end of the branch.
	Complete bool `json:"complete"`
	// LastComplete is when the last full pass finished.
	LastComplete time.Time `json:"last_complete"`
	// Checked, Corrupt and Unreadable count the current pass.
	Checked    int64 `json:"checked"`
	Corrupt    int64 `json:"corrupt"`
	Unreadable int64 `json:"unreadable"`
}

// scrubber runs the scrub passes; nil when scrubbing is disabled.
type scrubber struct {
	srv      *server
	interval time.Duration // a new pass starts this long after the last began
	rate     int64         // bytes per second; <= 0 = unlimited

	mu    sync.Mutex
	state map[*branch]*scrubState
}

func newScrubber(srv *server, interval time.Duration, bandwidthMB float64) *scrubber {
	sc := &scrubber{srv: srv, interval: interval, rate: int64(bandwidthMB * 1e6), state: map[*branch]*scrubState{}}
	for _, st := range srv.stores {
		for _, b := range st.branches {
			if b.online {
				sc.state[b] = loadScrubState(b.path)
			}
		}
	}
	return sc
}

func loadScrubState(root string) *scrubState {
	s := &scrubState{}
	if data, err := os.ReadFile(filepath.Join(root, scrubStateName)); err == nil {
		if err := json.Unmarshal(data, s); err != nil {
			slog.Warn("scrub: unreadable progress file; starting a new pass", "branch", root, "err", err)
			*s = scrubState{}
		}
	}
	return s
}

func saveScrubState(root string, s scrubState) {
	data, err := json.MarshalIndent(s, "", "  ")
	if err == nil {
		err = writeFileAtomic(filepath.Join(root, scrubStateName), append(data, '\n'), 0644)
	}
	if err != nil {
		slog.Error("scrub: saving progress", "branch", root, "err", err)
	}
}

// snapshot returns a copy of a branch's state (zero when unknown).
func (sc *scrubber) snapshot(b *branch) scrubState {
	if sc == nil {
		return scrubState{}
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if s := sc.state[b]; s != nil {
		return *s
	}
	return scrubState{}
}

// start runs passes forever in the background: each branch resumes an
// unfinished pass at once, and a finished branch starts its next pass
// interval after the last one began.
func (sc *scrubber) start() {
	go func() {
		for {
			sc.runDue(time.Now())
			time.Sleep(time.Minute)
		}
	}()
}

// runDue scrubs every branch whose pass is unfinished or due.
func (sc *scrubber) runDue(now time.Time) {
	for _, st := range sc.srv.stores {
		for _, b := range st.branches {
			if !b.online {
				continue
			}
			s := sc.snapshot(b)
			if s.Complete && now.Sub(s.PassStarted) < sc.interval {
				continue
			}
			sc.scrubBranch(st, b, now)
		}
	}
}

// scrubBranch runs (or resumes) one pass over b to the end.
func (sc *scrubber) scrubBranch(st *blobStore, b *branch, now time.Time) {
	sc.mu.Lock()
	s := sc.state[b]
	if s == nil {
		s = &scrubState{}
		sc.state[b] = s
	}
	if s.Complete || s.PassStarted.IsZero() {
		*s = scrubState{PassStarted: now, LastComplete: s.LastComplete}
		slog.Info("scrub: pass started", "store", st.name, "branch", b.path)
	}
	cursor := s.Cursor
	sc.mu.Unlock()

	for {
		keys, more, err := listKeysAfter(b.path, cursor, scrubPage)
		if err != nil {
			slog.Error("scrub: listing branch", "branch", b.path, "err", err)
			return
		}
		for _, h := range keys {
			res := sc.checkBlob(st, b, h)
			sc.mu.Lock()
			s.Cursor = h
			switch res {
			case scrubOK:
				s.Checked++
			case scrubCorrupt:
				s.Checked++
				s.Corrupt++
			case scrubUnreadable:
				s.Unreadable++
			}
			sc.mu.Unlock()
		}
		if len(keys) > 0 {
			cursor = keys[len(keys)-1]
		}
		sc.mu.Lock()
		if !more {
			s.Complete, s.LastComplete = true, time.Now()
		}
		snap := *s
		sc.mu.Unlock()
		saveScrubState(b.path, snap)
		if !more {
			slog.Info("scrub: pass complete", "store", st.name, "branch", b.path,
				"checked", snap.Checked, "corrupt", snap.Corrupt, "unreadable", snap.Unreadable,
				"took", time.Since(snap.PassStarted).Round(time.Second))
			return
		}
	}
}

type scrubResult int

const (
	scrubOK         scrubResult = iota
	scrubGone                   // removed (reaped) while the pass ran
	scrubCorrupt                // hashed to something else; quarantined
	scrubUnreadable             // a read error; left in place and logged
)

// checkBlob hashes one blob and quarantines it when the bytes do not match.
func (sc *scrubber) checkBlob(st *blobStore, b *branch, hash string) scrubResult {
	p, err := PathFromHash(b.path, hash)
	if err != nil {
		return scrubGone
	}
	got, err := hashFile(p, sc.rate)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return scrubGone
	case err != nil:
		slog.Error("scrub: blob unreadable (disk error?); left in place", "store", st.name, "branch", b.path, "hash", hash, "err", err)
		return scrubUnreadable
	case got == hash:
		return scrubOK
	}
	if err := quarantine(st, b, hash, p); err != nil {
		slog.Error("scrub: corrupt blob could not be quarantined", "store", st.name, "branch", b.path, "hash", hash, "err", err)
	} else {
		slog.Error("scrub: corrupt blob quarantined; heal it from a backup with tie sync-blobs",
			"store", st.name, "branch", b.path, "hash", hash, "hashes_to", got)
	}
	return scrubCorrupt
}

// quarantine moves a corrupt blob out of the shard tree. It holds the
// retention lock, the same one dedup claims and the sweep take, so neither
// sees the blob half-moved.
func quarantine(st *blobStore, b *branch, hash, path string) error {
	st.retention.mu.Lock()
	defer st.retention.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	qdir := filepath.Join(b.path, quarantineDirName)
	if err := os.MkdirAll(qdir, 0755); err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(qdir, hash)); err != nil {
		return err
	}
	b.blobs.Add(-1)
	b.bytes.Add(-info.Size())
	pruneShardDirs(b.path, path)
	return nil
}

// hashFile returns the content address of a file, reading at most rate bytes
// per second (rate <= 0: as fast as the disk goes).
func hashFile(path string, rate int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h, err := metadata.NewHash()
	if err != nil {
		return "", err
	}
	var r io.Reader = f
	if rate > 0 {
		r = &throttledReader{r: f, rate: rate, start: time.Now()}
	}
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// throttledReader caps the average read rate by sleeping when it runs ahead.
type throttledReader struct {
	r     io.Reader
	rate  int64
	start time.Time
	n     int64
}

func (t *throttledReader) Read(p []byte) (int, error) {
	// Keep each read to about a tenth of a second's budget, so the pacing is
	// smooth rather than one long sleep after a large read.
	if limit := max(t.rate/10, 4096); int64(len(p)) > limit {
		p = p[:limit]
	}
	n, err := t.r.Read(p)
	t.n += int64(n)
	due := time.Duration(float64(t.n) / float64(t.rate) * float64(time.Second))
	if ahead := due - time.Since(t.start); ahead > 0 {
		time.Sleep(ahead)
	}
	return n, err
}

// quarantined lists the hashes in a branch's quarantine.
func quarantined(b *branch) []string {
	ents, err := os.ReadDir(filepath.Join(b.path, quarantineDirName))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if metadata.IsHexHash(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// unhealedManifests lists quarantined directory manifests that are still
// missing from their store. While there are any, the reaper must not sweep:
// it cannot read their child lists, so it cannot protect the children.
func (s *server) unhealedManifests() []string {
	var out []string
	for _, st := range s.stores {
		for _, b := range st.branches {
			if !b.online || b.dirs == nil {
				continue
			}
			for _, h := range quarantined(b) {
				if !b.dirs.has(h) {
					continue
				}
				if _, healed := st.locate(h); !healed {
					out = append(out, st.name+":"+h)
				}
			}
		}
	}
	return out
}
