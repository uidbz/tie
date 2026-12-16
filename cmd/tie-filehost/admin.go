package main

// The admin API (ADR 0003): routes under /-/admin/ that need the admin role.
// Phase 1 answers GET /-/admin/stats — what an operator (or the tie-browser
// admin scene, or `tie filehost status`) needs to see how each store and disk
// is doing. The reply shape is a wire format: fields are only ever added.

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uidbz/tie/internal/procstats"
)

// serverStats is the filehost's running state that is not part of a store:
// the reaper's last pass and the read cache's hit counts.
type serverStats struct {
	reapInterval time.Duration
	reapDryRun   bool

	mu         sync.Mutex
	reapPasses int
	lastReap   reapRecord

	cacheMaxBytes int64
	cacheHits     atomic.Int64
	cacheMisses   atomic.Int64
}

type reapRecord struct {
	start, finish   time.Time
	removed, kept   int
	skippedBranches []string
}

// recordReap notes one reaper pass. offline is the list of offline branches at
// the time, which made reapOnce skip the pass.
func (s *serverStats) recordReap(start, finish time.Time, removed, kept int, offline []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reapPasses++
	s.lastReap = reapRecord{start: start, finish: finish, removed: removed, kept: kept, skippedBranches: offline}
}

// adminStatsReply is the GET /-/admin/stats body.
type adminStatsReply struct {
	Server  string            `json:"server"`
	Time    string            `json:"time"`
	Process procstats.Process `json:"process"`
	Stores  []storeStatsReply `json:"stores"`
	Reaper  reaperStatsReply  `json:"reaper"`
	Cache   *cacheStatsReply  `json:"cache,omitempty"`
}

type storeStatsReply struct {
	Name             string             `json:"name"`
	Default          bool               `json:"default"`
	Policy           string             `json:"policy"`
	DefaultRetention string             `json:"default_retention"`
	RetentionEntries int                `json:"retention_entries"`
	DirBlobs         int                `json:"dir_blobs"`
	DirIndexReady    bool               `json:"dir_index_ready"`
	Branches         []branchStatsReply `json:"branches"`
}

type branchStatsReply struct {
	ID            string `json:"id"`
	Path          string `json:"path"`
	Mode          string `json:"mode"`
	Online        bool   `json:"online"`
	OfflineReason string `json:"offline_reason,omitempty"`
	// SpaceKnown is false when the platform has no statfs; the byte fields
	// are then zero.
	SpaceKnown   bool    `json:"space_known"`
	TotalBytes   uint64  `json:"total_bytes"`
	FreeBytes    uint64  `json:"free_bytes"`
	FreeFraction float64 `json:"free_fraction"`
	MinFreeBytes uint64  `json:"min_free_bytes"`
	MinFreeSpace string  `json:"min_free_space,omitempty"`
	// Blobs and BlobBytes are the last usage scan adjusted by uploads and
	// sweeps since; ScannedAt is when that scan finished ("" = not yet).
	Blobs     int64  `json:"blobs"`
	BlobBytes int64  `json:"blob_bytes"`
	ScannedAt string `json:"scanned_at,omitempty"`
	// Quarantined counts the blobs the scrub moved to .quarantine/ (healed
	// or not; an operator removes them).
	Quarantined int `json:"quarantined"`
	// Scrub is the branch's scrub progress (absent when scrubbing is off).
	Scrub *scrubStatsReply `json:"scrub,omitempty"`
}

