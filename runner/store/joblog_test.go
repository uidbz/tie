package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uidbz/tie/runner/api"
)

// A container log is two things: a bounded view in the job record, and the
// complete bytes in a file beside the store (see runner/joblog). These tests
// pin the parts the store owns — the field that says how big the whole log
// was, where the file lives, that a job id cannot name a path, and that the
// retention sweep takes the file with the record.

func TestLogBytesRoundTrip(t *testing.T) {
	eachStore(t, func(t *testing.T, s Store) {
		j := sampleJob("logsize", time.Now().Unix())
		j.Log = "head line\n[... middle elided ...]\ntail line"
		j.LogBytes = 230_676_408
		s.UpsertJob(j)

		got, ok := s.GetJob("logsize")
		if !ok {
			t.Fatal("job not found")
		}
		if got.LogBytes != j.LogBytes {
			t.Errorf("log_bytes = %d, want %d: a truncated log has to say how big it was", got.LogBytes, j.LogBytes)
		}
		if got.Log != j.Log {
			t.Errorf("inline log changed: %q", got.Log)
		}

		// List paths deliberately skip the log body but keep its size, so a
		// listing can say how much it is not showing without reading megabytes.
		list, err := s.ListJobs(0, "", "")
		if err != nil {
			t.Fatal(err)
		}
		var found *api.JobStatus
		for _, rec := range list {
			if rec.JobID == "logsize" {
				found = rec
			}
		}
		if found == nil {
			t.Fatal("job missing from the list")
		}
		if found.Log != "" {
			t.Errorf("list carried a log body (%d bytes)", len(found.Log))
		}
		if found.LogBytes != j.LogBytes {
			t.Errorf("list log_bytes = %d, want %d", found.LogBytes, j.LogBytes)
		}

		// Absent means zero: a job written by an older runner has no such
		// field and must not read back as a truncated log.
		old := sampleJob("older", time.Now().Unix())
		old.LogBytes = 0
		s.UpsertJob(old)
		rec, ok := s.GetJob("older")
		if !ok {
			t.Fatal("older job not found")
		}
		if rec.LogBytes != 0 {
			t.Errorf("job without log_bytes reads %d, want 0", rec.LogBytes)
		}
	})
}

// Upsert is a replace: rewriting a job without the field has to clear it, or a
// reaped-and-resubmitted id would keep an old log's size.
func TestLogBytesIsReplacedNotMerged(t *testing.T) {
	eachStore(t, func(t *testing.T, s Store) {
		j := sampleJob("replace-me", time.Now().Unix())
		j.LogBytes = 999_999
		s.UpsertJob(j)

		j2 := sampleJob("replace-me", time.Now().Unix())
		j2.LogBytes = 0
		s.UpsertJob(j2)

		got, ok := s.GetJob("replace-me")
		if !ok {
			t.Fatal("job not found")
		}
		if got.LogBytes != 0 {
			t.Errorf("log_bytes survived a replace: %d", got.LogBytes)
		}
	})
}

// A job id is usually a UUID, but a record can be written from outside with
// any id in it. The log file name must not be able to name a path.
func TestLogFileNameCannotNameAPath(t *testing.T) {
	cases := []string{
		"../../etc/passwd",
		"..",
		".",
		"a/b/c",
		`a\b`,
		"job 1\nname",
		strings.Repeat("j", 400),
		"",
	}
	for _, in := range cases {
		name := logFileName(in)
		if strings.ContainsAny(name, `/\`) {
			t.Errorf("logFileName(%q) = %q: contains a path separator", in, name)
		}
		if strings.HasPrefix(name, "..") {
			t.Errorf("logFileName(%q) = %q: escapes the log directory", in, name)
		}
		if len(name) > 160 {
			t.Errorf("logFileName(%q) produced a %d byte name", in, len(name))
		}
	}
	// Two ids that differ only in characters the filter replaces must not end
	// up sharing one file.
	if logFileName("a/b") == logFileName(`a\b`) {
		t.Error("distinct ids with different separators collide")
	}
	if logFileName("..") == logFileName("") {
		t.Error("degenerate ids collide")
	}
	// The ordinary case stays readable: an operator matching a log file to a
	// job should see the job id in the name.
	if got := logFileName("98d14dcd-744f-4ecb-9f15-434abb963c26"); got != "98d14dcd-744f-4ecb-9f15-434abb963c26.log" {
		t.Errorf("logFileName of a UUID = %q, want the id with .log on it", got)
	}
}

func TestJobLogFileLayout(t *testing.T) {
	eachStore(t, func(t *testing.T, s Store) {
		if got := s.JobLogPath(""); got != "" {
			t.Errorf("JobLogPath(\"\") = %q, want no path for an id-less job", got)
		}
		p := s.JobLogPath("job-with-no-log")
		if p == "" {
			t.Fatal("store offers no log path")
		}
		if filepath.Base(filepath.Dir(p)) != logDirName {
			t.Errorf("log path %q is not in the %s directory", p, logDirName)
		}
		if _, ok := s.JobLogFile("job-with-no-log"); ok {
			t.Error("JobLogFile reported a file that was never written")
		}

		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("the whole log\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, ok := s.JobLogFile("job-with-no-log")
		if !ok {
			t.Fatal("JobLogFile does not find the file that was written")
		}
		if got != p {
			t.Errorf("JobLogFile = %q, want %q", got, p)
		}
	})
}

// Retention that drops the record but keeps a multi-megabyte file is retention
// that still pays for what it removed.
func TestReapRemovesTheSpilledLog(t *testing.T) {
	eachStore(t, func(t *testing.T, s Store) {
		j := sampleJob("old-job", time.Now().Unix()-40*day)
		s.UpsertJob(j)
		p := s.JobLogPath("old-job")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("everything this job printed\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		jobs, _, err := s.ReapRetention(30)
		if err != nil {
			t.Fatal(err)
		}
		if jobs != 1 {
			t.Fatalf("reaped %d jobs, want 1", jobs)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("log file %s survived the sweep: %v", p, err)
		}
		if _, ok := s.JobLogFile("old-job"); ok {
			t.Error("JobLogFile still reports the reaped job's file")
		}
	})
}

// The log file lives beside the record files, not inside them: that is the
// whole point of the split, and a test that reads the directory is the cheapest
// way to keep it that way.
func TestLogFilesDoNotEnterTheRecordFiles(t *testing.T) {
	dir := t.TempDir() + "/runner-store"
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	j := sampleJob("spill-check", time.Now().Unix())
	s.UpsertJob(j)
	p := s.JobLogPath("spill-check")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(fmt.Sprintf("log for %s\n", j.JobID)), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(p) {
		t.Errorf("log directory holds %v, want only the job's log file", entries)
	}
	rec, ok := s.GetJob("spill-check")
	if !ok {
		t.Fatal("job not found")
	}
	if rec.Log != j.Log {
		t.Errorf("record log = %q, want the inline view %q", rec.Log, j.Log)
	}
}
