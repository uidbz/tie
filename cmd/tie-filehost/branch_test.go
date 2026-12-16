package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDisks makes statDisk report fixed space per branch path for one test.
func fakeDisks(t *testing.T, space map[string]diskSpace) {
	t.Helper()
	old := statDisk
	statDisk = func(path string) (diskSpace, error) {
		if sp, ok := space[path]; ok {
			return sp, nil
		}
		return diskSpace{total: 1 << 40, free: 1 << 40, known: true}, nil
	}
	t.Cleanup(func() { statDisk = old })
}

// newBranchDirs creates n initialized branch directories for store and
// returns their configs (with IDs, as init-branch prints them).
func newBranchDirs(t *testing.T, store string, n int) []BranchConfig {
	t.Helper()
	root := t.TempDir()
	var cfgs []BranchConfig
	for i := range n {
		p := filepath.Join(root, "disk"+string(rune('a'+i)))
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		id, err := initBranch(p, store, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		cfgs = append(cfgs, BranchConfig{Path: p, ID: id})
	}
	return cfgs
}

// multiStore configures one store "default" over n fresh branches and returns
// the server, the store and the branch paths.
func multiStore(t *testing.T, n int, policy string) (*server, *blobStore, []string) {
	t.Helper()
	cfgs := newBranchDirs(t, "default", n)
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Policy: policy, Branches: cfgs}}}); err != nil {
		t.Fatal(err)
	}
	return srv, srv.storeByName("default"), branchPaths(cfgs)
}

func put(t *testing.T, st *blobStore, data []byte) (string, string) {
	t.Helper()
	h, _, _, err := putBlob(st, bytes.NewReader(data), "", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := st.locate(h)
	if !ok {
		t.Fatalf("blob %s not found after upload", h)
	}
	return h, c.b.path
}

func TestParseFreeSpec(t *testing.T) {
	cases := []struct {
		in    string
		total uint64
		want  uint64
		bad   bool
	}{
		{"", 1000, 0, false},
		{"5%", 1000, 50, false},
		{"50GB", 0, 50e9, false},
		{"512MiB", 0, 512 << 20, false},
		{"1T", 0, 1 << 40, false},
		{"1.5G", 0, 3 << 29, false},
		{"4096", 0, 4096, false},
		{"100%", 0, 0, true},
		{"-1", 0, 0, true},
		{"3 parsecs", 0, 0, true},
	}
	for _, c := range cases {
		f, err := parseFreeSpec(c.in)
		if (err != nil) != c.bad {
			t.Errorf("parseFreeSpec(%q) err = %v, want bad=%v", c.in, err, c.bad)
			continue
		}
		if !c.bad && f.floor(c.total) != c.want {
			t.Errorf("parseFreeSpec(%q).floor(%d) = %d, want %d", c.in, c.total, f.floor(c.total), c.want)
		}
	}
}

func TestConfigRefusesAmbiguousStores(t *testing.T) {
	dir := t.TempDir()
	good := newBranchDirs(t, "a", 1)[0]
	bad := []BlobPathConfig{
		{Name: "a", Path: dir, Branches: []BranchConfig{good}},                            // both forms
		{Name: "a", Policy: "lfs", Branches: []BranchConfig{good}},                        // unknown policy
		{Name: "a", Branches: []BranchConfig{{Path: good.Path, ID: good.ID, Mode: "wo"}}}, // unknown mode
		{Name: "a", Branches: []BranchConfig{good, good}},                                 // listed twice
		{Name: "a", Branches: []BranchConfig{{Path: good.Path}}},                          // no ID
	}
	for i, sp := range bad {
		srv := &server{}
		if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{sp}}); err == nil {
			t.Errorf("case %d: config %+v accepted", i, sp)
		}
	}
	srv := &server{}
	err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "a", Path: dir}, {Name: "b", Path: dir}}})
	if err == nil {
		t.Error("two stores sharing one directory were accepted")
	}
}

