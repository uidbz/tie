package main

// Per-branch usage counts for /-/admin/stats. Counting blobs means walking the
// shard tree, which on a large store takes minutes, so it never happens on the
// request path: a background scan sets each branch's counts at start-up and
// every UsageScanInterval, and uploads and sweeps adjust them in between. The
// numbers are therefore approximate between scans; the stats reply carries the
// time of the last scan so a reader can tell.

import (
	"io/fs"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/uidbz/tie/metadata"
)

// defaultUsageScanInterval is how often branches are recounted when
// UsageScanInterval is not set.
const defaultUsageScanInterval = 6 * time.Hour

// startUsageScans counts every online branch once now and then every interval
// (interval <= 0: only the start-up scan).
func startUsageScans(interval time.Duration, srv *server) {
	go func() {
		srv.scanUsageAll()
		if interval <= 0 {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			srv.scanUsageAll()
		}
	}()
}

func (s *server) scanUsageAll() {
	for _, st := range s.stores {
		for _, b := range st.branches {
			if b.online {
				b.scanUsage()
			}
		}
	}
}

// scanUsage walks one branch and sets its blob count and byte total.
func (b *branch) scanUsage() {
	start := time.Now()
	var n, total int64
	filepath.WalkDir(b.path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // a shard removed mid-walk by the reaper
		}
		if d.IsDir() {
			return skipReservedDir(b.path, path, d)
		}
		if !metadata.IsHexHash(d.Name()) {
			return nil
		}
		if info, err := d.Info(); err == nil {
			n++
			total += info.Size()
		}
		return nil
	})
	b.blobs.Store(n)
	b.bytes.Store(total)
	b.scannedAt.Store(time.Now().Unix())
	slog.Debug("branch usage scanned", "path", b.path, "blobs", n, "bytes", total, "took", time.Since(start).Round(time.Millisecond))
}
