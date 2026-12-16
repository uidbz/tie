package main

// Branches (ADR 0003): the physical directories — usually one per disk — a
// logical store spreads its blobs over. A store stays the unit of retention,
// Tie-Store routing and dedup; a branch is only where bytes live. Inside a
// branch the layout is the ordinary shard tree (<xx>/<yy>/<hash>), so an
// existing store directory is already a valid branch.
//
// Placement happens once, when a blob is first written (pickBranch); a blob
// never moves on its own. Lookups search every online branch of the store.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// BranchConfig is one [[BlobPaths.Branches]] entry.
type BranchConfig struct {
	// Path is the branch root — normally the mount point (or a directory on
	// it) of one disk.
	Path string
	// Mode is "rw" (default: placement, reads, deletes), "nc" (no-create:
	// reads and deletes, no new blobs — the first step of retiring a disk) or
	// "ro" (reads only: nothing is placed or deleted — for a suspect disk).
	Mode string
	// MinFreeSpace is the floor a new blob must leave free on the branch: a
	// size ("50GB", "512MiB", "1T", plain bytes) or a percentage of the
	// filesystem ("5%"). Empty means no floor.
	MinFreeSpace string
	// ID is the branch identity, required for every [[BlobPaths.Branches]]
	// entry. The branch is brought online only when its .tie-branch file
	// carries this ID; a missing file marks it offline (an unmounted disk
	// leaves an empty mount point behind, and writing there would put blobs
	// on the wrong filesystem). `tie-filehost init-branch` creates the file
	// and prints the ID to paste here.
	ID string
}

// branchMode is what a branch accepts.
type branchMode int

const (
	modeRW branchMode = iota // placement, reads, deletes
	modeNC                   // no-create: reads and deletes only
	modeRO                   // reads only
)

func parseBranchMode(s string) (branchMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "rw":
		return modeRW, nil
	case "nc":
		return modeNC, nil
	case "ro":
		return modeRO, nil
	}
	return modeRW, fmt.Errorf("invalid branch Mode %q (want \"rw\", \"nc\" or \"ro\")", s)
}

func (m branchMode) String() string {
	switch m {
	case modeNC:
		return "nc"
	case modeRO:
		return "ro"
	default:
		return "rw"
	}
}

// placementPolicy chooses the branch a new blob is written to.
type placementPolicy int

const (
	// policyPFRD is random placement weighted by each branch's free
	// fraction (free/total): disks of different sizes fill to about the same
	// percentage. The default.
	policyPFRD placementPolicy = iota
	// policyMFS places on the branch with the most free bytes.
	policyMFS
	// policyFF places on the first listed branch with room, filling disks
	// in order so the others can stay idle (and spun down).
	policyFF
)

func parsePolicy(s string) (placementPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "pfrd":
		return policyPFRD, nil
	case "mfs":
		return policyMFS, nil
	case "ff":
		return policyFF, nil
	}
	return policyPFRD, fmt.Errorf("invalid Policy %q (want \"pfrd\", \"mfs\" or \"ff\")", s)
}

func (p placementPolicy) String() string {
	switch p {
	case policyMFS:
		return "mfs"
	case policyFF:
		return "ff"
	default:
		return "pfrd"
	}
}

// freeSpec is a MinFreeSpace floor: an absolute byte count or a fraction of
// the filesystem's size (exactly one is non-zero).
type freeSpec struct {
	bytes    uint64
	fraction float64
}

// floor returns the bytes the floor keeps free on a filesystem of total bytes.
func (f freeSpec) floor(total uint64) uint64 {
	if f.fraction > 0 {
		return uint64(f.fraction * float64(total))
	}
	return f.bytes
}

func (f freeSpec) String() string {
	switch {
	case f.fraction > 0:
		return strconv.FormatFloat(f.fraction*100, 'f', -1, 64) + "%"
	case f.bytes > 0:
		return strconv.FormatUint(f.bytes, 10)
	default:
		return ""
	}
}

