package main

// `tie-filehost drain`: empty one branch (disk) of a store onto its others, so
// the disk can be retired. It is a separate command, not a server job: it
// runs to completion in the foreground, needs no state in the server, and is
// safe to interrupt and run again.
//
// It moves bytes only, and is safe while the filehost serves: each blob is
// copied to a branch the store's policy picks, re-hashed on the way (a blob
// that no longer matches its address is left where it is and reported, so a
// drain never spreads rot), fsynced and linked into place, and only then is
// the source copy removed. At every moment the blob is on at least one branch,
// and the server's lookups search them all.
//
// The blob's records (retention entry, dir index line) are the server's: it
// writes a retention record to the branch that holds the blob, and its next
// compaction (each reaper sweep, and every start) moves records whose blob has
// moved. Hence the procedure for retiring a disk:
//
//  1. set the branch's Mode = "nc" and restart (nothing new is placed there);
//  2. run tie-filehost drain;
//  3. restart once with the branch still listed (records follow the blobs);
//  4. remove the branch from the config and restart.

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/uidbz/tie/internal/daemon"
	"github.com/uidbz/tie/metadata"
)

// drainSummary is what a drain did (or, dry, would do).
type drainSummary struct {
	Moved, AlreadyElsewhere, Corrupt, Failed int
	Bytes                                    int64
}

func drainMain(args []string) int {
	fset := flag.NewFlagSet("drain", flag.ContinueOnError)
	cfgPath := fset.String("config", "tie-filehost.toml", "the filehost's config file")
	store := fset.String("store", "", "store the branch belongs to")
	id := fset.String("branch", "", "ID of the branch to empty (its [[BlobPaths.Branches]] ID)")
	dry := fset.Bool("dry-run", false, "report what would move, and whether it fits; move nothing")
	fset.Usage = func() {
		fmt.Fprintln(fset.Output(), "usage: tie-filehost drain -config FILE -store NAME -branch ID [-dry-run]")
		fmt.Fprintln(fset.Output(), "\nMoves every blob off one branch onto the store's other rw branches.")
		fset.PrintDefaults()
	}
	if err := fset.Parse(args); err != nil {
		return 2
	}
	if *store == "" || *id == "" || fset.NArg() != 0 {
		fset.Usage()
		return 2
	}
	cfg := defaultConfig()
	if err := daemon.LoadConfig(*cfgPath, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "tie-filehost drain:", err)
		return 2
	}
	st, src, err := drainTarget(cfg, *store, *id)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tie-filehost drain:", err)
		return 2
	}
	sum := drainBranch(st, src, *dry, os.Stderr)
	verb := "moved"
	if *dry {
		verb = "would move"
	}
	fmt.Printf("drain store=%s branch=%s %s=%d bytes=%d already-elsewhere=%d corrupt=%d failed=%d\n",
		*store, *id, verb, sum.Moved, sum.Bytes, sum.AlreadyElsewhere, sum.Corrupt, sum.Failed)
	if sum.Corrupt > 0 || sum.Failed > 0 {
		return 1
	}
	if !*dry {
		fmt.Fprintln(os.Stderr, "tie-filehost drain: done. Restart the filehost once with the branch still listed (its records follow the blobs), then remove the branch from the config.")
	}
	return 0
}

// drainTarget resolves the store and the branch to empty from config, without
// loading or compacting any index — the server may be running and owns them.
func drainTarget(cfg FilehostConfig, storeName, id string) (*blobStore, *branch, error) {
	var spec *BlobPathConfig
	for i := range cfg.BlobPaths {
		if cfg.BlobPaths[i].Name == storeName {
			spec = &cfg.BlobPaths[i]
		}
	}
	if spec == nil {
		return nil, nil, fmt.Errorf("no store %q in the config", storeName)
	}
	if len(spec.Branches) < 2 {
		return nil, nil, fmt.Errorf("store %q has fewer than two branches: there is nowhere to drain to", storeName)
	}
	policy, err := parsePolicy(spec.Policy)
	if err != nil {
		return nil, nil, err
	}
	branches, err := resolveBranches(storeName, spec.Branches, false, time.Now())
	if err != nil {
		return nil, nil, err
	}
	st := &blobStore{name: storeName, branches: branches, policy: policy}
	var src *branch
	for _, b := range branches {
		if b.id == id {
			src = b
		}
	}
	switch {
	case src == nil:
		return nil, nil, fmt.Errorf("store %q has no branch with ID %s", storeName, id)
	case !src.online:
		return nil, nil, fmt.Errorf("branch %s is offline (%s)", src.path, src.offlineReason)
	case src.mode == modeRW:
		return nil, nil, fmt.Errorf("branch %s is still Mode = \"rw\": set it to \"nc\" and restart the filehost first, or new blobs keep landing on it", src.path)
	case src.mode == modeRO:
		return nil, nil, fmt.Errorf("branch %s is Mode = \"ro\", which forbids removing its blobs; set it to \"nc\" to drain it", src.path)
	}
	// The source must never be chosen as a destination.
	src.mode = modeRO
	return st, src, nil
}

