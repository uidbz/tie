package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRetireADisk walks the documented procedure: nc, drain, restart, remove.
// Every blob ends up on the remaining disk, still readable, and keeps its
// retention entry — which followed the blob to its new disk's log.
func TestRetireADisk(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 2)
	cfg := func(bs ...BranchConfig) FilehostConfig {
		return FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Policy: "ff", Branches: bs}}}
	}
	srv := &server{}
	if err := srv.initStores(cfg(cfgs...)); err != nil {
		t.Fatal(err)
	}
	st := srv.storeByName("default")
	var hashes []string
	for i := range 5 {
		h, on := put(t, st, []byte(strings.Repeat("blob", i+1)))
		if on != cfgs[0].Path {
			t.Fatalf("ff placed on %s", on)
		}
		hashes = append(hashes, h)
	}
	exp := time.Now().Add(48 * time.Hour).Unix()
	if err := st.retention.recordUpload(hashes[0], exp, "", time.Now().Unix(), false); err != nil {
		t.Fatal(err)
	}

	// 1. nc, 2. drain (the server above stays "running" throughout).
	cfgs[0].Mode = "nc"
	dst, src, err := drainTarget(cfg(cfgs...), "default", cfgs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	sum := drainBranch(dst, src, false, io.Discard)
	if sum.Moved != 5 || sum.Failed != 0 || sum.Corrupt != 0 {
		t.Fatalf("drain = %+v, want 5 moved", sum)
	}
	if left := listBlobs(cfgs[0].Path); len(left) != 0 {
		t.Fatalf("blobs left on the drained disk: %v", left)
	}
	for _, h := range hashes {
		if c, ok := st.locate(h); !ok || c.b.path != cfgs[1].Path {
			t.Errorf("the running server cannot find %s on the new disk: %+v %v", h, c, ok)
		}
	}

	// 3. restart with the branch still listed: records follow the blobs.
	srv = &server{}
	if err := srv.initStores(cfg(cfgs...)); err != nil {
		t.Fatal(err)
	}
	if lines := logLines(t, cfgs[1].Path); len(lines) != 1 || !strings.Contains(lines[0], hashes[0]) {
		t.Errorf("the retention record did not follow its blob: %v", lines)
	}

	// 4. remove the branch.
	srv = &server{}
	if err := srv.initStores(cfg(cfgs[1])); err != nil {
		t.Fatal(err)
	}
	st = srv.storeByName("default")
	if e, ok := st.retention.get(hashes[0]); !ok || e.ExpiresAt != exp {
		t.Errorf("after removing the disk the expiry is %+v, %v; want %d", e, ok, exp)
	}
	for _, h := range hashes {
		if _, ok := st.locate(h); !ok {
			t.Errorf("%s lost with the retired disk", h)
		}
	}
}

func TestDrainRefusals(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 2)
	cfg := FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Branches: cfgs}}}
	if _, _, err := drainTarget(cfg, "default", cfgs[0].ID); err == nil || !strings.Contains(err.Error(), "nc") {
		t.Errorf("draining an rw branch: %v, want a refusal naming nc", err)
	}
	cfgs[0].Mode = "ro"
	if _, _, err := drainTarget(cfg, "default", cfgs[0].ID); err == nil {
		t.Error("draining an ro branch was accepted")
	}
	if _, _, err := drainTarget(cfg, "default", "nope"); err == nil {
		t.Error("an unknown branch ID was accepted")
	}
	one := FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Branches: cfgs[:1]}}}
	if _, _, err := drainTarget(one, "default", cfgs[0].ID); err == nil {
		t.Error("a one-branch store was accepted")
	}
}

// TestDrainLeavesRotAndDryRunMovesNothing: a blob that no longer matches its
// address is not copied anywhere; a dry run counts and moves nothing.
func TestDrainLeavesRotAndDryRunMovesNothing(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 2)
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Policy: "ff", Branches: cfgs}}}); err != nil {
		t.Fatal(err)
	}
	st := srv.storeByName("default")
	good, _ := put(t, st, []byte("good"))
	bad, _ := put(t, st, []byte("rotten"))
	corrupt(t, st, bad)

	cfgs[0].Mode = "nc"
	cfg := FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Policy: "ff", Branches: cfgs}}}
	dst, src, err := drainTarget(cfg, "default", cfgs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum := drainBranch(dst, src, true, io.Discard); sum.Moved != 2 || len(listBlobs(cfgs[1].Path)) != 0 {
		t.Errorf("dry run = %+v and moved %d blobs, want 2 planned and none moved", sum, len(listBlobs(cfgs[1].Path)))
	}
	sum := drainBranch(dst, src, false, io.Discard)
	if sum.Moved != 1 || sum.Corrupt != 1 {
		t.Errorf("drain = %+v, want 1 moved and 1 corrupt", sum)
	}
	if _, err := os.Stat(mustPath(t, cfgs[1].Path, bad)); err == nil {
		t.Error("the rotten blob was copied to the new disk")
	}
	if _, err := os.Stat(mustPath(t, cfgs[0].Path, bad)); err != nil {
		t.Error("the rotten blob was removed from the old disk")
	}
	if _, err := os.Stat(mustPath(t, cfgs[1].Path, good)); err != nil {
		t.Error("the good blob was not moved")
	}
}

func mustPath(t *testing.T, root, hash string) string {
	t.Helper()
	p, err := PathFromHash(root, hash)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
