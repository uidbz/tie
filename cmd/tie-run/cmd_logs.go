package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/uidbz/tie/runclient"
	"github.com/uidbz/tie/runner/api"

	"github.com/urfave/cli/v3"
)

func cmdLogs() *cli.Command {
	return &cli.Command{
		Name:        "logs",
		Aliases:     []string{"l"},
		Usage:       "tie-run logs <jobID> [--runner URL] — without --runner the job is looked up across the fleet",
		Description: "Fetch and display logs from a job. The job record keeps a bounded window of a container's output; the complete log is read from the runner, which needs the job image's DeployKey (from tie-project.toml or tie-run-config.toml). Without it, the window is printed with a note naming the size that is missing.",
		Flags: []cli.Flag{
			runnerFlag(),
			serversFlag(),
			&cli.BoolFlag{Name: "follow", Aliases: []string{"f"}, Usage: "Follow log output (poll for updates)"},
			&cli.BoolFlag{Name: "header", Usage: "Show job metadata header", Value: true},
		},

		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 1 {
				return errors.New("tie-run logs needs exactly 1 argument: jobID")
			}
			// --runner is normalised (bare hosts get https://); without it
			// the job is located across the fleet instead of only on the
			// seed runner.
			runner, err := resolveRunner(cmd, cmd.Args().First())
			if err != nil {
				return err
			}

			jobID := cmd.Args().First()
			showHeader := cmd.Bool("header")

			if cmd.Bool("follow") {
				// Follow mode - keep polling for updates. ctx is the app
				// context, cancelled on Ctrl-C/SIGTERM by main.
				return followLogs(ctx, runner, jobID, showHeader)
			}

			// Single fetch mode
			status, err := runclient.GetStatus(runner, jobID)
			if err != nil {
				return err
			}

			// Show header with job metadata
			if showHeader {
				fmt.Printf("JobID: %s\n", status.JobID)
				fmt.Printf("Handler: %s\n", status.Handler)
				fmt.Printf("JobType: %s\n", status.JobType)
				fmt.Printf("Status: ")
				if status.Done {
					fmt.Println("Done")
				} else if status.IsRunning {
					fmt.Println("Running")
				} else {
					fmt.Println("Waiting")
				}
				fmt.Printf("Progress: %.1f%%\n", status.Percent)
				if status.RunningTime != "" {
					fmt.Printf("RunningTime: %s\n", status.RunningTime)
				}
				fmt.Println("---")
			}

			if err := showLog(ctx, runner, &status, os.Stdout); err != nil {
				return err
			}

			// Show error message if present. The job's own error text is
			// data about the job, but the "Error:" block is an error
			// report: it goes to stderr so `tie-run logs` output stays
			// pipeable.
			if status.ErrorMsg != "" {
				fmt.Fprintln(os.Stderr, "\nError:")
				fmt.Fprintln(os.Stderr, status.ErrorMsg)
			}

			return nil
		},
	}
}

// logDeployKey resolves the DeployKey a runner accepts for reading one job's
// complete log, from tie-project.toml or tie-run-config.toml. It never
// prompts: reading a log should not stop to ask for a key it can do without,
// because the job record already carries a bounded copy — showLog says what it
// could not fetch instead.
func logDeployKey(handler string) (string, error) {
	if handler == "" {
		return "", errors.New("job has no handler image to authorize against")
	}
	t, err := lookupTarget(handler, false)
	if err != nil {
		return "", err
	}
	return t.DeployKey, nil
}