// sizeUnits maps a size suffix to its multiplier. Both decimal (KB = 1000)
// and binary (KiB = 1024) spellings are accepted; a bare letter (K, M, G, T)
// is binary, the way df and du read it.
var sizeUnits = map[string]uint64{
	"": 1, "b": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

// parseFreeSpec parses a MinFreeSpace value: "", "5%", "50GB", "512MiB", "1T"
// or a plain byte count.
func parseFreeSpec(s string) (freeSpec, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return freeSpec{}, nil
	}
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(pct), 64)
		if err != nil || v < 0 || v >= 100 {
			return freeSpec{}, fmt.Errorf("invalid MinFreeSpace %q (a percentage must be in [0, 100))", s)
		}
		return freeSpec{fraction: v / 100}, nil
	}
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	num, unit := s, ""
	if i >= 0 {
		num, unit = strings.TrimSpace(s[:i]), strings.ToLower(strings.TrimSpace(s[i:]))
	}
	mult, ok := sizeUnits[unit]
	if !ok {
		return freeSpec{}, fmt.Errorf("invalid MinFreeSpace %q (unknown unit %q)", s, unit)
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || v < 0 {
		return freeSpec{}, fmt.Errorf("invalid MinFreeSpace %q", s)
	}
	return freeSpec{bytes: uint64(v * float64(mult))}, nil
}

// diskSpace is a filesystem's size and the bytes an unprivileged writer may
// still use. known is false on platforms without statfs (see statfs_*.go).
type diskSpace struct {
	total, free uint64
	known       bool
}

// freeFraction is free/total, or 1 when the space is unknown.
func (d diskSpace) freeFraction() float64 {
	if !d.known || d.total == 0 {
		return 1
	}
	return float64(d.free) / float64(d.total)
}

// statDisk reports the space of the filesystem holding path. A package
// variable so tests can simulate full and mismatched disks.
var statDisk = statfs

// pickRandom returns a float in [0, 1) for pfrd. A package variable so tests
// can make placement deterministic.
var pickRandom = mrand.Float64

// branch is one physical directory of a store.
type branch struct {
	id      string
	path    string
	mode    branchMode
	minFree freeSpec
	// online is false when the branch could not be verified at start-up
	// (missing directory, missing or foreign identity file). An offline branch
	// is never read, written or swept, and while any branch is offline the
	// reaper does not sweep at all (see reapOnce).
	online        bool
	offlineReason string

	// dirs lists the directory manifests stored on this branch (nil while
	// offline). Each disk carries the records of its own blobs, so losing a
	// disk loses nothing that describes another.
	dirs *dirIndex

	// Usage counters: set by the periodic scan (usage.go), adjusted by
	// uploads and sweeps in between, so they are approximate between scans.
	blobs     atomic.Int64
	bytes     atomic.Int64
	scannedAt atomic.Int64 // unix seconds of the last completed scan; 0 = never
}

// writable reports whether new blobs may be placed on the branch.
func (b *branch) writable() bool { return b.online && b.mode == modeRW }

// deletable reports whether blobs may be removed from the branch.
func (b *branch) deletable() bool { return b.online && b.mode != modeRO }

// branchIDFileName is the identity file at every branch root. Like the other
// reserved files it starts with a dot, so it can never be a 2-hex shard
// directory or a 64-hex blob name.
const branchIDFileName = ".tie-branch"

// branchIdentity is the content of .tie-branch.
type branchIdentity struct {
	ID        string `json:"id"`
	Store     string `json:"store"`
	CreatedAt string `json:"created_at"`
}

func readBranchIdentity(root string) (branchIdentity, error) {
	var id branchIdentity
	data, err := os.ReadFile(filepath.Join(root, branchIDFileName))
	if err != nil {
		return id, err
	}
	if err := json.Unmarshal(data, &id); err != nil {
		return id, fmt.Errorf("%s: %w", branchIDFileName, err)
	}
	if id.ID == "" {
		return id, fmt.Errorf("%s has no id", branchIDFileName)
	}
	return id, nil
}

// newBranchID returns a random 128-bit identifier as 32 hex characters.
func newBranchID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// writeFileAtomic writes data to path through a synced temp file and a
// rename, so a crash leaves either the old file or the new one.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

func writeBranchIdentity(root string, id branchIdentity) error {
	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(root, branchIDFileName), append(data, '\n'), 0644)
}

