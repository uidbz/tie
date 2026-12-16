package main

// The optional status listener (StatusListen): a tiny HTTP server beside the
// SMB one, so an admin view can see a tie-smb at all. It serves only:
//
//	GET /-/version      build info (any configured account)
//	GET /-/admin/stats  read-only state (an account with Role = "admin")
//
// It uses the same [[Users]] as the share and has no anonymous access. It is
// plain HTTP: bind it to localhost, or put a TLS proxy in front.

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/internal/procstats"
	"github.com/uidbz/tie/io/smbfs"
	"github.com/uidbz/tie/io/tiefs"
	"github.com/uidbz/tie/version"
)

// smbStatsReply is the GET /-/admin/stats body. Fields are only ever added.
type smbStatsReply struct {
	Server  string            `json:"server"`
	Time    string            `json:"time"`
	Process procstats.Process `json:"process"`
	Share   smbShareStats     `json:"share"`
	// TripleStore is where the tree's triples live (URL or local file);
	// FileHost the filehost blobs are read from and uploaded to.
	TripleStore string `json:"triplestore"`
	FileHost    string `json:"filehost"`
	Cache       struct {
		MaxBytes int64 `json:"max_bytes"`
		Bytes    int64 `json:"bytes"`
		Entries  int   `json:"entries"`
	} `json:"cache"`
	// PendingWrites are files staged on the share, not yet committed to tie.
	PendingWrites int `json:"pending_writes"`
	// Spooled are failed commits whose bytes were kept in SpoolDir: non-zero
	// means there is something to recover.
	Spooled  int    `json:"spooled"`
	SpoolDir string `json:"spool_dir"`
}

type smbShareStats struct {
	Name       string         `json:"name"`
	ListenOn   string         `json:"listen_on"`
	ServerName string         `json:"server_name"`
	ReadOnly   bool           `json:"read_only"`
	Verify     bool           `json:"verify"`
	Users      []smbUserStats `json:"users"`
}

type smbUserStats struct {
	Name string `json:"name"`
	// Role is the effective role: "read" for everyone on a read-only database.
	Role string `json:"role"`
}

// statusInfo is what the status listener reports, fixed at start-up apart
// from the live counters read through share and tree.
type statusInfo struct {
	cfg         SMBConfig
	readOnly    bool
	users       []smbUserStats
	tripleStore string
	fileHost    string
	share       *smbfs.Share
	tree        *tiefs.Tree
}

func (si *statusInfo) stats(now time.Time) smbStatsReply {
	rep := smbStatsReply{
		Server:      "tie-smb",
		Time:        now.UTC().Format(time.RFC3339),
		Process:     procstats.Snapshot("tie-smb"),
		TripleStore: si.tripleStore,
		FileHost:    si.fileHost,
		Share: smbShareStats{
			Name: si.cfg.ShareName, ListenOn: si.cfg.ListenOn, ServerName: si.cfg.ServerName,
			ReadOnly: si.readOnly, Verify: si.cfg.Verify, Users: si.users,
		},
		PendingWrites: si.share.PendingWrites(),
		Spooled:       si.tree.Spooled(),
		SpoolDir:      si.tree.SpoolDir(),
	}
	rep.Cache.MaxBytes = int64(si.cfg.CacheSizeGB) << 30
	rep.Cache.Bytes, rep.Cache.Entries = si.tree.CacheStats()
	return rep
}

// startStatus binds StatusListen and serves the status routes in the
// background, returning the bound address. An empty StatusListen disables it.
func startStatus(si *statusInfo) (string, error) {
	if si.cfg.StatusListen == "" {
		return "", nil
	}
	users := make([]auth.UserConfig, 0, len(si.cfg.Users))
	for _, u := range si.cfg.Users {
		users = append(users, auth.UserConfig{Username: u.Username, Password: u.Password, Role: u.Role})
	}
	store, err := auth.BuildStore(users, "none", auth.RoleNone)
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/version", store.RequireAuthenticated(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		version.WriteJSON(w, "tie-smb")
	}))
	mux.HandleFunc("GET /-/admin/stats", store.Require(auth.AccessAdmin, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(si.stats(time.Now())); err != nil {
			slog.Error("status: encoding stats", "err", err)
		}
	}))
	ln, err := net.Listen("tcp", si.cfg.StatusListen)
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("status listener", "err", err)
		}
	}()
	slog.Info("status listener", "addr", "http://"+ln.Addr().String())
	return ln.Addr().String(), nil
}
