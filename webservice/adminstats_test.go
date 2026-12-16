package webservice

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/tiedb"
)

// TestHandleAdminStats: only an admin account reads the triplestore's stats,
// and the reply carries the process and every loaded collection.
func TestHandleAdminStats(t *testing.T) {
	store, err := auth.BuildStore([]auth.UserConfig{
		{Username: "boss", Password: "pw", Role: "admin"},
		{Username: "writer", Password: "pw", Role: "write"},
	}, "read", auth.RoleNone)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ws := NewWebservice(WebserviceConfig{DbPath: dir, Auth: store})
	ws.HandleAdminStats("tie-triplestore")
	col := ws.db.GetCollection(tiedb.CollectionKey{Database: dir, Collection: "Main"})
	col.Add("k", "rel", "v")
	srv := httptest.NewServer(ws.mux)
	t.Cleanup(srv.Close)

	get := func(user string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/-/admin/stats", nil)
		if user != "" {
			req.SetBasicAuth(user, "pw")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for user, want := range map[string]int{"": 401, "writer": 403, "boss": 200} {
		resp := get(user)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET /-/admin/stats as %q = %d, want %d", user, resp.StatusCode, want)
		}
	}

	resp := get("boss")
	defer resp.Body.Close()
	var rep AdminStatsReply
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		t.Fatal(err)
	}
	if rep.Process.Server != "tie-triplestore" || rep.Process.Build.Version == "" || rep.Process.HeapAllocBytes == 0 {
		t.Errorf("process = %+v", rep.Process)
	}
	if len(rep.Collections) != 1 || rep.Collections[0].Collection != "Main" || rep.Collections[0].Entries == 0 {
		t.Errorf("collections = %+v, want the loaded Main", rep.Collections)
	}
}