// drainBranch moves every blob off src. With dry it only checks, per blob,
// that some branch would take it (accounting for what earlier blobs used).
func drainBranch(st *blobStore, src *branch, dry bool, log io.Writer) drainSummary {
	var sum drainSummary
	planned := map[*branch]uint64{}
	for _, h := range listBlobs(src.path) {
		srcPath, err := PathFromHash(src.path, h)
		if err != nil {
			continue
		}
		info, err := os.Stat(srcPath)
		if err != nil {
			continue // reaped meanwhile
		}
		if _, ok := locateExcept(st, h, src); ok {
			// Already on another branch (a second copy from a race, or an
			// interrupted earlier drain): the source copy is redundant.
			sum.AlreadyElsewhere++
			if !dry {
				removeCopy(src, srcPath)
			}
			continue
		}
		if dry {
			b, err := pickWithPlanned(st, info.Size(), planned)
			if err != nil {
				fmt.Fprintf(log, "tie-filehost drain: no branch has room for %s (%d bytes)\n", h, info.Size())
				sum.Failed++
				continue
			}
			planned[b] += uint64(info.Size())
			sum.Moved++
			sum.Bytes += info.Size()
			continue
		}
		n, err := moveBlob(st, src, h, srcPath, info.Size())
		switch {
		case errors.Is(err, errChecksumMismatch):
			fmt.Fprintf(log, "tie-filehost drain: %s no longer matches its address; left in place (heal it from a backup)\n", h)
			sum.Corrupt++
		case err != nil:
			fmt.Fprintf(log, "tie-filehost drain: moving %s: %v\n", h, err)
			sum.Failed++
		default:
			sum.Moved++
			sum.Bytes += n
		}
	}
	return sum
}

// locateExcept finds hash on an online branch of st other than skip.
func locateExcept(st *blobStore, hash string, skip *branch) (blobCopy, bool) {
	for _, b := range st.branches {
		if b == skip || !b.online {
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

// pickWithPlanned is pickBranch for a dry run: space already promised to
// earlier blobs counts as used.
func pickWithPlanned(st *blobStore, size int64, planned map[*branch]uint64) (*branch, error) {
	old := statDisk
	defer func() { statDisk = old }()
	statDisk = func(path string) (diskSpace, error) {
		sp, err := old(path)
		for b, n := range planned {
			if b.path == path && sp.known {
				sp.free -= min(sp.free, n)
			}
		}
		return sp, err
	}
	return st.pickBranch(size)
}

// moveBlob copies one blob to a branch the policy picks, verifying its hash,
// and removes the source copy once the destination is durable.
func moveBlob(st *blobStore, src *branch, hash, srcPath string, size int64) (int64, error) {
	dst, err := st.pickBranch(size)
	if err != nil {
		return 0, err
	}
	dest, err := PathFromHash(dst.path, hash)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return 0, err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".drain-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	h, err := metadata.NewHash()
	if err != nil {
		tmp.Close()
		return 0, err
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, err
	}
	if hex.EncodeToString(h.Sum(nil)) != hash {
		return 0, errChecksumMismatch
	}
	if err := os.Link(tmp.Name(), dest); err != nil && !errors.Is(err, fs.ErrExist) {
		return 0, err
	}
	if d, err := os.Open(filepath.Dir(dest)); err == nil {
		d.Sync()
		d.Close()
	}
	removeCopy(src, srcPath)
	return n, nil
}

func removeCopy(b *branch, path string) {
	if err := os.Remove(path); err == nil || os.IsNotExist(err) {
		pruneShardDirs(b.path, path)
	}
}
