package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"
)

// BlobPathConfig configures one logical store in FilehostConfig.BlobPaths.
//
// A store either names one directory (Path — the original single-directory
// form, which stays valid) or spreads over several branches (Branches, usually
// one per disk) with a placement Policy. The two forms are exclusive. Either
// way each branch carries the records of the blobs on it (retention log, dir
// index), so there is no separate metadata location to lose.
type BlobPathConfig struct {
	Name string
	// Path is the single directory of a one-branch store.
	Path string
	// DefaultRetention is applied to uploads to this store that carry no
	// Tie-Retention header: a Go duration (e.g. "72h"), or empty/"infinite" for
	// permanent.
	DefaultRetention string
	// Branches spreads the store over several directories (ADR 0003), each
	// with an ID from `tie-filehost init-branch`.
	Branches []BranchConfig
	// Policy picks the branch a new blob is written to: "pfrd" (default:
	// random, weighted by free fraction), "mfs" (most free bytes) or "ff"
	// (first branch with room, in listed order).
	Policy string
}

// blobStore is one logical content-addressed store: its branches, its
// retention index, and the default retention for uploads that don't specify
// one. A multi-store filehost hosts several; dedup is per-store. Which blobs
// are directory manifests is recorded per branch (branch.dirs; see the dir*
// methods below).
type blobStore struct {
	name             string
	branches         []*branch
	policy           placementPolicy
	defaultRetention time.Duration // 0 = infinite
	retention        *retentionIndex
}

// addDir records that hash, already stored, is a directory manifest — on the
// branch that holds it.
func (st *blobStore) addDir(hash string) {
	if c, ok := st.locate(hash); ok && c.b.dirs != nil {
		c.b.dirs.add(hash)
	}
}

// removeDir forgets a reaped manifest on every branch.
func (st *blobStore) removeDir(hash string) {
	for _, b := range st.branches {
		if b.dirs != nil {
			b.dirs.remove(hash)
		}
	}
}

// dirAll lists the manifests recorded on the store's online branches.
func (st *blobStore) dirAll() []string {
	var out []string
	for _, b := range st.branches {
		if b.online && b.dirs != nil {
			out = append(out, b.dirs.all()...)
		}
	}
	return out
}

// dirsReady reports whether every online branch's dir index has seen a full
// scan, which the reaper requires before it trusts the index to protect.
func (st *blobStore) dirsReady() bool {
	for _, b := range st.branches {
		if b.online && (b.dirs == nil || !b.dirs.isReady()) {
			return false
		}
	}
	return true
}

// claimExisting reports whether a blob is already on disk and, when it is,
// records the upload's retention — both while holding the retention lock. The
// reaper's sweep deletes blobs and prunes their entries under that same lock, so
// an upload that sees the bytes present cannot have them removed before its
// entry is written.
//
// Without this, a dedup re-upload racing a sweep loses data silently: the upload
// stats the blob (present), the sweep deletes it and drops the entry, the upload
// then records retention for bytes that are gone and answers 200 — and the
// triple store keeps triples pointing at nothing. With the claim, either the
// upload lands first (the entry is re-extended and the sweep's re-check skips the
// blob) or the sweep lands first (the claim sees no file and the caller stores
// the body, which it still has).
//
// Every online branch is searched, so a blob on any disk of the store dedups.
// When the blob is absent nothing is recorded and the caller proceeds to write
// the body.
func (s *blobStore) claimExisting(hash string, expiresAt int64, token string, now int64) (claimed bool, isDir bool, err error) {
	if _, err := PathFromHash("", hash); err != nil {
		return false, false, err
	}
	s.retention.mu.Lock()
	defer s.retention.mu.Unlock()
	c, ok := s.locate(hash)
	if !ok {
		return false, false, nil
	}
	if err := s.retention.recordUploadLocked(hash, expiresAt, token, now, true); err != nil {
		return true, false, err
	}
	return true, isDirBlob(c.path), nil
}

// server is the filehost: its stores and the read cache. Handlers are methods
// on it, so there is no package-level state to reset between tests and no way
// for one handler to skip a step another one does — the duplication that let
// a {hash} route forget validation (§7.1).
type server struct {
	stores []*blobStore
	// def receives uploads that carry no Tie-Store header.
	def *blobStore
	// cache is the optional read cache (nil when disabled).
	cache *blobCache
	// stats is what /-/admin/stats reports beyond the stores themselves.
	stats serverStats
	// scrub re-verifies stored bytes (nil when ScrubInterval is unset).
	scrub *scrubber
}

