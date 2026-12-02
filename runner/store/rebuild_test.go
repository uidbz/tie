package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A rebuild is how a store gets its space back, and how a record written before
// the log cap is retyped into the shape the cap defines: bounded view in the
// record, complete bytes in a file. Both have to be true at once, and nothing
// may be lost on the way.

func writeBigLogJob(t *testing.T, s Store, id string, created int64, size int) string {
	t.Helper()
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "line %06d %s\n", i, strings.Repeat("q", 40))
	}
	whole := b.String()
	j := sampleJob(id, created)
	j.Log = whole
	j.LogBytes = 0 // as written before the cap existed: the record is the log
	s.UpsertJob(j)
	return whole
}

func TestRebuildCapsLogsAndKeepsHistory(t *testing.T) {
	base := t.TempDir()
	from, to := filepath.Join(base, "old"), filepath.Join(base, "new")

	src, err := NewStore(from)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	const logSize = 50 * 1024
	whole := writeBigLogJob(t, src, "big-log", now, logSize)
	src.UpsertJob(sampleJob("fresh", now))
	src.UpsertJob(sampleJob("ancient", now-400*day))
	if err := src.InsertPipeline(samplePipeline("keep-me", now)); err != nil {
		t.Fatal(err)
	}
	if err := src.InsertPipeline(samplePipeline("ancient-p", now-400*day)); err != nil {
		t.Fatal(err)
	}
	src.Close()

	rep, err := Rebuild(from, to, RebuildOptions{KeepDays: 30, MaxInlineLog: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Jobs != 2 || rep.Skipped != 2 {
		t.Errorf("rebuild moved %d jobs and skipped %d, want 2 and 2 (jobs + pipelines by age)", rep.Jobs, rep.Skipped)
	}
	if rep.Pipelines != 1 {
		t.Errorf("rebuild moved %d pipelines, want 1", rep.Pipelines)
	}
	if rep.Steps == 0 {
		t.Error("rebuild moved no steps")
	}
	if rep.LogsMoved != 1 {
		t.Errorf("rebuild moved %d logs out of their records, want 1", rep.LogsMoved)
	}
	if rep.LogBytes < int64(len(whole))-4096 {
		t.Errorf("rebuild reports %d log bytes moved, want at least %d", rep.LogBytes, len(whole)-4096)
	}
	if rep.SpillErrs != 0 {
		t.Errorf("rebuild hit %d spill failures", rep.SpillErrs)
	}

	dst, err := NewStore(to)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	rec, ok := dst.GetJob("big-log")
	if !ok {
		t.Fatal("the big-log job did not come across")
	}
	if len(rec.Log) > 4096 {
		t.Errorf("rebuilt record still carries %d bytes of log with a 4096 byte cap", len(rec.Log))
	}
	if !strings.Contains(rec.Log, "middle elided") {
		t.Error("the rebuilt record does not say its log is a window")
	}
	if rec.LogBytes != int64(len(whole)) {
		t.Errorf("rebuilt log_bytes = %d, want the whole log's %d", rec.LogBytes, len(whole))
	}
	path, ok := dst.JobLogFile("big-log")
	if !ok {
		t.Fatal("the rebuilt store has no log file for the job it capped")
	}
	spilled, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(spilled) != whole {
		t.Errorf("the log file holds %d of the %d bytes it was given", len(spilled), len(whole))
	}
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("rebuilt log file mode %v: a container log readable beyond the owner", fi.Mode().Perm())
	}

	// A log that already fit is copied exactly, and keeps its recorded size.
	fresh, ok := dst.GetJob("fresh")
	if !ok {
		t.Fatal("the fresh job did not come across")
	}
	want := sampleJob("fresh", now)
	if fresh.Log != want.Log || fresh.LogBytes != want.LogBytes || fresh.Status != want.Status {
		t.Errorf("a small log was altered by the rebuild: log=%q bytes=%d status=%q", fresh.Log, fresh.LogBytes, fresh.Status)
	}

	// Age is the part that is deliberately dropped.
	if _, ok := dst.GetJob("ancient"); ok {
		t.Error("KeepDays did not drop an old job")
	}
	if _, ok := dst.GetPipeline("ancient-p"); ok {
		t.Error("KeepDays did not drop an old pipeline")
	}

	// Pipelines keep their steps.
	p, ok := dst.GetPipeline("keep-me")
	if !ok {
		t.Fatal("the pipeline did not come across")
	}
	if err := pipelineEqual(p, samplePipeline("keep-me", now)); err != nil {
		t.Error(err)
	}

	// The point of the exercise.
	if rep.ToBytes >= rep.FromBytes {
		t.Errorf("rebuilt store is %d bytes, the old one %d: no space was reclaimed", rep.ToBytes, rep.FromBytes)
	}
}

// A rebuild that cannot write the log file must keep the whole log in the
// record rather than trade it for a window: losing output is worse than a big
// record. Tested through the step that does the swap, with the log file's name
// occupied by a directory so the write cannot succeed.
func TestRetifyLogKeepsWholeLogOnSpillFailure(t *testing.T) {
	dst := NewFake()
	defer dst.Close()
	path := dst.JobLogPath("j")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}

	whole := strings.Repeat("z", 5000) + "\n"
	j := sampleJob("j", time.Now().Unix())
	j.Log = whole
	j.LogBytes = 0

	rep := &RebuildReport{}
	moveOversizedLog(dst, j, 1024, rep)
	if rep.SpillErrs != 1 {
		t.Errorf("reported %d spill failures, want 1", rep.SpillErrs)
	}
	if rep.LogsMoved != 0 {
		t.Error("a failed spill was counted as a moved log")
	}
	if j.Log != whole {
		t.Errorf("the log was replaced by a %d byte window it could not spill", len(j.Log))
	}
	if j.LogBytes != int64(len(whole)) {
		t.Errorf("log_bytes = %d, want the whole log's %d", j.LogBytes, len(whole))
	}
}

func TestRebuildRefusesBadArguments(t *testing.T) {
	base := t.TempDir()
	same := filepath.Join(base, "same")
	if _, err := NewStore(same); err != nil {
		t.Fatal(err)
	}
	occupied := filepath.Join(base, "occupied")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(occupied, "something.tie"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, from, to string
	}{
		{"no source", "", same},
		{"no destination", same, ""},
		{"same directory", same, same},
		{"destination in use", filepath.Join(base, "nothing"), occupied},
	}
	for _, c := range cases {
		if _, err := Rebuild(c.from, c.to, RebuildOptions{}); err == nil {
			t.Errorf("%s: rebuild accepted it", c.name)
		}
	}
}