// TestMissingIDNamesTheFix: a branch configured without an ID is refused with
// a message that says what to paste (when the disk already has an identity)
// or what to run (when it does not).
func TestMissingIDNamesTheFix(t *testing.T) {
	disk := newBranchDirs(t, "s", 1)[0]
	srv := &server{}
	err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "s", Branches: []BranchConfig{{Path: disk.Path}}}}})
	if err == nil || !strings.Contains(err.Error(), disk.ID) {
		t.Errorf("missing ID on an initialized disk: %v, want the ID %s in the message", err, disk.ID)
	}
	fresh := t.TempDir()
	err = srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "s", Branches: []BranchConfig{{Path: fresh}}}}})
	if err == nil || !strings.Contains(err.Error(), "init-branch") {
		t.Errorf("missing ID on a fresh directory: %v, want a pointer to init-branch", err)
	}
}

// TestUnmountedDiskGoesOffline: an empty mount point — the configured ID, no
// .tie-branch — is offline and is never initialized by the server; once the
// disk is back (at any path, matched by ID) it is online again.
func TestUnmountedDiskGoesOffline(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 2)
	if err := os.Remove(filepath.Join(cfgs[0].Path, branchIDFileName)); err != nil {
		t.Fatal(err)
	}
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Branches: cfgs}}}); err != nil {
		t.Fatal(err)
	}
	a := srv.storeByName("default").branches[0]
	if a.online || a.id != cfgs[0].ID {
		t.Fatalf("unmounted branch: online=%v id=%q, want offline under %s", a.online, a.id, cfgs[0].ID)
	}
	if _, err := os.Stat(filepath.Join(cfgs[0].Path, branchIDFileName)); err == nil {
		t.Fatal("the server initialized the empty mount point")
	}
	if off := srv.offlineBranches(); len(off) != 1 {
		t.Errorf("offlineBranches = %v, want one", off)
	}
	// Remounted elsewhere: the identity travels with the disk.
	moved := filepath.Join(t.TempDir(), "moved")
	os.MkdirAll(moved, 0755)
	if err := writeBranchIdentity(moved, branchIdentity{ID: cfgs[0].ID, Store: "default"}); err != nil {
		t.Fatal(err)
	}
	cfgs[0].Path = moved
	srv = &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Branches: cfgs}}}); err != nil {
		t.Fatal(err)
	}
	if b := srv.storeByName("default").branches[0]; !b.online {
		t.Errorf("remounted branch is offline: %s", b.offlineReason)
	}
}

func TestBranchIdentityRefusals(t *testing.T) {
	cfg := newBranchDirs(t, "default", 1)[0]
	srv := &server{}
	err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "other", Branches: []BranchConfig{cfg}}}})
	if err == nil || !strings.Contains(err.Error(), "belongs to store") {
		t.Errorf("a disk of another store was adopted: %v", err)
	}
	wrong := cfg
	wrong.ID = "not-this-one"
	err = srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Branches: []BranchConfig{wrong}}}})
	if err == nil {
		t.Error("a branch whose identity differs from the configured ID was accepted")
	}
	if _, err := initBranch(cfg.Path, "default", time.Now()); err == nil {
		t.Error("init-branch re-initialized a disk that already has an identity")
	}
}

func TestInitBranchCommand(t *testing.T) {
	dir := t.TempDir()
	if code := initBranchMain([]string{"-store", "media", dir}); code != 0 {
		t.Fatalf("init-branch exit %d", code)
	}
	id, err := readBranchIdentity(dir)
	if err != nil || id.Store != "media" || id.ID == "" {
		t.Fatalf("identity after init-branch = %+v, %v", id, err)
	}
	if code := initBranchMain([]string{"-store", "media", dir}); code != 1 {
		t.Errorf("second init-branch exit %d, want 1 (refused)", code)
	}
	if code := initBranchMain([]string{dir}); code != 2 {
		t.Errorf("init-branch without -store exit %d, want 2", code)
	}
}
