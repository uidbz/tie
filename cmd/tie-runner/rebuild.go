package main

// --rebuild-store is a maintenance mode rather than a daemon mode: it reads the
// records still wanted out of one store directory and writes them into a fresh
// one. A store cannot shrink in place — deleting history removes the pointers
// to a value, not the value, and the index keeps the shape the largest stored
// value gave it — so a runner that accumulated more than it should, or that
// still carries log records written before the log cap existed, gets its space
// back by being rebuilt and swapped.
//
// Stop the runner first: the store is a set of files the daemon holds open, and
// rebuilding a live one copies a moving target.

import (
	"flag"
	"fmt"
	"os"

	"github.com/uidbz/tie/runner/store"
)

const rebuildUsage = `usage: tie-runner --rebuild-store <from-dir> <to-dir> [-keep-days N] [-max-inline-log-kb N]

  -keep-days N           drop job and pipeline history older than N days (0 keeps everything)
  -max-inline-log-kb N   log bytes a new record keeps, in kilobytes (0 selects the engine default);
                         anything longer moves to <to-dir>/logs/<job id>.log

Then swap: stop the runner, point JobDBPath at <to-dir> (or move the directories),
and keep the old directory aside until the new one has proven itself. The old store
is loaded in full to be read, so this costs the memory that store already costs at
startup. Run the command as the user that owns the store directory: a rebuild that
runs as root leaves the new store and its log files owned by root, and the runner
cannot then write them.`

func rebuildStoreCommand(args []string) int {
	fs := flag.NewFlagSet("--rebuild-store", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, rebuildUsage) }
	keepDays := fs.Int("keep-days", 0, "drop history older than this many days")
	maxInlineKB := fs.Int("max-inline-log-kb", 0, "log bytes per new record, in kilobytes")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, rebuildUsage)
		return 2
	}
	from, to := fs.Arg(0), fs.Arg(1)

	rep, err := store.Rebuild(from, to, store.RebuildOptions{
		KeepDays:     *keepDays,
		MaxInlineLog: *maxInlineKB * 1024,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "rebuild failed: %v\n", err)
		return 1
	}
	fmt.Printf("rebuilt %s -> %s in %.1fs\n", from, to, rep.ElapsedSec)
	fmt.Printf("  jobs %d, pipelines %d (steps %d), skipped by age %d\n", rep.Jobs, rep.Pipelines, rep.Steps, rep.Skipped)
	fmt.Printf("  logs moved out of the records: %d (%s of log bytes became file bytes)\n",
		rep.LogsMoved, humanBytes(rep.LogBytes))
	if rep.SpillErrs > 0 {
		fmt.Printf("  WARNING: %d logs stayed in their record because their file could not be written\n", rep.SpillErrs)
	}
	fmt.Printf("  store bytes on disk: %s -> %s\n", humanBytes(rep.FromBytes), humanBytes(rep.ToBytes))
	return 0
}

// humanBytes is the CLI-side view of a byte count; the same rendering the job
// log notes use, so the numbers in a rebuild report and in a status line read
// the same way.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	size := float64(n)
	for _, u := range []string{"KiB", "MiB", "GiB", "TiB"} {
		size /= unit
		if size < unit {
			return fmt.Sprintf("%.1f %s", size, u)
		}
	}
	return fmt.Sprintf("%.1f PiB", size/unit)
}
