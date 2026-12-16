package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/uidbz/tie/client"
	"github.com/uidbz/tie/io/smbfs"
	"github.com/uidbz/tie/io/tiefs"
)

// TestStatusListener: off by default; when on, /-/version needs any account,
// /-/admin/stats an admin one, and the stats describe the share.
func TestStatusListener(t *testing.T) {
	if addr, err := startStatus(&statusInfo{}); err != nil || addr != "" {
		t.Fatalf("an empty StatusListen started a listener: %q, %v", addr, err)
	}

	tc := client.NewTieClient(client.TestingConfig())
	host := client.FileHost{URL: "http://127.0.0.1:1"}
	tree := tiefs.NewTree(tc, host, 1, false)
	t.Cleanup(func() { tree.Close() })
	cfg := defaultConfig()
	cfg.StatusListen = "127.0.0.1:0"
	cfg.ShareName = "tie"
	cfg.Users = []User{{Username: "ops", Password: "pw", Role: "admin"}, {Username: "bob", Password: "pw", Role: "read"}}
	addr, err := startStatus(&statusInfo{
		cfg: cfg, users: []smbUserStats{{"ops", "admin"}, {"bob", "read"}},
		tripleStore: tc.Target(), fileHost: host.URL, share: smbfs.NewShare(tree), tree: tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path, user string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		if user != "" {
			req.SetBasicAuth(user, "pw")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	cases := []struct {
		path, user string
		want       int
	}{
		{"/-/version", "", 401}, {"/-/version", "bob", 200},
		{"/-/admin/stats", "", 401}, {"/-/admin/stats", "bob", 403}, {"/-/admin/stats", "ops", 200},
	}
	for _, c := range cases {
		resp := get(c.path, c.user)
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("GET %s as %q = %d, want %d", c.path, c.user, resp.StatusCode, c.want)
		}
	}
	resp := get("/-/admin/stats", "ops")
	defer resp.Body.Close()
	var rep smbStatsReply
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		t.Fatal(err)
	}
	if rep.Server != "tie-smb" || rep.Share.Name != "tie" || len(rep.Share.Users) != 2 || rep.FileHost != host.URL || rep.Cache.MaxBytes != 1<<30 {
		t.Errorf("stats = %+v", rep)
	}
	if rep.Process.Build.Version == "" {
		t.Error("no process block")
	}
}
