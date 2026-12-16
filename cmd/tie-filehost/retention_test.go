package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reload(t *testing.T, cfgs []BranchConfig) *blobStore {
	t.Helper()
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Policy: "ff", Branches: cfgs}}}); err != nil {
		t.Fatal(err)
	}
	return srv.storeByName("default")
}

func logLines(t *testing.T, dir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, retentionLogName))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// TestRetentionLivesWithItsBlob: an entry is written to the log of the branch
// that holds the blob — and only there — and survives a restart.
func TestRetentionLivesWithItsBlob(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 2)
	st := reload(t, cfgs)
	st.branches[0].mode = modeNC // force placement onto branch 1
	h, on := put(t, st, []byte("expiring"))
	if on != cfgs[1].Path {
		t.Fatalf("placed on %s", on)
	}
	exp := time.Now().Add(time.Hour).Unix()
	if err := st.retention.recordUpload(h, exp, "tok", time.Now().Unix(), false); err != nil {
		t.Fatal(err)
	}
	if n := len(logLines(t, cfgs[0].Path)); n != 0 {
		t.Errorf("branch 0 log has %d lines, want none (the blob is not there)", n)
	}
	if n := len(logLines(t, cfgs[1].Path)); n != 1 {
		t.Errorf("branch 1 log has %d lines, want 1", n)
	}
	st2 := reload(t, cfgs)
	e, ok := st2.retention.get(h)
	if !ok || e.ExpiresAt != exp || e.OwnerTokenHash == "" {
		t.Errorf("after restart: %+v, %v", e, ok)
	}
	// Losing branch 0 loses nothing about branch 1's blobs.
	os.Remove(filepath.Join(cfgs[0].Path, branchIDFileName))
	if e, ok := reload(t, cfgs).retention.get(h); !ok || e.ExpiresAt != exp {
		t.Errorf("with the other disk gone: %+v, %v", e, ok)
	}
}

// TestRetentionLogAppendsAndCompacts: each change is one appended line, the
// newest wins on reload, a torn tail is skipped, and start-up compacts.
func TestRetentionLogAppendsAndCompacts(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 1)
	st := reload(t, cfgs)
	h, _ := put(t, st, []byte("x"))
	now := time.Now().Unix()
	for i := int64(1); i <= 3; i++ {
		if err := st.retention.setRetention(h, now+i*100, "", now+i); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(logLines(t, cfgs[0].Path)); n != 3 {
		t.Fatalf("log has %d lines after 3 changes, want 3 (append-only)", n)
	}
	f, _ := os.OpenFile(filepath.Join(cfgs[0].Path, retentionLogName), os.O_APPEND|os.O_WRONLY, 0644)
	f.WriteString(`{"h":"` + h + `","e":1`) // a crash mid-append
	f.Close()

	st2 := reload(t, cfgs)
	if e, _ := st2.retention.get(h); e.ExpiresAt != now+300 {
		t.Errorf("reloaded expiry %d, want the last whole record %d", e.ExpiresAt, now+300)
	}
	lines := logLines(t, cfgs[0].Path)
	if len(lines) != 1 {
		t.Fatalf("log after start-up compaction = %v, want one line", lines)
	}
	var r logRecord
	if err := json.Unmarshal([]byte(lines[0]), &r); err != nil || r.Hash != h {
		t.Errorf("compacted line %q: %+v %v", lines[0], r, err)
	}
}

// TestSweepCompactsTheLog: a reaped blob's entry leaves the log entirely.
func TestSweepCompactsTheLog(t *testing.T) {
	cfgs := newBranchDirs(t, "default", 1)
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Branches: cfgs}}}); err != nil {
		t.Fatal(err)
	}
	st := srv.storeByName("default")
	gone, _ := put(t, st, []byte("gone"))
	kept, _ := put(t, st, []byte("kept"))
	now := time.Now().Unix()
	st.retention.recordUpload(gone, now-10, "", now-20, false)
	st.retention.recordUpload(kept, now+1000, "", now-20, false)
	if deleted, _ := srv.reapOnce(now, false); deleted != 1 {
		t.Fatalf("reaped %d, want 1", deleted)
	}
	lines := logLines(t, cfgs[0].Path)
	if len(lines) != 1 || !strings.Contains(lines[0], kept) {
		t.Errorf("log after sweep = %v, want only the kept entry", lines)
	}
}

// TestLegacyRetentionFileIsMigrated: a pre-log .tie-retention.json is folded
// into the log on first start and kept as .migrated.
func TestLegacyRetentionFileIsMigrated(t *testing.T) {
	dir := t.TempDir()
	h := hexHash("ab")
	old := map[string]blobRetention{h: {ExpiresAt: 4242, UpdatedAt: 1}}
	data, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, retentionFileName), data, 0644); err != nil {
		t.Fatal(err)
	}
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPath: dir}); err != nil {
		t.Fatal(err)
	}
	if e, ok := srv.storeByName("").retention.get(h); !ok || e.ExpiresAt != 4242 {
		t.Errorf("migrated entry = %+v, %v", e, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, retentionFileName)); !os.IsNotExist(err) {
		t.Error("the legacy file is still in place (it would be read again)")
	}
	if _, err := os.Stat(filepath.Join(dir, retentionFileName+".migrated")); err != nil {
		t.Errorf("the legacy file was not kept as .migrated: %v", err)
	}
	if n := len(logLines(t, dir)); n != 1 {
		t.Errorf("log has %d lines after migration, want 1", n)
	}
}
