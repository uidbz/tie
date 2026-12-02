package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uidbz/tie/runner/api"
)

// Fleet stats fan-out: one deadline per backend, all of them asked at the same
// time, and every backend that did not answer named in the result. The shape
// this replaces asked one at a time with a 60 s client and no context, and
// dropped the errors — so a fleet answer was silently partial and the operator
// found out by counting runners in the answer.

// answeringBackend is a stand-in runner: it replies to the fan-out's
// local=true stats request with fixed numbers, optionally after a delay
// (deadline/concurrency tests) and optionally with a failure (naming tests).
func answeringBackend(t *testing.T, stats *api.JobStats, delay time.Duration, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/stats" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("local") != "true" {
			http.Error(w, "a fan-out must ask a backend to answer for itself", http.StatusBadRequest)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return // the caller gave up; so does the work
			}
		}
		if status != 0 && status != http.StatusOK {
			http.Error(w, "backend having trouble", status)
			return
		}
		json.NewEncoder(w).Encode(stats)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchStatsHonoursTheContextDeadline(t *testing.T) {
	slow := answeringBackend(t, &api.JobStats{Total: 1}, 2*time.Second, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := FetchStats(ctx, nil, slow.URL, 0)
	var se *StatsError
	if !errors.As(err, &se) {
		t.Fatalf("want a *StatsError, got %v", err)
	}
	if se.Reason != "no answer before the deadline" {
		t.Errorf("reason = %q, want the deadline wording", se.Reason)
	}
	if !strings.Contains(se.Error(), slow.URL) {
		t.Errorf("the logged error should name the backend: %v", se)
	}
}

// A black-holed host (TCP accepts, nothing answers) is the case that was
// measured in the field: it has to cost one deadline, not the request.
func TestFetchStatsNotReachable(t *testing.T) {
	dead := answeringBackend(t, &api.JobStats{}, 0, 0)
	dead.Close() // connection refused from here on

	_, err := FetchStats(context.Background(), nil, dead.URL, 0)
	var se *StatsError
	if !errors.As(err, &se) {
		t.Fatalf("want a *StatsError, got %v", err)
	}
	if se.Reason != "not reachable" {
		t.Errorf("reason = %q, want %q", se.Reason, "not reachable")
	}
}

func TestFetchStatsNon200(t *testing.T) {
	bad := answeringBackend(t, nil, 0, http.StatusServiceUnavailable)
	_, err := FetchStats(context.Background(), nil, bad.URL, 0)
	var se *StatsError
	if !errors.As(err, &se) {
		t.Fatalf("want a *StatsError, got %v", err)
	}
	if se.Reason != "status 503" {
		t.Errorf("reason = %q, want %q", se.Reason, "status 503")
	}
}

// Two slow backends cost one deadline each, at the same time — not the sum of
// their latencies. Serial fan-out was the old behaviour.
func TestFleetStatsIsConcurrent(t *testing.T) {
	slow := func() string {
		return answeringBackend(t, &api.JobStats{Total: 10, Succeeded: 10}, 300*time.Millisecond, 0).URL
	}
	backends := []string{slow(), slow()}

	start := time.Now()
	got, missing := FleetStats(context.Background(), backends, "", 0, 2*time.Second)
	elapsed := time.Since(start)

	if len(missing) != 0 {
		t.Fatalf("backends reported missing: %+v", missing)
	}
	if len(got) != 2 {
		t.Fatalf("got %d answers, want 2", len(got))
	}
	if elapsed > 550*time.Millisecond {
		t.Errorf("fan-out took %v; two 300ms backends in parallel should cost ~300ms, not their sum", elapsed)
	}
}

// One dead backend costs its deadline and is named; the others still answer.
func TestFleetStatsNamesTheBackendsThatAreMissing(t *testing.T) {
	good := answeringBackend(t, &api.JobStats{Total: 10, Succeeded: 10}, 0, 0)
	slow := answeringBackend(t, &api.JobStats{Total: 99, Succeeded: 99}, 2*time.Second, 0)
	broken := answeringBackend(t, nil, 0, http.StatusBadGateway)
	dead := answeringBackend(t, &api.JobStats{Total: 7}, 0, 0)
	dead.Close()

	got, missing := FleetStats(context.Background(),
		[]string{dead.URL, good.URL, slow.URL, broken.URL}, "", 0, 150*time.Millisecond)

	if len(got) != 1 || got[0].Total != 10 {
		t.Fatalf("answers to merge: %+v, want just the healthy backend", got)
	}
	if len(missing) != 3 {
		t.Fatalf("missing backends: %+v, want all three unhealthy ones named", missing)
	}
	// Named in configured order, so the reply is stable across requests.
	wantOrder := []string{dead.URL, slow.URL, broken.URL}
	wantReason := []string{"not reachable", "no answer before the deadline", "status 502"}
	for i, m := range missing {
		if m.Backend != wantOrder[i] {
			t.Errorf("missing[%d] = %s, want %s (configured order)", i, m.Backend, wantOrder[i])
		}
		if m.Reason != wantReason[i] {
			t.Errorf("missing[%d] reason = %q, want %q", i, m.Reason, wantReason[i])
		}
	}
}

// Nothing asked, nothing missing: a fleet of one answers with the old shape.
func TestFleetStatsWithoutBackends(t *testing.T) {
	got, missing := FleetStats(context.Background(), nil, "", 0, time.Second)
	if got != nil || missing != nil {
		t.Errorf("got %v / missing %v, want nothing", got, missing)
	}
}

// Arrival order must not leak into the merged numbers: the merge pools averages
// pairwise, so a fan-out that merged as answers landed would give a different
// fleet average on two requests for identical data. Answers are collected into
// backend slots instead, which is what this pins — the backend that answers
// first is the slow-to-config one.
func TestFleetStatsMergeDoesNotDependOnArrivalOrder(t *testing.T) {
	backends := []string{
		answeringBackend(t, &api.JobStats{Total: 30, Succeeded: 30, AvgRuntimeSeconds: 100, MaxRuntimeSeconds: 400}, 120*time.Millisecond, 0).URL,
		answeringBackend(t, &api.JobStats{Total: 10, Succeeded: 10, AvgRuntimeSeconds: 20, MaxRuntimeSeconds: 60}, 0, 0).URL,
	}
	local := &api.JobStats{Total: 5, Succeeded: 5, AvgRuntimeSeconds: 10, MaxRuntimeSeconds: 12}

	var first *api.JobStats
	for round := 0; round < 3; round++ {
		got, missing := FleetStats(context.Background(), backends, "", 0, 2*time.Second)
		if len(missing) != 0 {
			t.Fatalf("round %d: %+v", round, missing)
		}
		merged := MergeStats(local, got...)
		if first == nil {
			first = merged
			continue
		}
		if merged.AvgRuntimeSeconds != first.AvgRuntimeSeconds || merged.Total != first.Total {
			t.Errorf("round %d merged differently: avg %v/%v total %d/%d",
				round, merged.AvgRuntimeSeconds, first.AvgRuntimeSeconds, merged.Total, first.Total)
		}
	}
	if first.Total != 45 {
		t.Errorf("merged total = %d, want 45 (5 local + 30 + 10)", first.Total)
	}
}

// A runner that lists itself in Backends must not have its own numbers counted
// twice: the caller already merges its local stats, so the self entry is
// skipped (with a trailing slash normalized away) and is not reported as
// missing — it answered, it is just this runner.
func TestFleetStatsSkipsTheCallingRunner(t *testing.T) {
	self := answeringBackend(t, &api.JobStats{Total: 99, Succeeded: 99}, 0, 0)
	peer := answeringBackend(t, &api.JobStats{Total: 10, Succeeded: 10}, 0, 0)

	got, missing := FleetStats(context.Background(),
		[]string{self.URL + "/", peer.URL}, self.URL, 0, time.Second)

	if len(missing) != 0 {
		t.Fatalf("self entry reported missing: %+v", missing)
	}
	if len(got) != 1 || got[0].Total != 10 {
		t.Fatalf("answers to merge = %+v, want only the peer's 10", got)
	}
}

// A cancelled request stops paying for the rest of the fleet: the fan-out's
// deadline must not outlive the caller that walked away.
func TestFleetStatsStopsWhenTheRequestGoesAway(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		<-r.Context().Done() // never answers on its own
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	got, missing := FleetStats(ctx, []string{srv.URL, srv.URL}, "", 0, 5*time.Second)
	cancel()

	if len(got) != 0 {
		t.Errorf("answers after a cancelled request: %+v", got)
	}
	if len(missing) != 2 {
		t.Errorf("missing = %+v, want both backends reported", missing)
	}
	for _, m := range missing {
		if m.Reason != "request abandoned" {
			t.Errorf("reason = %q, want the abandonment wording (the 5s deadline must not have been what ended this)", m.Reason)
		}
	}
	if asked.Load() == 0 {
		t.Error("the fan-out never asked the backend")
	}
}
