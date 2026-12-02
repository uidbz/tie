package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/uidbz/tie/runner/api"
)

// Fleet stats merge: /api/stats answers for one runner locally and fans
// out to backends otherwise, so an operator gets one fleet-wide answer.

// StatsTimeout is how long one backend gets to answer a stats request.
// Generous for a healthy runner — the answer is an aggregate the store keeps
// cheap — and far below the patience of whoever asked for the fleet view: a
// fan-out is only ever as fast as its slowest member, so an unreachable host has
// to cost one deadline, not the request. The 60 s ad-hoc client this replaces
// cost a full minute per black-holed host (TCP accepted, nothing ever answered),
// paid in sequence, with nothing said about which host it was waiting for.
const StatsTimeout = 8 * time.Second

// StatsError says why one backend is missing from a fleet answer, in two
// registers: Reason is the short operator-facing wording that goes on the wire,
// Err is the transport detail that stays in the log (it quotes the backend URL,
// and /api/stats is not authenticated).
type StatsError struct {
	Backend string
	Reason  string
	Err     error
}

func (e *StatsError) Error() string {
	return fmt.Sprintf("backend %s: %s: %v", e.Backend, e.Reason, e.Err)
}

func (e *StatsError) Unwrap() error { return e.Err }

// FetchStats retrieves one backend's stats (asked with local=true so the
// backend does not fan out in turn). ctx is the call's deadline; a nil client
// uses StatsTimeout.
func FetchStats(ctx context.Context, client *http.Client, backend string, since int64) (*api.JobStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = &http.Client{Timeout: StatsTimeout}
	}
	url := fmt.Sprintf("%s/api/stats?local=true&since=%d", backend, since)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &StatsError{Backend: backend, Reason: "bad backend URL", Err: err}
	}
	resp, err := client.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return nil, &StatsError{Backend: backend, Reason: "no answer before the deadline", Err: err}
		case errors.Is(err, context.Canceled):
			return nil, &StatsError{Backend: backend, Reason: "request abandoned", Err: err}
		default:
			return nil, &StatsError{Backend: backend, Reason: "not reachable", Err: err}
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &StatsError{
			Backend: backend,
			Reason:  fmt.Sprintf("status %d", resp.StatusCode),
			Err:     fmt.Errorf("backend %s returned %s", backend, resp.Status),
		}
	}

	var stats api.JobStats
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, &StatsError{Backend: backend, Reason: "unreadable reply", Err: err}
	}
	return &stats, nil
}

