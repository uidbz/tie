package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/uidbz/tie/client"
	"github.com/uidbz/tie/io/synclib"
	"github.com/urfave/cli/v3"
)

// cmdSyncBlobs is the ADR-0001 P1 blob half: a one-shot replicator that
// makes the target filehost hold every blob the source's store holds. It
// needs no triplestore — blobs are content-addressed and self-describing —
// so the command is config-exempt and addresses both endpoints by URL.
func cmdSyncBlobs(a *app) *cli.Command {
	return &cli.Command{
		Name:  "sync-blobs",
		Usage: "One-shot blob replication: push every blob one filehost's store has that another lacks (ADR-0001 P1)",
		Description: "sync-blobs reconciles two filehost stores: it pages the source's key list\n" +
			"(GET /-/keys/{store}), asks the target which keys it already holds\n" +
			"(POST /-/has, in --batch-sized groups), and uploads only the difference\n" +
			"through the ordinary PUT /upload/{hash} path, in ascending hash order.\n" +
			"The listing is point-in-time: run it periodically, not as a daemon — a blob\n" +
			"added to the source while paging is caught next round. A blob reaped from\n" +
			"the source mid-run, or whose bytes at the source no longer match its\n" +
			"address (rot the source's scrub has not quarantined yet; the target\n" +
			"refuses it, so rot never reaches a backup), is skipped and named on\n" +
			"stderr; the rest of the run still lands and the command exits 1.\n" +
			"\n" +
			"Run in reverse — --from <backup> --to <primary> — it heals the primary:\n" +
			"a blob the primary's scrub quarantined is missing there, so it is\n" +
			"copied back from the backup, re-verified on upload.\n" +
			"\n" +
			"Retention is carried over explicitly (the ADR requires it): each pushed\n" +
			"blob's expiry is read from the source and sent as the upload's\n" +
			"Tie-Retention header, so permanent blobs stay permanent on the target and\n" +
			"a target store's DefaultRetention never quietly stamps replicated blobs.\n" +
			"Owner tokens are not carried (they are secrets the source never reveals);\n" +
			"an owned entry on the source arrives unowned. Cross-site reaper policy is\n" +
			"still an open design question in the ADR — this command mirrors blobs and\n" +
			"their expiries, nothing else.\n" +
			"\n" +
			"--dry-run prints exactly what a run would push (scanned/missing/bytes)\n" +
			"without fetching or uploading a byte. --all repeats the diff per store\n" +
			"name, the same name on both sides; the filehost API has no store-listing\n" +
			"endpoint, so the names must be given.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "from", Required: true, Usage: "Source filehost URL"},
			&cli.StringFlag{Name: "to", Required: true, Usage: "Target filehost URL"},
			&cli.StringFlag{Name: "from-store", Usage: "Source store name (empty: the source's default store)"},
			&cli.StringFlag{Name: "to-store", Usage: "Target store name (empty: the target's default store; must match --from-store)"},
			&cli.StringSliceFlag{Name: "all", Usage: "Sync these stores pairwise by name instead of the default store (repeatable: --all a --all b)"},
			&cli.BoolFlag{Name: "dry-run", Usage: "Report the planned pushes and bytes; upload nothing"},
			&cli.IntFlag{Name: "batch", Value: synclib.DefaultBatch, Usage: "Has batch size and Keys page size (1..10000)"},
			&cli.StringFlag{Name: "from-user", Usage: "HTTP Basic Auth user for the source"},
			&cli.StringFlag{Name: "from-password", Usage: "HTTP Basic Auth password for the source", Sources: cli.EnvVars("TIE_SYNC_FROM_PASSWORD")},
			&cli.StringFlag{Name: "to-user", Usage: "HTTP Basic Auth user for the target"},
			&cli.StringFlag{Name: "to-password", Usage: "HTTP Basic Auth password for the target", Sources: cli.EnvVars("TIE_SYNC_TO_PASSWORD")},
			&cli.BoolFlag{Name: "insecure", Usage: "Skip TLS certificate verification on both endpoints"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			dryRun := cmd.Bool("dry-run")
			batch := cmd.Int("batch")
			if batch < 1 || batch > 10000 {
				return exitError{code: exitUsage, msg: fmt.Sprintf("--batch must be between 1 and 10000, got %d", batch)}
			}
			fromStore, toStore := cmd.String("from-store"), cmd.String("to-store")
			names := cmd.StringSlice("all")
			if len(names) > 0 && (fromStore != "" || toStore != "") {
				return exitError{code: exitUsage, msg: "--all names the stores to sync pairwise; combine it with neither --from-store nor --to-store"}
			}
			if len(names) == 0 {
				names = []string{""} // one run: each endpoint's default store
			}
			seen := map[string]bool{}
			for _, name := range names {
				if seen[name] {
					return exitError{code: exitUsage, msg: fmt.Sprintf("--all names store %q twice", name)}
				}
				seen[name] = true
			}

			// The store rides both sides of one pairwise sync, so the client
			// per store carries it as the Tie-Store header (Has, upload).
			hostOf := func(url, store, user, pass string) client.FileHost {
				return client.FileHost{URL: url, Store: store, Username: user, Password: pass, Insecure: cmd.Bool("insecure")}
			}
			var total synclib.Summary
			for _, name := range names {
				src := client.FileHostClient(hostOf(cmd.String("from"), name, cmd.String("from-user"), cmd.String("from-password")))
				dst := client.FileHostClient(hostOf(cmd.String("to"), name, cmd.String("to-user"), cmd.String("to-password")))
				sum, err := synclib.Sync(ctx, src, dst, synclib.Options{Batch: batch, DryRun: dryRun})
				for _, f := range sum.Failed {
					fmt.Fprintf(os.Stderr, "tie sync-blobs: skipped %s: %v\n", f.Hash, f.Err)
				}
				if err != nil {
					// A partial run is still a run: report what landed before
					// the failure, then fail. A retried sync re-diffs from
					// scratch, so pushed blobs are never counted twice.
					printSyncLine(dryRun, sum)
					if errors.Is(err, synclib.ErrIncomplete) {
						// Everything else landed; only the listed blobs are
						// missing (rotten or reaped at the source). Exit 1, not
						// 4: a finding, not an outage.
						return exitError{code: exitProblems, msg: err.Error()}
					}
					return operationalError("%v", err)
				}
				printSyncLine(dryRun, sum)
				total.Scanned += sum.Scanned
				total.Missing += sum.Missing
				total.Pushed += sum.Pushed
				total.Bytes += sum.Bytes
			}
			if len(names) > 1 {
				total.Store = "total (" + strings.Join(names, ",") + ")"
				printSyncLine(dryRun, total)
			}
			return nil
		},
	}
}

// printSyncLine is the summary the operator reads per store (and once for the
// total across --all). One line per store keeps a multi-store run grep-able.
func printSyncLine(dryRun bool, s synclib.Summary) {
	store := s.Store
	if store == "" {
		store = "default"
	}
	verb := "pushed"
	planned := s.Pushed
	if dryRun {
		// A dry run never pushes, so the line reports the plan: every
		// missing blob is one planned push.
		verb, planned = "would push", s.Missing
	}
	fmt.Printf("sync-blobs store=%s scanned=%d missing=%d %s=%d bytes=%d\n",
		store, s.Scanned, s.Missing, verb, planned, s.Bytes)
}