// resolveBranches turns a store's branch config into branches, verifying each
// one's identity. The config is the only record of which disks exist; the
// filehost never invents or remembers one on its own.
//
//   - a .tie-branch for this store carrying the configured ID: online;
//   - a .tie-branch for another store, or with a different ID: a config
//     error, refused at start-up;
//   - no .tie-branch: offline — this is what an unmounted disk looks like,
//     and writing into the empty mount point would put blobs on the wrong
//     filesystem. New disks are initialized by hand (tie-filehost
//     init-branch), never by the server;
//   - the one exception is the legacy single-Path store (legacy = true),
//     which carries no ID in its config: it adopts whatever .tie-branch it
//     finds and creates one (and the directory) when there is none, so an
//     upgrade needs no config change.
func resolveBranches(store string, cfgs []BranchConfig, legacy bool, now time.Time) ([]*branch, error) {
	var err error
	seenID := map[string]string{}
	seenPath := map[string]bool{}
	var out []*branch
	for _, c := range cfgs {
		if c.Path == "" {
			return nil, fmt.Errorf("a branch with empty Path")
		}
		b := &branch{path: filepath.Clean(c.Path)}
		if seenPath[b.path] {
			return nil, fmt.Errorf("branch %s listed twice", b.path)
		}
		seenPath[b.path] = true
		if b.mode, err = parseBranchMode(c.Mode); err != nil {
			return nil, fmt.Errorf("branch %s: %w", b.path, err)
		}
		if b.minFree, err = parseFreeSpec(c.MinFreeSpace); err != nil {
			return nil, fmt.Errorf("branch %s: %w", b.path, err)
		}

		if !legacy && c.ID == "" {
			hint := "run `tie-filehost init-branch -store " + store + " " + b.path + "` and paste the ID it prints"
			if ident, err := readBranchIdentity(b.path); err == nil {
				hint = fmt.Sprintf("its %s says ID = %q", branchIDFileName, ident.ID)
			}
			return nil, fmt.Errorf("branch %s has no ID in the config (%s)", b.path, hint)
		}

		ident, errID := readBranchIdentity(b.path)
		switch {
		case errID == nil:
			if ident.Store != store {
				return nil, fmt.Errorf("branch %s belongs to store %q, not %q (its %s says so)", b.path, ident.Store, store, branchIDFileName)
			}
			if c.ID != "" && c.ID != ident.ID {
				return nil, fmt.Errorf("branch %s carries ID %s, but the config says %s", b.path, ident.ID, c.ID)
			}
			b.id, b.online = ident.ID, true
		case !errors.Is(errID, os.ErrNotExist):
			b.id, b.offlineReason = c.ID, "unreadable identity: "+errID.Error()
		case !legacy:
			b.id, b.offlineReason = c.ID, "identity file missing (is the disk mounted?)"
		default:
			if err := os.MkdirAll(b.path, 0755); err != nil {
				return nil, fmt.Errorf("creating store directory %s: %w", b.path, err)
			}
			id, err := initBranch(b.path, store, now)
			if err != nil {
				return nil, err
			}
			b.id, b.online = id, true
			slog.Info("initialized store directory as a branch", "store", store, "id", id, "path", b.path)
		}
		if b.online {
			if b.dirs, _, err = loadDirIndex(b.path); err != nil {
				return nil, fmt.Errorf("branch %s: loading dir index: %w", b.path, err)
			}
		}
		if b.id != "" {
			if other, dup := seenID[b.id]; dup {
				return nil, fmt.Errorf("branches %s and %s carry the same ID %s (one disk listed twice?)", other, b.path, b.id)
			}
			seenID[b.id] = b.path
		}
		if !b.online {
			slog.Warn("branch offline: not read, written or swept, and the reaper pauses until it is back",
				"store", store, "path", b.path, "id", b.id, "reason", b.offlineReason)
		}
		out = append(out, b)
	}
	return out, nil
}

