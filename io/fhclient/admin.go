package fhclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/uidbz/tie/version"
)

// AdminStats is the GET /-/admin/stats reply (ADR 0003): every store, each of
// its branches (disks) with space and usage, the reaper's last pass and the
// read cache. Fields are only ever added, so an older client ignores what a
// newer filehost reports.
type AdminStats struct {
	Server  string       `json:"server"`
	Time    string       `json:"time"`
	Process ProcessStats `json:"process"`
	Stores  []StoreStats `json:"stores"`
	Reaper  ReaperStats  `json:"reaper"`
	Cache   *CacheStats  `json:"cache,omitempty"`
}

// ProcessStats is the "process" block every tie server's admin stats carry:
// build, uptime and Go runtime memory.
type ProcessStats struct {
	Server         string       `json:"server"`
	Build          version.Info `json:"build"`
	Started        string       `json:"started"`
	UptimeSeconds  int64        `json:"uptime_seconds"`
	Goroutines     int          `json:"goroutines"`
	HeapAllocBytes uint64       `json:"heap_alloc_bytes"`
	HeapSysBytes   uint64       `json:"heap_sys_bytes"`
	SysBytes       uint64       `json:"sys_bytes"`
	NumGC          uint32       `json:"num_gc"`
}

// StoreStats describes one logical store.
type StoreStats struct {
	Name             string        `json:"name"`
	Default          bool          `json:"default"`
	Policy           string        `json:"policy"`
	DefaultRetention string        `json:"default_retention"`
	RetentionEntries int           `json:"retention_entries"`
	DirBlobs         int           `json:"dir_blobs"`
	DirIndexReady    bool          `json:"dir_index_ready"`
	Branches         []BranchStats `json:"branches"`
}

// BranchStats describes one branch (usually one disk) of a store.
type BranchStats struct {
	ID            string  `json:"id"`
	Path          string  `json:"path"`
	Mode          string  `json:"mode"`
	Online        bool    `json:"online"`
	OfflineReason string  `json:"offline_reason,omitempty"`
	SpaceKnown    bool    `json:"space_known"`
	TotalBytes    uint64  `json:"total_bytes"`
	FreeBytes     uint64  `json:"free_bytes"`
	FreeFraction  float64 `json:"free_fraction"`
	MinFreeBytes  uint64  `json:"min_free_bytes"`
	MinFreeSpace  string  `json:"min_free_space,omitempty"`
	// Blobs and BlobBytes are approximate between usage scans; ScannedAt is
	// when the last scan finished ("" = none yet).
	Blobs     int64  `json:"blobs"`
	BlobBytes int64  `json:"blob_bytes"`
	ScannedAt string `json:"scanned_at,omitempty"`
	// Quarantined counts blobs the scrub found corrupt and moved aside.
	Quarantined int `json:"quarantined"`
	// Scrub is the branch's scrub progress (nil when scrubbing is off).
	Scrub *ScrubStats `json:"scrub,omitempty"`
}

// ScrubStats is one branch's scrub progress.
type ScrubStats struct {
	PassStarted  string `json:"pass_started,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
	Complete     bool   `json:"complete"`
	LastComplete string `json:"last_complete,omitempty"`
	Checked      int64  `json:"checked"`
	Corrupt      int64  `json:"corrupt"`
	Unreadable   int64  `json:"unreadable"`
}

// ReaperStats describes the expired-blob reaper.
type ReaperStats struct {
	Enabled     bool     `json:"enabled"`
	Interval    string   `json:"interval"`
	DryRun      bool     `json:"dry_run"`
	Passes      int      `json:"passes"`
	LastStart   string   `json:"last_start,omitempty"`
	LastFinish  string   `json:"last_finish,omitempty"`
	LastRemoved int      `json:"last_removed"`
	LastKept    int      `json:"last_kept"`
	SkippedFor  []string `json:"skipped_for,omitempty"`
	// HeldBy lists quarantined, unhealed directory manifests (store:hash)
	// that keep the reaper from sweeping.
	HeldBy []string `json:"held_by,omitempty"`
}

// CacheStats describes the filehost's read cache.
type CacheStats struct {
	MaxBytes int64 `json:"max_bytes"`
	Bytes    int64 `json:"bytes"`
	Entries  int   `json:"entries"`
	Hits     int64 `json:"hits"`
	Misses   int64 `json:"misses"`
}

// AdminStats fetches GET /-/admin/stats. It needs an account with the admin
// role (401 without credentials, 403 for a read or write account); an older
// filehost without the route answers 404.
func (c *Client) AdminStats(ctx context.Context) (AdminStats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/-/admin/stats", nil)
	if err != nil {
		return AdminStats{}, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return AdminStats{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return AdminStats{}, fmt.Errorf("admin stats: %s (the account needs Role = \"admin\" on the filehost)", resp.Status)
	case http.StatusNotFound:
		return AdminStats{}, fmt.Errorf("admin stats: %s (the filehost predates the admin API)", resp.Status)
	default:
		return AdminStats{}, fmt.Errorf("admin stats: %s%s", resp.Status, readSnip(resp.Body))
	}
	var s AdminStats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return AdminStats{}, err
	}
	return s, nil
}
