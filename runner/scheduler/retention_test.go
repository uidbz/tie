package scheduler

import (
	"sync"
	"testing"
	"time"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/store"
)

// Tests for durable-history retention: the sweep itself (ReapHistory), the
// window it reads from the config, and the daily cadence StartCleanUp drives
// it on. Wiring the sweep to the cleanup loop is what makes an operator's
// RetentionDays real; without a caller the store only ever grows.

// countingStore records every sweep the scheduler asks for, so a test can see
// the cadence and not only the outcome.
type countingStore struct {
	*store.Fake
	mu    sync.Mutex
	calls []int
}

func (c *countingStore) ReapRetention(days int) (int, int, error) {
	c.mu.Lock()
	c.calls = append(c.calls, days)
	c.mu.Unlock()
	return c.Fake.ReapRetention(days)
}

func (c *countingStore) sweeps() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.calls...)
}

func seedOldHistory(t *testing.T, s store.Store) {
	t.Helper()
	const day = 24 * 60 * 60
	now := time.Now().Unix()
	old := now - 40*day
	s.UpsertJob(&api.JobStatus{JobID: "ancient", Handler: "tool:v2", JobType: "CPUv1",
		Status: api.StatusDone, CreatedUnix: old, Log: "long ago"})
	live := sampleOldJob("still-running", old)
	live.Status = api.StatusRunning
	s.UpsertJob(live)
	if err := s.InsertPipeline(&api.Pipeline{PipelineID: "ancient-p", Name: "old",
		Status: api.StatusDone, CreatedUnix: old}); err != nil {
		t.Fatal(err)
	}
}

func sampleOldJob(id string, created int64) *api.JobStatus {
	return &api.JobStatus{JobID: id, Handler: "tool:v2", JobType: "CPUv1",
		Status: api.StatusDone, CreatedUnix: created}
}

func TestReapHistoryPrunesHistoryNotLiveWork(t *testing.T) {
	st := store.NewFake()
	seedOldHistory(t, st)
	env := newTestEnv(t, nil, func(c *Config) {
		c.Store = st
		c.RetentionDays = func() int { return 30 }
	})

	jobs, pipes, err := env.m.ReapHistory()
	if err != nil {
		t.Fatal(err)
	}
	if jobs != 1 || pipes != 1 {
		t.Errorf("reaped jobs=%d pipelines=%d, want 1/1", jobs, pipes)
	}
	if _, ok := st.GetJob("ancient"); ok {
		t.Error("the old terminal job survived the sweep")
	}
	if _, ok := st.GetJob("still-running"); !ok {
		t.Error("a running job is not history; the sweep must leave it alone")
	}
	if _, ok := st.GetPipeline("ancient-p"); ok {
		t.Error("the old terminal pipeline survived the sweep")
	}
}

// No window configured is the default, and it means keep everything: pruning an
// operator's history is their decision, never the scheduler's.
func TestReapHistoryDisabledWithoutWindow(t *testing.T) {
	for name, days := range map[string]func() int{
		"unset accessor": nil,
		"window of 0":    func() int { return 0 },
	} {
		t.Run(name, func(t *testing.T) {
			st := store.NewFake()
			seedOldHistory(t, st)
			env := newTestEnv(t, nil, func(c *Config) {
				c.Store = st
				c.RetentionDays = days
			})

			jobs, pipes, err := env.m.ReapHistory()
			if err != nil {
				t.Fatal(err)
			}
			if jobs != 0 || pipes != 0 {
				t.Errorf("disabled retention reaped %d/%d records", jobs, pipes)
			}
			if _, ok := st.GetJob("ancient"); !ok {
				t.Error("retention pruned history it was never asked to prune")
			}
		})
	}
}

// The window is read per sweep, through the config accessor, so a reload
// applies to the next sweep rather than needing a restart.
func TestReapHistoryReadsTheWindowEachSweep(t *testing.T) {
	st := store.NewFake()
	seedOldHistory(t, st)
	window := 0
	env := newTestEnv(t, nil, func(c *Config) {
		c.Store = st
		c.RetentionDays = func() int { return window }
	})

	if jobs, _, _ := env.m.ReapHistory(); jobs != 0 {
		t.Errorf("reaped %d jobs with the window closed", jobs)
	}
	window = 30
	jobs, pipes, err := env.m.ReapHistory()
	if err != nil {
		t.Fatal(err)
	}
	if jobs != 1 || pipes != 1 {
		t.Errorf("after the window opened: jobs=%d pipelines=%d, want 1/1", jobs, pipes)
	}
}

// StartCleanUp is what makes the sweep happen in a running runner. A fresh
// manager is due at once, so the first pass lands on the first cleanup tick —
// a runner that restarts more often than a day still enforces its policy — and
// then the daily gate holds.
func TestStartCleanUpDrivesTheSweep(t *testing.T) {
	st := &countingStore{Fake: store.NewFake()}
	seedOldHistory(t, st.Fake)
	m := New(Config{
		Local:         newFakeLocal(),
		Store:         st,
		TotalCPU:      8,
		TotalRAMMB:    32768,
		PollInterval:  time.Hour,
		RetentionDays: func() int { return 30 },
	})
	t.Cleanup(m.Stop)
	m.StartCleanUp(2 * time.Millisecond)

	waitUntil(t, "the first retention sweep", func() bool { return len(st.sweeps()) >= 1 })
	if _, ok := st.GetJob("ancient"); ok {
		t.Error("the cleanup loop did not actually prune the old record")
	}
	time.Sleep(40 * time.Millisecond) // ~20 more cleanup ticks
	if n := len(st.sweeps()); n != 1 {
		t.Errorf("swept %d times inside the reap interval; the daily gate is not holding", n)
	}
	if got := st.sweeps()[0]; got != 30 {
		t.Errorf("sweep asked the store for %d days, want the configured 30", got)
	}
}

// And the gate does reopen: the same store gets swept again once the interval
// has passed.
func TestStartCleanUpSweepsAgainAfterTheInterval(t *testing.T) {
	defer func(old time.Duration) { reapInterval = old }(reapInterval)
	reapInterval = 3 * time.Millisecond

	st := &countingStore{Fake: store.NewFake()}
	m := New(Config{
		Local:         newFakeLocal(),
		Store:         st,
		TotalCPU:      8,
		TotalRAMMB:    32768,
		PollInterval:  time.Hour,
		RetentionDays: func() int { return 7 },
	})
	t.Cleanup(m.Stop)
	m.StartCleanUp(time.Millisecond)

	waitUntil(t, "a second retention sweep", func() bool { return len(st.sweeps()) >= 2 })
}

// A runner with no window must not sweep at all, however many ticks pass.
func TestStartCleanUpNeverSweepsWithoutWindow(t *testing.T) {
	st := &countingStore{Fake: store.NewFake()}
	seedOldHistory(t, st.Fake)
	m := New(Config{
		Local:        newFakeLocal(),
		Store:        st,
		TotalCPU:     8,
		TotalRAMMB:   32768,
		PollInterval: time.Hour,
	})
	t.Cleanup(m.Stop)
	m.StartCleanUp(time.Millisecond)
	time.Sleep(30 * time.Millisecond)

	if n := len(st.sweeps()); n != 0 {
		t.Errorf("swept %d times with no retention configured", n)
	}
	if _, ok := st.GetJob("ancient"); !ok {
		t.Error("history went away without a retention window")
	}
}