// showLog prints a job's log.
//
// The runner keeps only a bounded view of a container's log in the job record
// and the complete log in a file beside its store, so a job that logged more
// than the record holds is fetched from there — which needs the job image's
// DeployKey, as cancel does. Without the key, or against a runner with no log
// file, the bounded view is printed with a note naming what is missing: the
// window must never look like the whole log.
func showLog(ctx context.Context, runner string, status *api.JobStatus, w io.Writer) error {
	if status.LogBytes > int64(len(status.Log)) {
		if key, err := logDeployKey(status.Handler); err == nil {
			n, err := runclient.GetLog(ctx, runner, status.JobID, key, 0, w)
			if err == nil && n > 0 {
				fmt.Fprintln(w)
				return nil
			}
			if err != nil && !errors.Is(err, runclient.ErrNotFound) {
				fmt.Fprintf(os.Stderr, "could not fetch the complete log: %v\n", err)
			}
		}
		fmt.Fprintf(os.Stderr, "job record keeps %s of this job's %s of log; the complete log is on the runner (tie-run cancel authorizes the same way)\n",
			humanBytes(int64(len(status.Log))), humanBytes(status.LogBytes))
	}
	if status.Log != "" {
		fmt.Fprintln(w, status.Log)
		return nil
	}
	fmt.Fprintln(w, "No logs available for job:", status.JobID)
	return nil
}

// humanBytes renders a byte count the way the runner's memory fields do, so a
// note about a truncated log is readable at job-log sizes.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	size := float64(n)
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	for _, u := range units {
		size /= unit
		if size < unit {
			return fmt.Sprintf("%.1f %s", size, u)
		}
	}
	return fmt.Sprintf("%.1f PiB", size/unit)
}