// initStores builds the store set from config. When BlobPaths is empty it
// synthesizes a single "default" store from the legacy scalar BlobPath
// (permanent retention), preserving single-store behavior. The default store —
// the one named "default", else the first listed — receives uploads that carry
// no Tie-Store header.
func (s *server) initStores(cfg FilehostConfig) error {
	specs := cfg.BlobPaths
	if len(specs) == 0 {
		specs = []BlobPathConfig{{Name: "default", Path: cfg.BlobPath}}
	}
	s.stores = nil
	s.def = nil
	seen := map[string]bool{}
	branchOwner := map[string]string{} // branch/meta path -> store, across stores
	now := time.Now()
	for _, sp := range specs {
		if sp.Name == "" {
			return fmt.Errorf("blob store with empty Name")
		}
		if seen[sp.Name] {
			return fmt.Errorf("duplicate blob store name %q", sp.Name)
		}
		seen[sp.Name] = true
		var d time.Duration
		if sp.DefaultRetention != "" && sp.DefaultRetention != "infinite" {
			var err error
			if d, err = time.ParseDuration(sp.DefaultRetention); err != nil {
				return fmt.Errorf("blob store %q: invalid DefaultRetention: %w", sp.Name, err)
			}
		}
		policy, err := parsePolicy(sp.Policy)
		if err != nil {
			return fmt.Errorf("blob store %q: %w", sp.Name, err)
		}

		st := &blobStore{name: sp.Name, defaultRetention: d, policy: policy}
		var cfgs []BranchConfig
		legacy := false
		switch {
		case sp.Path != "" && len(sp.Branches) > 0:
			return fmt.Errorf("blob store %q sets both Path and Branches; use one", sp.Name)
		case len(sp.Branches) > 0:
			cfgs = sp.Branches
		case sp.Path != "":
			cfgs, legacy = []BranchConfig{{Path: sp.Path}}, true
		default:
			return fmt.Errorf("blob store %q has empty Path", sp.Name)
		}
		for _, p := range branchPaths(cfgs) {
			if owner, dup := branchOwner[p]; dup && owner != sp.Name {
				return fmt.Errorf("blob store %q: %s is already used by store %q", sp.Name, p, owner)
			}
			branchOwner[p] = sp.Name
		}
		if st.branches, err = resolveBranches(sp.Name, cfgs, legacy, now); err != nil {
			return fmt.Errorf("blob store %q: %w", sp.Name, err)
		}
		branchOf := func(hash string) *branch {
			if c, ok := st.locate(hash); ok {
				return c.b
			}
			return nil
		}
		if st.retention, err = loadRetention(st.branches, branchOf); err != nil {
			return fmt.Errorf("blob store %q: loading retention log: %w", sp.Name, err)
		}
		if !st.dirsReady() {
			// A branch has no completed dir index — it predates the file, or a
			// scan was interrupted. Do not pay for the scan here: it opens
			// every blob, and start-up is the one place that must not block,
			// because until the listener is open the filehost answers nothing.
			// The reaper builds it before its first mark phase, and refuses to
			// sweep until it exists.
			slog.Info("dir index incomplete; the reaper will build it before its first pass", "store", sp.Name)
		}
		s.stores = append(s.stores, st)
		if sp.Name == "default" {
			s.def = st
		}
	}
	if s.def == nil {
		s.def = s.stores[0]
	}
	return nil
}

func branchPaths(cfgs []BranchConfig) []string {
	out := make([]string, 0, len(cfgs))
	for _, c := range cfgs {
		out = append(out, filepath.Clean(c.Path))
	}
	return out
}

// storeByName returns the named store, or the default store when name is empty.
// It returns nil for an unknown non-empty name.
func (s *server) storeByName(name string) *blobStore {
	if name == "" {
		return s.def
	}
	for _, st := range s.stores {
		if st.name == name {
			return st
		}
	}
	return nil
}

// findBlob returns the store holding hash, searching all stores (first hit
// wins) and, within each, every online branch. Content addresses are globally
// unique, so at most one store holds a given hash under normal operation.
func (s *server) findBlob(hash string) (*blobStore, bool) {
	for _, st := range s.stores {
		if _, ok := st.locate(hash); ok {
			return st, true
		}
	}
	return nil, false
}

// uploadExpiry resolves the absolute unix expiry for an upload to st: the
// Tie-Retention header if present, else the store's DefaultRetention, else
// permanent (0).
func (st *blobStore) uploadExpiry(r *http.Request, now time.Time) (int64, error) {
	if r.Header.Get("Tie-Retention") != "" {
		return parseRetention(r, now)
	}
	if st.defaultRetention > 0 {
		return now.Add(st.defaultRetention).Unix(), nil
	}
	return 0, nil
}