type scrubStatsReply struct {
	PassStarted  string `json:"pass_started,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
	Complete     bool   `json:"complete"`
	LastComplete string `json:"last_complete,omitempty"`
	Checked      int64  `json:"checked"`
	Corrupt      int64  `json:"corrupt"`
	Unreadable   int64  `json:"unreadable"`
}

type reaperStatsReply struct {
	Enabled  bool   `json:"enabled"`
	Interval string `json:"interval"`
	DryRun   bool   `json:"dry_run"`
	Passes   int    `json:"passes"`
	// The last pass; empty before the first one.
	LastStart   string `json:"last_start,omitempty"`
	LastFinish  string `json:"last_finish,omitempty"`
	LastRemoved int    `json:"last_removed"`
	LastKept    int    `json:"last_kept"`
	// SkippedFor lists the offline branches that made the last pass a no-op.
	SkippedFor []string `json:"skipped_for,omitempty"`
	// HeldBy lists quarantined, unhealed directory manifests (store:hash);
	// the reaper does not sweep while there are any.
	HeldBy []string `json:"held_by,omitempty"`
}

type cacheStatsReply struct {
	MaxBytes int64 `json:"max_bytes"`
	Bytes    int64 `json:"bytes"`
	Entries  int   `json:"entries"`
	Hits     int64 `json:"hits"`
	Misses   int64 `json:"misses"`
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// adminStats assembles the reply. It reads only in-memory state and one statfs
// per branch, so it is cheap enough to poll.
func (s *server) adminStats(now time.Time) adminStatsReply {
	rep := adminStatsReply{Server: "tie-filehost", Time: rfc3339(now), Process: procstats.Snapshot("tie-filehost"), Stores: []storeStatsReply{}}
	for _, st := range s.stores {
		sr := storeStatsReply{
			Name:             st.name,
			Default:          st == s.def,
			Policy:           st.policy.String(),
			DefaultRetention: "infinite",
			Branches:         []branchStatsReply{},
		}
		if st.defaultRetention > 0 {
			sr.DefaultRetention = st.defaultRetention.String()
		}
		st.retention.mu.Lock()
		sr.RetentionEntries = len(st.retention.entries)
		st.retention.mu.Unlock()
		sr.DirBlobs, sr.DirIndexReady = len(st.dirAll()), st.dirsReady()
		for _, b := range st.branches {
			br := branchStatsReply{
				ID:            b.id,
				Path:          b.path,
				Mode:          b.mode.String(),
				Online:        b.online,
				OfflineReason: b.offlineReason,
				MinFreeSpace:  b.minFree.String(),
				Blobs:         b.blobs.Load(),
				BlobBytes:     b.bytes.Load(),
			}
			if at := b.scannedAt.Load(); at > 0 {
				br.ScannedAt = rfc3339(time.Unix(at, 0))
			}
			if b.online {
				br.Quarantined = len(quarantined(b))
			}
			if s.scrub != nil && b.online {
				ss := s.scrub.snapshot(b)
				br.Scrub = &scrubStatsReply{
					PassStarted: rfc3339(ss.PassStarted), Cursor: ss.Cursor, Complete: ss.Complete,
					LastComplete: rfc3339(ss.LastComplete), Checked: ss.Checked, Corrupt: ss.Corrupt, Unreadable: ss.Unreadable,
				}
			}
			if b.online {
				if sp, err := statDisk(b.path); err == nil && sp.known {
					br.SpaceKnown = true
					br.TotalBytes, br.FreeBytes = sp.total, sp.free
					br.FreeFraction = sp.freeFraction()
					br.MinFreeBytes = b.minFree.floor(sp.total)
				}
			}
			sr.Branches = append(sr.Branches, br)
		}
		rep.Stores = append(rep.Stores, sr)
	}

	s.stats.mu.Lock()
	last := s.stats.lastReap
	rep.Reaper = reaperStatsReply{
		Enabled:     s.stats.reapInterval > 0,
		Interval:    s.stats.reapInterval.String(),
		DryRun:      s.stats.reapDryRun,
		Passes:      s.stats.reapPasses,
		LastStart:   rfc3339(last.start),
		LastFinish:  rfc3339(last.finish),
		LastRemoved: last.removed,
		LastKept:    last.kept,
		SkippedFor:  last.skippedBranches,
	}
	s.stats.mu.Unlock()
	rep.Reaper.HeldBy = s.unhealedManifests()

	if s.cache != nil {
		bytes, entries := s.cache.dc.Stats()
		rep.Cache = &cacheStatsReply{
			MaxBytes: s.stats.cacheMaxBytes,
			Bytes:    bytes,
			Entries:  entries,
			Hits:     s.stats.cacheHits.Load(),
			Misses:   s.stats.cacheMisses.Load(),
		}
	}
	return rep
}

// adminStatsHandler answers GET /-/admin/stats.
func (s *server) adminStatsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s.adminStats(time.Now())); err != nil {
		slog.Error("admin stats: encoding reply", "err", err)
	}
}