// followLogs polls a job's status and prints new log content until the
// job is done. Transient status errors are tolerated with exponential
// backoff (1s -> 30s, up to 10 consecutive failures) so a runner restart
// or Wi-Fi blip does not kill the follow of a job that keeps running;
// after the budget is spent the error names how to resume.
//
// Two sources, in order of preference. When the job image's DeployKey is
// available, the follow reads the runner's log file by byte offset: the
// complete log, and each poll costs only the new bytes. Otherwise it follows
// the bounded view in the status record, which is aligned on what was already
// printed (see logDelta) because that window slides once a job outgrows the
// record's budget. If the file turns out to be unreadable mid-follow (a key
// that stopped matching, a runner with no log files), the follow says so and
// continues on the bounded view rather than going silent. A cancelled ctx
// (Ctrl-C via main's signal.NotifyContext) exits with the resume hint and a
// nil error: the job is unaffected.
func followLogs(ctx context.Context, runner, jobID string, showHeader bool) error {
	lastLogLength := 0
	printedView := ""
	var (
		offset   int64
		fullKey  string
		keyTried bool
		full     bool
	)
	headerShown := false
	consecutiveErrs := 0
	backoff := time.Second
	const (
		maxConsecutiveErrs = 10
		maxBackoff         = 30 * time.Second
	)

	for {
		select {
		case <-ctx.Done():
			fmt.Printf("watching cancelled; job %s still running on %s — resume with %s logs -f %s\n", jobID, runner, runclient.CLIName, jobID)
			return nil
		default:
		}

		status, err := runclient.GetStatusCtx(ctx, runner, jobID)
		if err != nil {
			if ctx.Err() != nil {
				fmt.Printf("watching cancelled; job %s still running on %s — resume with %s logs -f %s\n", jobID, runner, runclient.CLIName, jobID)
				return nil
			}
			// Unknown job / bad key will not heal by retrying.
			if errors.Is(err, runclient.ErrNotFound) || errors.Is(err, runclient.ErrUnauthorized) {
				return err
			}
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutiveErrs {
				return fmt.Errorf("job %s is still on %s; check with %s status %s", jobID, runner, runclient.CLIName, jobID)
			}
			select {
			case <-ctx.Done():
				fmt.Printf("watching cancelled; job %s still running on %s — resume with %s status %s\n", jobID, runner, runclient.CLIName, jobID)
				return nil
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}
		consecutiveErrs = 0
		backoff = time.Second

		// Show header once
		if showHeader && !headerShown {
			fmt.Printf("JobID: %s\n", status.JobID)
			fmt.Printf("Handler: %s\n", status.Handler)
			fmt.Printf("JobType: %s\n", status.JobType)
			fmt.Println("Following logs... (Ctrl+C to stop)")
			fmt.Println("---")
			headerShown = true
		}

		if !keyTried {
			keyTried = true
			if key, err := logDeployKey(status.Handler); err == nil {
				fullKey = key
				full = true
			}
		}

		if full {
			if status.LogBytes == 0 && status.Log != "" {
				// A runner that predates log files: no byte count in the
				// record, so follow the view it does send.
				full = false
			} else if status.LogBytes > offset {
				n, err := runclient.GetLog(ctx, runner, jobID, fullKey, offset, os.Stdout)
				// Bytes that arrived were printed even when the read then
				// failed, so account for them before branching: a partial
				// read must not be printed twice.
				offset += n
				switch {
				case err == nil:
				case errors.Is(err, runclient.ErrLogOffset):
					// The file moved under us (replaced, or reaped and
					// recreated): start over rather than stop.
					fmt.Println("\n--- log restarted on the runner ---")
					offset = 0
				case errors.Is(err, runclient.ErrUnauthorized):
					// A DeployKey that does not match will not start matching.
					fmt.Printf("\ncomplete log not readable here (%v); following the bounded copy the job record keeps\n", err)
					printedView = status.Log
					full = false
				case errors.Is(err, runclient.ErrNotFound):
					// No file yet: the job has printed nothing the runner has
					// flushed, or the runner predates log files. Only give up
					// on the file once the job is over — a follow that started
					// early must not drop to the windowed view on its first poll.
					if status.Done {
						fmt.Println("\nno complete log on the runner; following the bounded copy the job record keeps (it may repeat what was already shown)")
						printedView = status.Log
						full = false
					}
				default:
					fmt.Fprintf(os.Stderr, "\nfetching the log: %v\n", err)
				}
			}
		} else {
			// Bounded-view follow. The runner's view stops growing once the
			// log outgrows the record, and then new content arrives by the
			// window sliding, so "longer than before" is not enough to know
			// what is new.
			if len(status.Log) < lastLogLength {
				fmt.Println("--- log truncated by runner, resyncing ---")
				printedView = ""
			}
			if delta := logDelta(printedView, status.Log); delta != "" {
				fmt.Print(delta)
			}
			printedView = status.Log
			lastLogLength = len(status.Log)
		}

		// Exit when job is done
		if status.Done {
			if status.ErrorMsg != "" {
				fmt.Fprintln(os.Stderr, "\nError:")
				fmt.Fprintln(os.Stderr, status.ErrorMsg)
			}
			fmt.Println("\nJob completed.")
			break
		}

		select {
		case <-ctx.Done():
			fmt.Printf("watching cancelled; job %s still running on %s — resume with %s status %s\n", jobID, runner, runclient.CLIName, jobID)
			return nil
		case <-time.After(1 * time.Second):
		}
	}

	return nil
}

// logDelta returns the part of view the client has not printed yet.
//
// While a job's log fits the record, this is simply what was appended. Once it
// does not, the runner's view keeps the head plus the newest bytes, so new
// output arrives by the window sliding rather than by the text growing:
// aligning on the last line already printed still prints every line once. When
// even that line has scrolled out of the window — a faster logger than the
// poll rate — say so and print the window's newest part, because going silent
// is the failure mode that makes a follow useless.
func logDelta(printed, view string) string {
	if view == "" {
		return ""
	}
	if strings.HasPrefix(view, printed) {
		return view[len(printed):]
	}
	if anchor := lastLine(printed); anchor != "" {
		if at := lastLineStart(view, anchor); at >= 0 {
			return view[at+len(anchor):]
		}
	}
	note := "--- log window moved on: some output was not shown; the complete log is on the runner ---\n"
	if marker := strings.Index(view, "\n[... "); marker >= 0 {
		return note + view[marker+1:]
	}
	return note + view
}

// lastLine returns the final complete line of s ("" when there is none).
func lastLine(s string) string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return ""
	}
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// lastLineStart returns the offset of the last line in view equal to line, or
// -1. The last occurrence is the one to align on: the window keeps the newest
// copy of a repeated line.
func lastLineStart(view, line string) int {
	found := -1
	for start, i := 0, 0; start <= len(view); start += i + 1 {
		rest := view[start:]
		if i = strings.IndexByte(rest, '\n'); i < 0 {
			i = len(rest)
		}
		if rest[:i] == line {
			found = start
		}
		if start+i >= len(view) {
			break
		}
	}
	return found
}
