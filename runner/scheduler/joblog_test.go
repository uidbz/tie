package scheduler

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/executor"
	"github.com/uidbz/tie/runner/joblog"
)

// A container that prints a great deal must not be able to put a great deal
// into the job record. The record is read on every status poll and stored in an
// engine that indexes every byte of every value, so an unbounded log is a cost
// charged to every request that touches the job (this is the cost that made one
// 230 MB log cost 30 GB to load). The scheduler therefore keeps a bounded view
// in the record and the complete log in a file beside the store. See
// runner/joblog.

// chattyLocal stands in for a container that produces a lot of output. It
// pushes lines through the run's log hooks exactly as the container runtime
// does, and pauses between two batches so the test can look at the job while it
// is still running.
type chattyLocal struct {
	batches  int
	batch    int
	lineSize int
	errLines int

	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *chattyLocal) Run(ctx context.Context, _ *api.JobStatus, opts executor.RunOptions) executor.ExitInfo {
	for b := 0; b < l.batches; b++ {
		for i := 0; i < l.batch; i++ {
			n := b*l.batch + i
			opts.Hooks.Log(fmt.Sprintf("line %06d %s", n, strings.Repeat("x", l.lineSize)))
		}
		for i := 0; i < l.errLines; i++ {
			opts.Hooks.Err(fmt.Sprintf("error %06d %s", b*l.errLines+i, strings.Repeat("e", l.lineSize)))
		}
		if b == 0 {
			close(l.entered)
			select {
			case <-l.release:
			case <-ctx.Done():
			}
		}
	}
	return executor.ExitInfo{ExitCode: 0}
}

func (l *chattyLocal) Stop(string) error {
	l.resume()
	return nil
}

// resume lets the run reach its second batch. Safe to call from Stop and from
// the test.
func (l *chattyLocal) resume() {
	l.once.Do(func() { close(l.release) })
}

func (l *chattyLocal) lineBytes() int64 {
	return int64(l.batches) * int64(l.batch) * int64(len(fmt.Sprintf("line %06d %s", 0, strings.Repeat("x", l.lineSize)))+1)
}

func TestRunningJobKeepsTheRecordBoundedAndTheFileComplete(t *testing.T) {
	const inlineCap = 4096
	local := &chattyLocal{
		batches:  2,
		batch:    500,
		lineSize: 60,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	env := newTestEnv(t, map[string]executor.Spec{"CPUv1": {CPU: 1, RAMMB: 64}}, func(c *Config) {
		c.Local = local
		c.MaxInlineLog = func() int { return inlineCap }
	})
	job := env.submit("CPUv1", "chatty:v1")

	<-local.entered
	firstBatchBytes := int64(local.batch) * (int64(len(fmt.Sprintf("line %06d %s", 0, strings.Repeat("x", local.lineSize)))) + 1)

	live, ok := env.m.LiveCopy(job.JobID)
	if !ok {
		t.Fatal("no live record while the job runs")
	}
	// The record a status poll returns is what a client pays for; it is what
	// has to stay small.
	if len(live.Log) > inlineCap+512 {
		t.Errorf("live record carried %d bytes of log with a %d byte budget", len(live.Log), inlineCap)
	}
	if live.LogBytes != firstBatchBytes {
		t.Errorf("live log_bytes = %d, want %d: the record has to say how big the log really is", live.LogBytes, firstBatchBytes)
	}
	if !strings.HasPrefix(live.Log, "line 000000 ") {
		t.Error("the bounded view dropped how the job started")
	}
	if !strings.Contains(live.Log, fmt.Sprintf("line %06d", local.batch-1)) {
		t.Error("the bounded view dropped the newest output")
	}
	if !strings.Contains(live.Log, "middle elided") {
		t.Error("the bounded view does not say it is a window")
	}

	env.m.FlushLog(job.JobID) // the log endpoint does this: buffered bytes become readable
	path, ok := env.st.JobLogFile(job.JobID)
	if !ok {
		t.Fatal("no spilled log file while the job runs")
	}
	if p := env.st.JobLogPath(job.JobID); p != path {
		t.Errorf("JobLogFile = %q, JobLogPath = %q", path, p)
	}
	spilled, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(spilled)) != firstBatchBytes {
		t.Errorf("spilled file holds %d bytes, want the whole first batch (%d)", len(spilled), firstBatchBytes)
	}
	if !strings.HasPrefix(string(spilled), "line 000000 ") ||
		!strings.HasSuffix(string(spilled), fmt.Sprintf("line %06d %s\n", local.batch-1, strings.Repeat("x", local.lineSize))) {
		t.Error("the spilled file is not the log in order, from first line to last")
	}

	local.resume()
	env.waitFinished(t)

	rec, ok := env.st.GetJob(job.JobID)
	if !ok {
		t.Fatal("job not stored")
	}
	if len(rec.Log) > inlineCap+512 {
		t.Errorf("stored record carries %d bytes of log with a %d byte budget", len(rec.Log), inlineCap)
	}
	if want := local.lineBytes(); rec.LogBytes != want {
		t.Errorf("stored log_bytes = %d, want %d", rec.LogBytes, want)
	}
	spilled, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(spilled)) != local.lineBytes() {
		t.Errorf("spilled file holds %d bytes, want the whole %d-byte log", len(spilled), local.lineBytes())
	}
	if !strings.HasSuffix(string(spilled), fmt.Sprintf("line %06d %s\n", local.batches*local.batch-1, strings.Repeat("x", local.lineSize))) {
		t.Error("the spilled file is missing the job's last lines")
	}
}