// initBranch writes a fresh identity file for store at root and returns the
// new ID. It refuses a directory that already carries one, so a disk is never
// re-initialized by accident.
func initBranch(root, store string, now time.Time) (string, error) {
	if _, err := os.Stat(filepath.Join(root, branchIDFileName)); err == nil {
		return "", fmt.Errorf("%s already has a %s", root, branchIDFileName)
	}
	id, err := newBranchID()
	if err != nil {
		return "", err
	}
	ident := branchIdentity{ID: id, Store: store, CreatedAt: now.UTC().Format(time.RFC3339)}
	if err := writeBranchIdentity(root, ident); err != nil {
		return "", fmt.Errorf("initializing branch %s: %w", root, err)
	}
	return id, nil
}

// errNoSpace is returned when no branch of a store can take a new blob: every
// branch is full (below its MinFreeSpace), read-only, no-create or offline.
// The upload handler answers 507 Insufficient Storage.
var errNoSpace = errors.New("no branch of the store has room for the blob")

// pickBranch chooses where a new blob of size bytes goes (size < 0: unknown,
// e.g. a chunked upload). Only writable branches whose free space would stay
// above their MinFreeSpace are candidates. With an unknown size the policy is
// bypassed for the branch with the most free bytes, the one best able to take
// a blob of any size.
func (st *blobStore) pickBranch(size int64) (*branch, error) {
	type cand struct {
		b  *branch
		sp diskSpace
	}
	var cands []cand
	need := uint64(max(size, 0))
	for _, b := range st.branches {
		if !b.writable() {
			continue
		}
		sp, err := statDisk(b.path)
		if err != nil {
			slog.Warn("statfs failed; skipping branch for placement", "store", st.name, "path", b.path, "err", err)
			continue
		}
		if sp.known && sp.free < need+b.minFree.floor(sp.total) {
			continue
		}
		cands = append(cands, cand{b, sp})
	}
	if len(cands) == 0 {
		return nil, errNoSpace
	}
	mostFree := func() *branch {
		best := cands[0]
		for _, c := range cands[1:] {
			if c.sp.free > best.sp.free {
				best = c
			}
		}
		return best.b
	}
	if size < 0 {
		return mostFree(), nil
	}
	switch st.policy {
	case policyFF:
		return cands[0].b, nil
	case policyMFS:
		return mostFree(), nil
	default: // pfrd
		total := 0.0
		for _, c := range cands {
			total += c.sp.freeFraction()
		}
		if total <= 0 {
			return cands[0].b, nil
		}
		x := pickRandom() * total
		for _, c := range cands {
			if x -= c.sp.freeFraction(); x < 0 {
				return c.b, nil
			}
		}
		return cands[len(cands)-1].b, nil
	}
}

// blobCopy is one on-disk copy of a blob.
type blobCopy struct {
	b    *branch
	path string
}

// locate returns the first copy of hash on an online branch of the store.
func (st *blobStore) locate(hash string) (blobCopy, bool) {
	for _, b := range st.branches {
		if !b.online {
			continue
		}
		p, err := PathFromHash(b.path, hash)
		if err != nil {
			return blobCopy{}, false
		}
		if _, err := os.Stat(p); err == nil {
			return blobCopy{b, p}, true
		}
	}
	return blobCopy{}, false
}

// locateAll returns every copy of hash on the store's online branches. A blob
// normally has one; two identical hashless uploads racing to different
// branches can leave two, which is harmless (same bytes) but must all go when
// the blob is reaped.
func (st *blobStore) locateAll(hash string) []blobCopy {
	var out []blobCopy
	for _, b := range st.branches {
		if !b.online {
			continue
		}
		p, err := PathFromHash(b.path, hash)
		if err != nil {
			return nil
		}
		if _, err := os.Stat(p); err == nil {
			out = append(out, blobCopy{b, p})
		}
	}
	return out
}

// roots returns the paths of the store's online branches, for walks.
func (st *blobStore) roots() []string {
	var out []string
	for _, b := range st.branches {
		if b.online {
			out = append(out, b.path)
		}
	}
	return out
}

// offlineBranches lists every offline branch across all stores as
// "store:path" strings.
func (s *server) offlineBranches() []string {
	var out []string
	for _, st := range s.stores {
		for _, b := range st.branches {
			if !b.online {
				out = append(out, st.name+":"+b.path)
			}
		}
	}
	return out
}