// FleetStats asks every backend for its local numbers at the same time, each
// with its own deadline, and returns what answered together with the backends
// that are missing, named.
//
// Concurrent because the caller is waiting on the fleet: asked in sequence, the
// request paid every backend's latency one after another, and one host that
// accepts connections and never replies put a full timeout in front of an
// operator who was trying to find out which host that was. Answers are collected
// per backend slot rather than as they arrive, so the merged numbers do not move
// between two identical requests (the merge pools averages pairwise, which is
// order-dependent).
//
// One goroutine per configured backend, which is a handful of runners by
// construction and never a caller-supplied count.
func FleetStats(ctx context.Context, backends []string, since int64, timeout time.Duration) ([]*api.JobStats, []api.MissingBackend) {
	if len(backends) == 0 {
		return nil, nil
	}
	if timeout <= 0 {
		timeout = StatsTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := &http.Client{Timeout: timeout}

	answered := make([]*api.JobStats, len(backends))
	missed := make([]*StatsError, len(backends))
	var wg sync.WaitGroup
	for i, backend := range backends {
		wg.Add(1)
		go func(i int, backend string) {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			stats, err := FetchStats(callCtx, client, backend, since)
			if err == nil {
				answered[i] = stats
				return
			}
			var se *StatsError
			if errors.As(err, &se) {
				missed[i] = se
			} else {
				missed[i] = &StatsError{Backend: backend, Reason: "failed", Err: err}
			}
		}(i, backend)
	}
	wg.Wait()

	var remotes []*api.JobStats
	var failed []api.MissingBackend
	for i, backend := range backends {
		if answered[i] != nil {
			remotes = append(remotes, answered[i])
			continue
		}
		// The log carries the whole error, the reply the short reason: whoever
		// reads the reply learns which runner is missing and why in one line,
		// and whoever reads the log learns what actually went wrong.
		slog.Warn("Fleet stats: backend did not contribute",
			"backend", backend, "deadline", timeout, "reason", missed[i].Reason, "error", missed[i].Err)
		failed = append(failed, api.MissingBackend{Backend: backend, Reason: missed[i].Reason})
	}
	return remotes, failed
}

// MergeStats combines local and remote stats into one fleet-wide
// aggregate. Averages are pooled pairwise (the running-average form older
// dashboards parse); maxima win; keyed slices sum by key; the per-month
// active-user sets union and collapse to counts.
func MergeStats(local *api.JobStats, remotes ...*api.JobStats) *api.JobStats {
	merged := *local // copy

	for _, r := range remotes {
		merged.Running += r.Running
		merged.Queued += r.Queued
		merged.Total += r.Total
		merged.Succeeded += r.Succeeded
		merged.Failed += r.Failed
		merged.Cancelled += r.Cancelled
		merged.OOMKills += r.OOMKills
		merged.ProdJobs += r.ProdJobs
		merged.DebugJobs += r.DebugJobs

		if r.AvgRuntimeSeconds > 0 {
			merged.AvgRuntimeSeconds = (merged.AvgRuntimeSeconds + r.AvgRuntimeSeconds) / 2
		}
		if r.MaxRuntimeSeconds > merged.MaxRuntimeSeconds {
			merged.MaxRuntimeSeconds = r.MaxRuntimeSeconds
		}

		if r.AvgPeakMemMB > 0 {
			merged.AvgPeakMemMB = (merged.AvgPeakMemMB + r.AvgPeakMemMB) / 2
		}
		if r.MaxPeakMemMB > merged.MaxPeakMemMB {
			merged.MaxPeakMemMB = r.MaxPeakMemMB
		}

		merged.MonthlyUsage = mergeMonthCounts(merged.MonthlyUsage, r.MonthlyUsage)
		merged.JobsByUser = mergeNameCounts(merged.JobsByUser, r.JobsByUser)
		merged.PopularImages = mergeNameCounts(merged.PopularImages, r.PopularImages)
		merged.JobsByType = mergeNameCounts(merged.JobsByType, r.JobsByType)

		// Union active user sets per month.
		for month, users := range r.ActiveUsers {
			if merged.ActiveUsers == nil {
				merged.ActiveUsers = make(map[string][]string)
			}
			merged.ActiveUsers[month] = append(merged.ActiveUsers[month], users...)
		}
	}

	if terminal := merged.Succeeded + merged.Failed + merged.Cancelled; terminal > 0 {
		merged.SuccessRate = float64(merged.Succeeded) / float64(terminal)
	}

	merged.ActiveUsersPerMonth = nil
	for month, users := range merged.ActiveUsers {
		uniqueUsers := make(map[string]bool)
		for _, u := range users {
			uniqueUsers[u] = true
		}
		merged.ActiveUsersPerMonth = append(merged.ActiveUsersPerMonth, api.MonthCount{Month: month, Count: len(uniqueUsers)})
	}

	// ActiveUsers is the internal union buffer; it never goes on the wire.
	merged.ActiveUsers = nil

	return &merged
}

func mergeMonthCounts(a, b []api.MonthCount) []api.MonthCount {
	counts := make(map[string]int)
	for _, item := range a {
		counts[item.Month] += item.Count
	}
	for _, item := range b {
		counts[item.Month] += item.Count
	}
	var result []api.MonthCount
	for name, count := range counts {
		result = append(result, api.MonthCount{Month: name, Count: count})
	}
	return result
}

func mergeNameCounts(a, b []api.NameCount) []api.NameCount {
	counts := make(map[string]int)
	for _, item := range a {
		counts[item.Name] += item.Count
	}
	for _, item := range b {
		counts[item.Name] += item.Count
	}
	var result []api.NameCount
	for name, count := range counts {
		result = append(result, api.NameCount{Name: name, Count: count})
	}
	return result
}