// The engine's default is what the store can afford; a scheduler that is not
// told otherwise still has to apply it.
func TestDefaultCapAppliesWhenConfiguredToNothing(t *testing.T) {
	local := &chattyLocal{
		batches:  1,
		batch:    4000,
		lineSize: 60,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	env := newTestEnv(t, map[string]executor.Spec{"CPUv1": {CPU: 1, RAMMB: 64}}, func(c *Config) {
		c.Local = local
		// MaxInlineLog deliberately unset.
	})
	job := env.submit("CPUv1", "chatty:v1")
	local.resume()
	env.waitFinished(t)

	rec, ok := env.st.GetJob(job.JobID)
	if !ok {
		t.Fatal("job not stored")
	}
	if len(rec.Log) > joblog.DefaultMaxInline+512 {
		t.Errorf("stored record carries %d bytes of log, want the default %d budget", len(rec.Log), joblog.DefaultMaxInline)
	}
	if rec.LogBytes != local.lineBytes() {
		t.Errorf("stored log_bytes = %d, want %d", rec.LogBytes, local.lineBytes())
	}
	if _, ok := env.st.JobLogFile(job.JobID); !ok {
		t.Error("a log bigger than the record has to be on disk")
	}
}

// The error field grows the same way the log does — one appended line per
// marker the job prints — and has the same cost, so it is bounded too. It has
// no spill file: a job's error output has no reason to reach megabytes, and the
// marker makes it obvious when even that bound was hit.
func TestErrorFieldStaysBounded(t *testing.T) {
	const lineSize = 60
	local := &chattyLocal{
		batches:  2,
		batch:    2,
		errLines: 3000,
		lineSize: lineSize,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	env := newTestEnv(t, map[string]executor.Spec{"CPUv1": {CPU: 1, RAMMB: 64}}, func(c *Config) {
		c.Local = local
	})
	job := env.submit("CPUv1", "noisy:v1")
	local.resume()
	env.waitFinished(t)

	rec, ok := env.st.GetJob(job.JobID)
	if !ok {
		t.Fatal("job not stored")
	}
	// 3000 error lines of ~73 bytes each would be a 219 KB field.
	if want := 32 * 1024; len(rec.ErrorMsg) > want+512 {
		t.Errorf("stored error field carries %d bytes, want it inside %d", len(rec.ErrorMsg), want)
	}
	if !strings.HasPrefix(rec.ErrorMsg, "error 000000 ") {
		t.Error("the first error was dropped: the cause of a failure is the part to keep")
	}
	if !strings.Contains(rec.ErrorMsg, "middle elided") {
		t.Error("a truncated error field does not say it was truncated")
	}
	if !strings.Contains(rec.ErrorMsg, fmt.Sprintf("error %06d", local.batches*local.errLines-1)) {
		t.Error("the last error was dropped")
	}
}
