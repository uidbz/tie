package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uidbz/tie/metadata"
)

// corrupt flips one byte of a stored blob in place: bit rot.
func corrupt(t *testing.T, st *blobStore, hash string) {
	t.Helper()
	c, ok := st.locate(hash)
	if !ok {
		t.Fatalf("%s not stored", hash)
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 0xff
	if err := os.WriteFile(c.path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

// TestScrubQuarantinesRotAndKeepsTheRest: a pass checks every blob, moves the
// one whose bytes changed out of the shard tree (so it reads as missing, not
// as corrupt bytes), keeps its retention entry, and records a complete pass.
func TestScrubQuarantinesRotAndKeepsTheRest(t *testing.T) {
	srv, st, paths := multiStore(t, 2, "")
	var good []string
	for i := range 6 {
		h, _ := put(t, st, []byte(strings.Repeat("good", i+1)))
		good = append(good, h)
	}
	bad, badOn := put(t, st, []byte("this will rot"))
	exp := time.Now().Add(time.Hour).Unix()
	st.retention.recordUpload(bad, exp, "", time.Now().Unix(), false)
	corrupt(t, st, bad)

	sc := newScrubber(srv, time.Hour, -1)
	sc.runDue(time.Now())

	if _, ok := st.locate(bad); ok {
		t.Fatal("the corrupt blob is still served")
	}
	if _, err := os.Stat(filepath.Join(badOn, quarantineDirName, bad)); err != nil {
		t.Errorf("the corrupt blob is not in quarantine: %v", err)
	}
	for _, h := range good {
		if _, ok := st.locate(h); !ok {
			t.Errorf("good blob %s was moved", h)
		}
	}
	for _, b := range st.branches {
		for _, h := range listBlobs(b.path) {
			if h == bad {
				t.Error("a shard walk still lists the quarantined blob")
			}
		}
	}
	if e, ok := st.retention.get(bad); !ok || e.ExpiresAt != exp {
		t.Errorf("the quarantined blob lost its retention entry: %+v %v", e, ok)
	}
	var checked, corrupted int64
	for _, b := range st.branches {
		s := sc.snapshot(b)
		if !s.Complete || s.LastComplete.IsZero() {
			t.Errorf("branch %s pass not complete: %+v", b.path, s)
		}
		checked += s.Checked
		corrupted += s.Corrupt
		if _, err := os.Stat(filepath.Join(b.path, scrubStateName)); err != nil {
			t.Errorf("no progress file on %s", b.path)
		}
	}
	if checked != 7 || corrupted != 1 {
		t.Errorf("checked %d corrupt %d, want 7 and 1", checked, corrupted)
	}
	_ = paths

	// A finished pass is not repeated before the interval.
	sc.runDue(time.Now())
	for _, b := range st.branches {
		if s := sc.snapshot(b); s.Checked == 0 {
			t.Errorf("a pass restarted before its interval on %s", b.path)
		}
	}
}

// TestScrubResumesWhereItStopped: progress survives a restart, so a pass
// over a large store is not started over each time.
func TestScrubResumesWhereItStopped(t *testing.T) {
	srv, st, _ := multiStore(t, 1, "")
	var hashes []string
	for i := range 5 {
		h, _ := put(t, st, []byte(strings.Repeat("x", i+1)))
		hashes = append(hashes, h)
	}
	keys, _, _ := listKeysAfter(st.branches[0].path, "", 10)
	b := st.branches[0]
	// A pass that stopped after the first three keys.
	saveScrubState(b.path, scrubState{PassStarted: time.Now().Add(-time.Minute), Cursor: keys[2], Checked: 3})

	sc := newScrubber(srv, time.Hour, -1)
	sc.runDue(time.Now())
	if s := sc.snapshot(b); !s.Complete || s.Checked != 5 {
		t.Errorf("resumed pass = %+v, want complete with 3+2 checked", s)
	}
}

// TestHealingClearsTheQuarantineHold: a corrupt directory manifest holds the
// reaper (its children are unprotected); re-uploading the good bytes — what
// tie sync-blobs from a backup does — heals it and releases the hold.
func TestHealingClearsTheQuarantineHold(t *testing.T) {
	srv, st, _ := multiStore(t, 1, "")
	child, _ := put(t, st, []byte("child"))
	manifest := []byte(metadata.DirHeader + metadata.DirEntry{Hash: child, Filename: "kid", Size: 5}.Line())
	dir, _ := put(t, st, manifest)
	st.addDir(dir)
	now := time.Now().Unix()
	st.retention.recordUpload(child, now-10, "", now-20, false) // expired, protected only by dir
	corrupt(t, st, dir)

	newScrubber(srv, time.Hour, -1).runDue(time.Now())
	if held := srv.unhealedManifests(); len(held) != 1 {
		t.Fatalf("unhealedManifests = %v, want the quarantined manifest", held)
	}
	if deleted, _ := srv.reapOnce(now, false); deleted != 0 {
		t.Fatal("the reaper swept while a corrupt manifest was unhealed")
	}
	if _, ok := st.locate(child); !ok {
		t.Fatal("the child of a corrupt manifest was deleted")
	}

	// Heal: the good bytes arrive under their address again.
	if _, _, _, err := putBlob(st, bytes.NewReader(manifest), dir, int64(len(manifest))); err != nil {
		t.Fatal(err)
	}
	if held := srv.unhealedManifests(); len(held) != 0 {
		t.Errorf("still held after healing: %v", held)
	}
	if deleted, kept := srv.reapOnce(now, false); deleted != 0 || kept != 1 {
		t.Errorf("after healing reapOnce = (%d, %d), want (0, 1): the healed manifest protects its child", deleted, kept)
	}
}

func TestThrottledReaderPaces(t *testing.T) {
	data := bytes.Repeat([]byte("z"), 200_000)
	start := time.Now()
	r := &throttledReader{r: bytes.NewReader(data), rate: 1_000_000, start: start}
	if n, err := io.Copy(io.Discard, r); err != nil || n != int64(len(data)) {
		t.Fatalf("copied %d, %v", n, err)
	}
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("200 kB at 1 MB/s took %v, want about 200ms", took)
	}
}
