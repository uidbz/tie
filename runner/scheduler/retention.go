package scheduler

// Durable-history retention: the scheduler owns the live job set, and it is
// also the one process that outlives jobs, so it is the one that has to
// enforce an operator's history window. Without this the store only ever
// grows: the API has no delete-everything path and the engine keeps no
// reference counts, so a runner left unconfigured accumulates every job it
// has ever run (see docs/job-logs.md, "Retention, and the space a delete
// cannot reclaim").

import (
	"log/slog"
	"time"
)

// reapInterval is how far apart two store sweeps are. Daily: the sweep reads
// the whole history to find what is out of the window, and a day of extra
// records is cheap next to the store the runner already carries. A var holding
// the default so a test can build a manager with a shorter one and watch the
// cadence without waiting a day.
var reapInterval = 24 * time.Hour

// ReapHistory deletes job and pipeline history older than RetentionDays from
// the durable store and reports how many records went away. A reaped job takes
// its spilled log file with it — retention that dropped the record and kept a
// multi-megabyte file would still be paying for what it removed (the store
// handles that pairing, see runner/store).
//
// With no RetentionDays configured this is a no-op: keeping history is the
// default, and pruning it is a decision the operator makes in the config.
// StartCleanUp drives this on reapInterval; it is exported so a caller (a test,
// or an operator command later) can force a sweep now.
func (m *Manager) ReapHistory() (jobs, pipelines int, err error) {
	days := m.retentionDays()
	if days <= 0 {
		return 0, 0, nil
	}
	jobs, pipelines, err = m.cfg.Store.ReapRetention(days)
	switch {
	case err != nil:
		slog.Error("Job history sweep failed", "keep_days", days, "error", err)
	case jobs > 0 || pipelines > 0:
		slog.Info("Job history swept", "keep_days", days, "jobs", jobs, "pipelines", pipelines)
	}
	return jobs, pipelines, err
}

// retentionDays reads the configured window through its accessor: 0 or an
// unset accessor means this runner keeps everything.
func (m *Manager) retentionDays() int {
	if m.cfg.RetentionDays == nil {
		return 0
	}
	return m.cfg.RetentionDays()
}

// reapStoreIfDue is the cleanup loop's share of retention: sweep the durable
// store when the window is configured and the last sweep is older than every.
// The interval arrives as an argument because the loop reads it once, at
// StartCleanUp — a goroutine that outlives its manager must not be reading a
// package default another test is changing. A fresh manager is due at once, so
// a runner restarted more often than it sweeps still enforces its policy
// instead of deferring it forever, and a failed sweep leaves the schedule alone
// so the next cleanup tick retries rather than waiting out a day.
func (m *Manager) reapStoreIfDue(now time.Time, every time.Duration) {
	if m.retentionDays() <= 0 {
		return
	}
	m.mu.Lock()
	due := m.lastReap.IsZero() || !now.Before(m.lastReap.Add(every))
	m.mu.Unlock()
	if !due {
		return
	}
	if _, _, err := m.ReapHistory(); err != nil {
		return
	}
	m.mu.Lock()
	m.lastReap = now
	m.mu.Unlock()
}
