package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"

	"github.com/uidbz/tie/client"
	"github.com/urfave/cli/v3"
)

// cmdFilehost groups filehost administration (ADR 0003). It talks to the
// filehost's admin API, which needs an account with Role = "admin" on the
// filehost: give that account its own [FileHosts.<name>] entry (it may share
// the URL of the entry used for uploads) and select it with --host.
func cmdFilehost(a *app) *cli.Command {
	return &cli.Command{
		Name:  "filehost",
		Usage: "Administer filehosts: disks (branches), space and reaper state",
		Commands: []*cli.Command{
			cmdFilehostStatus(a),
		},
	}
}

// cmdFilehostStatus prints one row per branch of every store from
// GET /-/admin/stats. It is cron-able: exit 1 when a branch is offline (which
// also pauses the reaper) or a dir index is not yet built, 4 when a filehost
// cannot be asked.
func cmdFilehostStatus(a *app) *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "Show each store's branches (disks): mode, online state, space and blob counts",
		Description: "One row per branch, tab-separated (or --format json):\n" +
			"host, store, branch id, path, mode, online, total bytes, free bytes,\n" +
			"free percent, min-free bytes, blobs, blob bytes, quarantined (corrupt)\n" +
			"blobs, blobs checked in the current scrub pass, when the last full scrub\n" +
			"pass finished, and the reason a branch is offline. Blob counts come from the filehost's periodic usage scan and\n" +
			"are approximate between scans.\n" +
			"\n" +
			"Without --host every configured filehost is asked once per URL and\n" +
			"account. The account needs Role = \"admin\" on the filehost.\n" +
			"\n" +
			"Exit status: 0 all clear; 1 a branch is offline (the reaper is paused\n" +
			"until it is back), a branch holds quarantined (corrupt) blobs, the reaper\n" +
			"is held by an unhealed manifest, or a store's dir index is still being built;\n" +
			"4 a filehost could not be reached or refused the request.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "host", Usage: "Ask only this configured filehost ([FileHosts.<name>])"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			names, err := statusHosts(a.tie, cmd.String("host"))
			if err != nil {
				return exitError{code: exitUsage, msg: err.Error()}
			}
			o, err := a.outFor(cmd, "host", "store", "branch", "path", "mode", "online",
				"total_bytes", "free_bytes", "free_percent", "min_free_bytes", "blobs", "blob_bytes",
				"quarantined", "scrub_checked", "scrub_last_complete", "offline_reason")
			if err != nil {
				return err
			}
			unreachable, problems := 0, 0
			for _, name := range names {
				host := a.tie.Config.FileHosts[name]
				st, err := client.FileHostClient(host).AdminStats(ctx)
				if err != nil {
					unreachable++
					fmt.Fprintf(os.Stderr, "tie filehost status: %s (%s): %v\n", name, host.URL, err)
					continue
				}
				if st.Reaper.Enabled && len(st.Reaper.SkippedFor) > 0 {
					fmt.Fprintf(os.Stderr, "tie filehost status: %s: the reaper's last pass was skipped: branches offline %v\n", name, st.Reaper.SkippedFor)
				}
				if len(st.Reaper.HeldBy) > 0 {
					problems++
					fmt.Fprintf(os.Stderr, "tie filehost status: %s: the reaper is held: corrupt directory manifests await healing %v\n", name, st.Reaper.HeldBy)
				}
				for _, s := range st.Stores {
					if !s.DirIndexReady {
						problems++
						fmt.Fprintf(os.Stderr, "tie filehost status: %s: store %s: dir index not built yet (the reaper builds it before sweeping)\n", name, s.Name)
					}
					for _, b := range s.Branches {
						if !b.Online {
							problems++
						}
						if b.Quarantined > 0 {
							problems++
							fmt.Fprintf(os.Stderr, "tie filehost status: %s: branch %s: %d corrupt %s in quarantine (heal with tie sync-blobs from a backup, then remove them)\n",
								name, b.Path, b.Quarantined, plural(b.Quarantined, "blob", "blobs"))
						}
						pct := ""
						if b.SpaceKnown {
							pct = strconv.FormatFloat(b.FreeFraction*100, 'f', 1, 64)
						}
						checked, last := "", ""
						if b.Scrub != nil {
							checked, last = strconv.FormatInt(b.Scrub.Checked, 10), b.Scrub.LastComplete
						}
						o.row(name, s.Name, b.ID, b.Path, b.Mode, strconv.FormatBool(b.Online),
							strconv.FormatUint(b.TotalBytes, 10), strconv.FormatUint(b.FreeBytes, 10), pct,
							strconv.FormatUint(b.MinFreeBytes, 10), strconv.FormatInt(b.Blobs, 10),
							strconv.FormatInt(b.BlobBytes, 10), strconv.Itoa(b.Quarantined), checked, last, b.OfflineReason)
					}
				}
			}
			if err := o.flush(); err != nil {
				return operationalError("%v", err)
			}
			switch {
			case unreachable > 0:
				return exitError{code: exitOperational, msg: fmt.Sprintf("%d %s could not be asked", unreachable, plural(unreachable, "filehost", "filehosts"))}
			case problems > 0:
				return exitError{code: exitProblems, msg: fmt.Sprintf("%d %s need attention", problems, plural(problems, "item", "items"))}
			}
			return nil
		},
	}
}

// statusHosts picks the configured filehosts to ask: the named one, else every
// entry once per (URL, account) pair, in name order.
func statusHosts(tc *client.TieClient, name string) ([]string, error) {
	if name != "" {
		if _, ok := tc.Config.FileHosts[name]; !ok {
			return nil, fmt.Errorf("unknown filehost %q (no [FileHosts.%s] entry in config)", name, name)
		}
		return []string{name}, nil
	}
	all := make([]string, 0, len(tc.Config.FileHosts))
	for n := range tc.Config.FileHosts {
		all = append(all, n)
	}
	sort.Strings(all)
	seen := map[string]bool{}
	var out []string
	for _, n := range all {
		h := tc.Config.FileHosts[n]
		key := h.URL + "\x00" + h.Username
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no filehost configured")
	}
	return out, nil
}
