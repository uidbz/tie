package main

// The retention index: which blobs expire, when, and who may change that.
//
// In memory it is one map per store, guarded by one mutex — the lock the
// dedup claim and the reaper's sweep share (see blobStore.claimExisting). On
// disk every record lives on the branch that holds its blob, in an
// append-only log (.tie-retention.log): one JSON object per line, the last
// line for a hash wins, and a line with "d":true forgets it. A change appends
// one line; the log is compacted (rewritten with only the live entries) at
// start-up and after each reaper sweep. A crash can tear only the last line,
// which the loader skips.
//
// That replaces .tie-retention.json, a single file rewritten in full on
// every upload that carried a retention — a cost that grew with the store.
// An existing .tie-retention.json is read once, folded into the log, and
// renamed to .tie-retention.json.migrated.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/uidbz/tie/metadata"
)

// retentionLogName is the per-branch retention log. The leading dot keeps it
// distinct from the 2-hex shard directories, and the 64-char hash validation
// on every blob route rejects it as a blob name.
const retentionLogName = ".tie-retention.log"

// retentionFileName is the pre-log index, migrated on first start.
const retentionFileName = ".tie-retention.json"

// blobRetention is one entry in the retention index. A blob absent from the
// index is permanent (infinite retention); this keeps infinite the zero-write
// default and leaves every pre-existing blob permanent after an upgrade.
type blobRetention struct {
	// OwnerTokenHash is the hash of the owner token, never the token itself.
	// Empty means the blob has no owner and anyone may change its retention.
	OwnerTokenHash string `json:"owner_token_hash,omitempty"`
	// ExpiresAt is a unix timestamp; 0 means infinite (permanent).
	ExpiresAt int64 `json:"expires_at"`
	// UpdatedAt is the unix time the entry was last written.
	UpdatedAt int64 `json:"updated_at"`
}

// logRecord is one line of a retention log.
type logRecord struct {
	Hash      string `json:"h"`
	Owner     string `json:"o,omitempty"`
	ExpiresAt int64  `json:"e,omitempty"`
	UpdatedAt int64  `json:"u,omitempty"`
	Deleted   bool   `json:"d,omitempty"`
}

// retentionIndex is a store's retention entries plus where each is recorded.
type retentionIndex struct {
	mu      sync.Mutex
	entries map[string]blobRetention
	// where is the branch whose log holds each entry.
	where map[string]*branch
	// branches are the store's branches; only online ones are read or written.
	branches []*branch
	// branchOf locates the branch holding a blob, for an entry not yet
	// recorded anywhere (a first store, or an entry set directly by a test).
	branchOf func(hash string) *branch
}

// hashToken returns the stored form of an owner token: its tie content address.
// Reusing metadata.HashReader avoids adding a crypto dependency and keeps the
// token itself off disk.
func hashToken(token string) string {
	if token == "" {
		return ""
	}
	h, err := metadata.HashReader(strings.NewReader(token))
	if err != nil {
		return ""
	}
	return h
}

// loadRetention reads the logs of a store's online branches (migrating any
// legacy .tie-retention.json), then compacts every log. branchOf locates a
// blob's branch for records that do not have one yet.
func loadRetention(branches []*branch, branchOf func(string) *branch) (*retentionIndex, error) {
	ri := &retentionIndex{
		entries:  map[string]blobRetention{},
		where:    map[string]*branch{},
		branches: branches,
		branchOf: branchOf,
	}
	var migrated []string
	for _, b := range branches {
		if !b.online {
			continue
		}
		legacy := filepath.Join(b.path, retentionFileName)
		if data, err := os.ReadFile(legacy); err == nil {
			old := map[string]blobRetention{}
			if len(data) > 0 {
				if err := json.Unmarshal(data, &old); err != nil {
					return nil, err
				}
			}
			for h, e := range old {
				ri.merge(h, e, b)
			}
			migrated = append(migrated, legacy)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if err := ri.readLog(b); err != nil {
			return nil, err
		}
	}
	ri.mu.Lock()
	err := ri.compactLocked()
	ri.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// The log now holds everything the old file did; keep the file under a
	// new name rather than delete it, so a downgrade can be undone by hand.
	for _, p := range migrated {
		if err := os.Rename(p, p+".migrated"); err != nil {
			slog.Warn("retention index migrated, but the old file could not be renamed", "path", p, "err", err)
		} else {
			slog.Info("migrated retention index to the append-only log", "from", p)
		}
	}
	return ri, nil
}

// merge folds a record found on branch b into the index. When two branches
// both hold an entry for a hash (a blob copied mid-drain), the newer wins.
func (ri *retentionIndex) merge(hash string, e blobRetention, b *branch) {
	if cur, ok := ri.entries[hash]; ok && cur.UpdatedAt > e.UpdatedAt {
		return
	}
	ri.entries[hash] = e
	ri.where[hash] = b
}

// readLog replays one branch's log. A line that does not parse — the torn
// tail of a crash mid-append — is skipped.
func (ri *retentionIndex) readLog(b *branch) error {
	data, err := os.ReadFile(filepath.Join(b.path, retentionLogName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		var r logRecord
		if json.Unmarshal(sc.Bytes(), &r) != nil || !metadata.IsHexHash(r.Hash) {
			continue
		}
		if r.Deleted {
			if ri.where[r.Hash] == b {
				delete(ri.entries, r.Hash)
				delete(ri.where, r.Hash)
			}
			continue
		}
		ri.merge(r.Hash, blobRetention{OwnerTokenHash: r.Owner, ExpiresAt: r.ExpiresAt, UpdatedAt: r.UpdatedAt}, b)
	}
	return sc.Err()
}

// branchForLocked is the branch an entry is recorded on: where it already is,
// as long as that branch still holds the blob, else the branch that does. A
// blob moved to another disk (tie-filehost drain) therefore takes its record
// along on the next write or compaction. A blob that is on no online branch
// (quarantined, awaiting healing) keeps its record where it was, so a healed
// blob still has its expiry. nil when there is no such place.
func (ri *retentionIndex) branchForLocked(hash string) *branch {
	was := ri.where[hash]
	if was != nil && !was.online {
		was = nil
	}
	if was != nil {
		if p, err := PathFromHash(was.path, hash); err == nil {
			if _, err := os.Stat(p); err == nil {
				return was
			}
		}
	}
	if ri.branchOf != nil {
		if b := ri.branchOf(hash); b != nil {
			return b
		}
	}
	return was
}

// appendLocked writes one record to a branch log and syncs it.
func appendRecord(b *branch, r logRecord) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(b.path, retentionLogName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// errNoBranch is returned when an entry has to be recorded for a blob that is
// on no online branch.
var errNoBranch = errors.New("retention: the blob is on no online branch")

// persistLocked records the current entry for hash on its branch.
func (ri *retentionIndex) persistLocked(hash string) error {
	e := ri.entries[hash]
	b := ri.branchForLocked(hash)
	if b == nil {
		return errNoBranch
	}
	if err := appendRecord(b, logRecord{Hash: hash, Owner: e.OwnerTokenHash, ExpiresAt: e.ExpiresAt, UpdatedAt: e.UpdatedAt}); err != nil {
		return err
	}
	ri.where[hash] = b
	return nil
}

// forgetLocked drops the entry for hash and records that on its branch. The
// in-memory entry goes even if the append fails: the blob is already gone,
// and the next compaction rewrites the log without it.
func (ri *retentionIndex) forgetLocked(hash string) {
	b := ri.branchForLocked(hash)
	delete(ri.entries, hash)
	delete(ri.where, hash)
	if b == nil {
		return
	}
	if err := appendRecord(b, logRecord{Hash: hash, Deleted: true}); err != nil {
		slog.Error("retention: recording a removal", "branch", b.path, "hash", hash, "err", err)
	}
}

// compactLocked rewrites every online branch's log with only the entries it
// holds. Callers must hold mu.
func (ri *retentionIndex) compactLocked() error {
	per := map[*branch][]logRecord{}
	for h, e := range ri.entries {
		b := ri.branchForLocked(h)
		if b == nil {
			continue // the blob's branch is offline: its own log still has it
		}
		ri.where[h] = b
		per[b] = append(per[b], logRecord{Hash: h, Owner: e.OwnerTokenHash, ExpiresAt: e.ExpiresAt, UpdatedAt: e.UpdatedAt})
	}
	for _, b := range ri.branches {
		if !b.online {
			continue
		}
		recs := per[b]
		path := filepath.Join(b.path, retentionLogName)
		if len(recs) == 0 {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		var buf bytes.Buffer
		for _, r := range recs {
			line, err := json.Marshal(r)
			if err != nil {
				return err
			}
			buf.Write(line)
			buf.WriteByte('\n')
		}
		if err := writeFileAtomic(path, buf.Bytes(), 0644); err != nil {
			return err
		}
	}
	return nil
}

// get returns the entry for a hash and whether it exists.
func (ri *retentionIndex) get(hash string) (blobRetention, bool) {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	e, ok := ri.entries[hash]
	return e, ok
}

// authorized reports whether a caller presenting token may change the entry for
// hash. An unowned or absent entry is open to anyone; an owned entry requires
// the token whose hash matches.
func (ri *retentionIndex) authorized(hash, token string) bool {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	e, ok := ri.entries[hash]
	if !ok || e.OwnerTokenHash == "" {
		return true
	}
	return e.OwnerTokenHash == hashToken(token)
}

// recordUpload sets retention at upload time using the extend-not-shrink rule:
// a later upload of identical bytes can lengthen an expiry (or make it
// permanent) but never shorten it, so a temporary re-upload can't cut short a
// permanent blob. An unowned entry adopts the presented owner token; an owned
// entry keeps its owner. now is the current unix time.
//
// blobExisted distinguishes the two upload paths. When the blob was already on
// disk, an absent index entry means the blob is already permanent (an earlier
// permanent upload records nothing, and pre-upgrade blobs have no entry), so a
// dedup re-upload can only extend — never introduce an expiry. Only a genuine
// first store (blobExisted == false) may create a fresh temporary entry.
func (ri *retentionIndex) recordUpload(hash string, expiresAt int64, token string, now int64, blobExisted bool) error {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.recordUploadLocked(hash, expiresAt, token, now, blobExisted)
}

// recordUploadLocked is recordUpload with the index lock already held. It exists
// so a caller can make "is this blob on disk?" and "record its retention" one
// atomic step — see blobStore.claimExisting.
func (ri *retentionIndex) recordUploadLocked(hash string, expiresAt int64, token string, now int64, blobExisted bool) error {
	e, ok := ri.entries[hash]
	switch {
	case ok:
		e.ExpiresAt = maxExpiry(e.ExpiresAt, expiresAt)
		if e.OwnerTokenHash == "" && token != "" {
			e.OwnerTokenHash = hashToken(token)
		}
	case blobExisted:
		// Already-stored blob with no entry is permanent; extend-only keeps it
		// permanent regardless of expiresAt. The only reason to write is to
		// claim ownership.
		if token == "" {
			return nil
		}
		e = blobRetention{OwnerTokenHash: hashToken(token)}
	default:
		// Genuine first store.
		if expiresAt == 0 && token == "" {
			return nil // permanent default — leave absent, no write
		}
		e = blobRetention{OwnerTokenHash: hashToken(token), ExpiresAt: expiresAt}
	}
	e.UpdatedAt = now
	ri.entries[hash] = e
	return ri.persistLocked(hash)
}

// setRetention is the explicit owner action: it may both shorten and extend,
// and claims ownership if the entry is currently unowned. Callers must have
// already passed authorized(). now is the current unix time.
func (ri *retentionIndex) setRetention(hash string, expiresAt int64, token string, now int64) error {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	e := ri.entries[hash]
	e.ExpiresAt = expiresAt
	if e.OwnerTokenHash == "" && token != "" {
		e.OwnerTokenHash = hashToken(token)
	}
	e.UpdatedAt = now
	ri.entries[hash] = e
	return ri.persistLocked(hash)
}

// maxExpiry returns the longer-lived of two expiries, treating 0 (infinite) as
// the maximum.
func maxExpiry(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > b {
		return a
	}
	return b
}
