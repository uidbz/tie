package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/metadata"
)

func adminServer(t *testing.T, srv *server) *httptest.Server {
	t.Helper()
	store, err := auth.BuildStore([]auth.UserConfig{
		{Username: "boss", Password: "pw", Role: "admin"},
		{Username: "uploader", Password: "pw", Role: "write"},
	}, "write", auth.RoleWrite)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.routes(mux, store)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return hs
}

func getStats(t *testing.T, hs *httptest.Server, user string) (*http.Response, adminStatsReply) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, hs.URL+"/-/admin/stats", nil)
	if user != "" {
		req.SetBasicAuth(user, "pw")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rep adminStatsReply
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
			t.Fatal(err)
		}
	}
	return resp, rep
}

// TestAdminStatsNeedsAdmin: anonymous write access (the filehost default) and
// a write account do not reach the admin API; an admin account does.
func TestAdminStatsNeedsAdmin(t *testing.T) {
	srv, _, _ := multiStore(t, 1, "")
	hs := adminServer(t, srv)
	if resp, _ := getStats(t, hs, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous stats = %d, want 401", resp.StatusCode)
	}
	if resp, _ := getStats(t, hs, "uploader"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("write-role stats = %d, want 403", resp.StatusCode)
	}
	if resp, _ := getStats(t, hs, "boss"); resp.StatusCode != http.StatusOK {
		t.Errorf("admin stats = %d, want 200", resp.StatusCode)
	}
}

func TestAdminStatsReportsBranches(t *testing.T) {
	srv, st, paths := multiStore(t, 2, "mfs")
	fakeDisks(t, map[string]diskSpace{
		paths[0]: {total: 1000, free: 250, known: true},
		paths[1]: {total: 2000, free: 1500, known: true},
	})
	st.branches[0].minFree = freeSpec{fraction: 0.1}
	put(t, st, []byte("counted"))
	st.branches[1].scanUsage()
	st.branches[0].online, st.branches[0].offlineReason = false, "test"
	hs := adminServer(t, srv)

	_, rep := getStats(t, hs, "boss")
	if len(rep.Stores) != 1 {
		t.Fatalf("stores = %+v", rep.Stores)
	}
	s := rep.Stores[0]
	if s.Name != "default" || !s.Default || s.Policy != "mfs" || len(s.Branches) != 2 {
		t.Fatalf("store stats = %+v", s)
	}
	a, b := s.Branches[0], s.Branches[1]
	if a.Online || a.OfflineReason != "test" || a.ID == "" || a.MinFreeSpace != "10%" {
		t.Errorf("offline branch stats = %+v", a)
	}
	if !b.Online || !b.SpaceKnown || b.TotalBytes != 2000 || b.FreeBytes != 1500 || b.FreeFraction != 0.75 {
		t.Errorf("online branch space = %+v", b)
	}
	if b.Blobs != 1 || b.BlobBytes != int64(len("counted")) || b.ScannedAt == "" {
		t.Errorf("online branch usage = %+v", b)
	}
	if !strings.Contains(strings.Join(srv.offlineBranches(), ","), paths[0]) {
		t.Errorf("offlineBranches = %v", srv.offlineBranches())
	}

	srv.stats.recordReap(time.Unix(100, 0), time.Unix(160, 0), 3, 1, nil)
	_, rep = getStats(t, hs, "boss")
	if r := rep.Reaper; r.Passes != 1 || r.LastRemoved != 3 || r.LastKept != 1 || r.LastFinish == "" {
		t.Errorf("reaper stats = %+v", r)
	}
}

// TestLegacyStoreStillWorks: the single-Path form needs no ID in its config;
// it gains an identity file on first start and serves as before.
func TestLegacyStoreStillWorks(t *testing.T) {
	dir := t.TempDir()
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPath: dir}); err != nil {
		t.Fatal(err)
	}
	st := srv.storeByName("")
	if len(st.branches) != 1 || !st.branches[0].online {
		t.Fatalf("legacy store = %+v", st)
	}
	h, on := put(t, st, []byte(metadata.DirHeader))
	if on != dir {
		t.Errorf("legacy upload placed on %s, want %s", on, dir)
	}
	if _, ok := srv.findBlob(h); !ok {
		t.Error("legacy blob not found")
	}
	id, err := readBranchIdentity(dir)
	if err != nil {
		t.Fatalf("legacy store has no identity file: %v", err)
	}
	// A restart adopts the same identity rather than minting another.
	srv2 := &server{}
	if err := srv2.initStores(FilehostConfig{BlobPath: dir}); err != nil {
		t.Fatal(err)
	}
	if got := srv2.storeByName("").branches[0].id; got != id.ID {
		t.Errorf("restart changed the legacy store's ID: %s -> %s", id.ID, got)
	}
	if _, err := os.Stat(filepath.Join(dir, branchIDFileName)); err != nil {
		t.Error(err)
	}
}
