package store

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/joblog"
)

// A store can only grow. Deleting a job removes the records that point at a
// value, not the value's chunks, and the engine's per-level index never gets
// shorter, so a collection that once held something oversized pays for it on
// every start until the process is restarted with different data. Retention
// inside a store bounds what can be queried; it does not release what was
// stored (see the open issue on reference counting values).
//
// Rebuild is the supported way back: read the records that are still wanted
// out of one directory and write them into a fresh one, then swap. It is also
// where a job log that predates the log cap gets retired — the bytes above the
// cap leave the record and become an ordinary file beside the new store, so the
// new index never holds them.
//
// Reading the old store costs what loading it always costs, which for a store
// carrying an oversized value is large. Run it where the memory is, and expect
// it to be the most expensive thing that store ever does.

// RebuildOptions is what a rebuild may leave behind.
type RebuildOptions struct {
	// KeepDays drops job and pipeline history older than this; 0 keeps
	// everything. This is the point where dropping old history actually frees
	// space, which a delete inside a store cannot.
	KeepDays int
	// MaxInlineLog bounds the log a new record keeps, in bytes; 0 selects the
	// engine default. Anything longer moves to the new store's log file.
	MaxInlineLog int
}

// RebuildReport says what came across and what changed shape.
type RebuildReport struct {
	Jobs       int
	Pipelines  int
	Steps      int
	Skipped    int   // records older than KeepDays
	LogsMoved  int   // logs that left the record for a file
	LogBytes   int64 // log bytes that became file bytes rather than index bytes
	SpillErrs  int   // logs kept in the record because their file could not be written
	FromBytes  int64 // size of the old store's files
	ToBytes    int64 // size of the new store's files, log files included
	ElapsedSec float64
}

// Rebuild writes the wanted records from fromDir into toDir and reports the
// result. toDir must not already hold a store: a rebuild that silently merges
// into an existing directory is how a half-migrated history gets mistaken for a
// clean one.
func Rebuild(fromDir, toDir string, opts RebuildOptions) (RebuildReport, error) {
	var rep RebuildReport
	if fromDir == "" || toDir == "" {
		return rep, fmt.Errorf("rebuild needs a source and a destination directory")
	}
	if filepath.Clean(fromDir) == filepath.Clean(toDir) {
		return rep, fmt.Errorf("rebuild source and destination are the same directory (%s)", fromDir)
	}
	if entries, err := os.ReadDir(toDir); err == nil && len(entries) > 0 {
		return rep, fmt.Errorf("rebuild destination %s is not empty", toDir)
	}

	start := time.Now()
	src, err := NewStore(fromDir)
	if err != nil {
		return rep, fmt.Errorf("opening source store: %w", err)
	}
	defer src.Close()
	dst, err := NewStore(toDir)
	if err != nil {
		return rep, fmt.Errorf("opening destination store: %w", err)
	}
	defer dst.Close()

	maxInline := opts.MaxInlineLog
	if maxInline <= 0 {
		maxInline = joblog.DefaultMaxInline
	}
	var cutoff int64
	if opts.KeepDays > 0 {
		cutoff = time.Now().Unix() - int64(opts.KeepDays)*86400
	}

	rep.FromBytes = dirSize(fromDir)

	// Jobs. ListJobs deliberately omits the log body, so each record is read
	// in full once its id is known — the log is exactly what has to move.
	jobs, err := src.ListJobs(0, "", "")
	if err != nil {
		return rep, fmt.Errorf("listing jobs: %w", err)
	}
	for _, brief := range jobs {
		if cutoff != 0 && brief.CreatedUnix < cutoff {
			rep.Skipped++
			continue
		}
		full, ok := src.GetJob(brief.JobID)
		if !ok {
			continue // aged out between the list and the read
		}
		moveOversizedLog(dst, full, maxInline, &rep)
		dst.UpsertJob(full)
		rep.Jobs++
	}

	// Pipelines carry their steps, so one InsertPipeline moves both.
	pipes, err := src.ListPipelines(0, "", "")
	if err != nil {
		return rep, fmt.Errorf("listing pipelines: %w", err)
	}
	for _, brief := range pipes {
		if cutoff != 0 && brief.CreatedUnix < cutoff {
			rep.Skipped++
			continue
		}
		p, ok := src.GetPipeline(brief.PipelineID)
		if !ok {
			continue
		}
		if err := dst.InsertPipeline(p); err != nil {
			return rep, fmt.Errorf("writing pipeline %s: %w", p.PipelineID, err)
		}
		rep.Pipelines++
		rep.Steps += len(p.Steps)
	}

	rep.ToBytes = dirSize(toDir)
	rep.ElapsedSec = time.Since(start).Seconds()
	return rep, nil
}

// moveOversizedLog puts one job record's log into the shape the cap defines: the
// record keeps a bounded view, the complete bytes become a file beside the new
// store. A record whose log already fits is left exactly as it was.
//
// A file that cannot be written is a warning, not a failure: the record keeps its
// whole log instead, because losing output is worse than carrying a big record.
func moveOversizedLog(dst Store, job *api.JobStatus, maxInline int, rep *RebuildReport) {
	// The record's own size claim comes first, and only ever goes up: a job
	// written before the cap has no such field, and its log *was* the whole
	// log.
	if job.LogBytes < int64(len(job.Log)) {
		job.LogBytes = int64(len(job.Log))
	}
	if len(job.Log) <= maxInline {
		return
	}
	whole := job.Log
	path := dst.JobLogPath(job.JobID)
	if path == "" {
		return // this store keeps no files; leave the record alone
	}
	// Same owner-only layout as the sink writes: these files hold raw
	// container output.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		rep.SpillErrs++
		slog.Warn("rebuild: cannot create the log directory; keeping the whole log in the record",
			"job_id", job.JobID, "path", filepath.Dir(path), "error", err)
		return
	}
	if err := os.WriteFile(path, []byte(whole), 0o600); err != nil {
		rep.SpillErrs++
		slog.Warn("rebuild: cannot write the job's log file; keeping the whole log in the record",
			"job_id", job.JobID, "path", path, "error", err)
		return
	}
	job.Log = joblog.View(maxInline, whole)
	rep.LogsMoved++
	rep.LogBytes += int64(len(whole)) - int64(len(job.Log))
}

// dirSize totals a directory's files, missing directory included: the number a
// rebuild is judged by is bytes on disk before and after.
func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}
