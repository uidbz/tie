package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/uidbz/tie/client"
	"github.com/urfave/cli/v3"
)

// app is what every command runs against: the loaded config and a client
// scoped to the collection the user selected. It replaces the package-level
// `tie` global (§7.6) — the global is what forced the command tree to be built
// after a pre-parse of os.Args, because a command that wanted the client had no
// way to be handed one.
type app struct {
	config client.Config
	tie    *client.TieClient
	// configLoaded records that a config file was actually read, so `tie
	// version` does not probe the built-in default filehost in an offline run.
	configLoaded bool
	// configErr is why no config was loaded: a missing file (which `tie conf
	// create` fixes) or an unreadable one. The Before hook turns it into the
	// message and exit code a command fails with.
	configErr error
}

// configExempt are the commands that work without a loaded config: they report
// on the build itself, create the config, or (sync-blobs) address two filehosts
// purely by URL, with no triplestore involved. The empty name is the bare `tie`
// invocation, which prints help.
func configExempt(name string) bool {
	switch name {
	case "", "version", "conf", "help", "completion", "generate-shell-completion", "sync-blobs":
		return true
	}
	return false
}

// before is the guard every command used to carry as its own
// `if tie == nil { return errors.New("Error: Config not loaded") }` — 31 copies
// of the same three lines. A config that failed to load is an environment
// failure rather than a failed operation, so it exits 2.
func (a *app) before(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	// Construction globals spelled after the subcommand are refused before
	// anything runs: the client was built before them and they would be
	// silently ignored (#143).
	if err := lateGlobalFlagErr(cmd, cmd.Args().Slice()); err != nil {
		return ctx, err
	}
	// `tie dump --file x.tie` is an offline export and needs no config. This
	// runs ahead of the client checks: a broken TripleStoreURL elsewhere in the
	// config must not stop an offline dump (#148), and a trailing --read-only
	// was already refused by the guard above.
	if offlineDump(cmd) {
		if a.tie == nil {
			slog.SetDefault(engineLogger(cmd))
		}
		return ctx, nil
	}
	// The hook runs on the root command, so the command about to execute is the
	// first positional argument, not cmd.Name.
	if a.tie != nil {
		if err := a.tie.Err(); err != nil {
			return ctx, exitError{code: exitOperational, msg: err.Error()}
		}
		// The library reports what it notices through a slog logger rather than
		// writing to stderr itself (§6.1); this is where it reaches the terminal.
		logger := cliLogger(cmd)
		a.tie.Logger = logger
		if a.tie.IsLocal() {
			// tiedb logs collection loads at Info through the process default;
			// keep that at warning unless -v asks for the detail.
			slog.SetDefault(engineLogger(cmd))
		}
	}
	if configExempt(cmd.Args().First()) {
		return ctx, nil
	}
	if a.tie == nil {
		return ctx, exitError{code: exitUsage, msg: a.configMessage()}
	}
	return ctx, nil
}

// offlineDump reports whether this is `dump --file …`, which reads a .tie file
// directly and must work with no config at all.
func offlineDump(cmd *cli.Command) bool {
	args := cmd.Args().Slice()
	if len(args) == 0 || args[0] != "dump" {
		return false
	}
	for _, a := range args[1:] {
		if a == "--file" || a == "-f" ||
			strings.HasPrefix(a, "--file=") || strings.HasPrefix(a, "-f=") {
			return true
		}
	}
	return false
}

// cliLogger is the stderr sink for library messages. No timestamps — a human
// scanning a terminal reads the message, not the clock. The default level shows
// warnings and what an import did to history, which is what the library used to
// print unconditionally; -q keeps errors, -v adds the per-file chatter.
func cliLogger(cmd *cli.Command) *slog.Logger {
	return stderrLogger(levelFor(cmd, slog.LevelInfo))
}

// engineLogger is the sink for tiedb's own package-level slog output in direct
// mode. Collection loading is chatty at Info; warning is the useful default,
// with -v restoring the detail and -q keeping only errors.
func engineLogger(cmd *cli.Command) *slog.Logger {
	return stderrLogger(levelFor(cmd, slog.LevelWarn))
}

func levelFor(cmd *cli.Command, def slog.Level) slog.Level {
	switch {
	case cmd.Bool("quiet"):
		return slog.LevelError
	case cmd.Bool("verbose"):
		return slog.LevelDebug
	default:
		return def
	}
}

func stderrLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	}))
}

// configMessage says why a command cannot run: either there is no config to
// load — which `tie conf create` writes, and which no other command will do on
// your behalf (§6.6) — or the file that is there cannot be read.
func (a *app) configMessage() string {
	var de dbFileError
	if errors.As(a.configErr, &de) {
		return de.Error()
	}
	if a.configErr == nil {
		return "config not loaded"
	}
	if os.IsNotExist(a.configErr) {
		return "no config found: run `tie conf create`, or point at one with -C or $TIE_CONFIG"
	}
	return "config not loaded: " + a.configErr.Error()
}

// outFor builds the renderer one command prints through, honouring the global
// --format flag (§6.4). A bad --format is a usage error, so it exits 2.
func (a *app) outFor(ctx *cli.Command, header ...string) (*out, error) {
	format, err := outputFormat(ctx)
	if err != nil {
		return nil, exitError{code: 2, msg: err.Error()}
	}
	return newOut(format, os.Stdout, header...), nil
}

// The fsck exit codes (§6.5): 0 clean, 1 problems found, 2 usage error, 4
// operational failure. A script has to tell a broken store from a broken
// network, and both used to be 1.
const (
	exitProblems    = 1
	exitUsage       = 2
	exitOperational = 4
)

// operationalError reports a failure to *run* rather than a finding: exit 4, so
// cron can tell a damaged store (1) from an unreachable server (4) (§6.5).
func operationalError(format string, args ...any) error {
	return exitError{code: exitOperational, msg: fmt.Sprintf(format, args...)}
}

// exitError carries the exit code a failure should produce, so a command can
// distinguish "wrong environment" (2) from "the operation failed" (1).
type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }
