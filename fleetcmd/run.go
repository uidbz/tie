package fleetcmd

// Fleet administration dispatch. The cmd/tie-fleet binary is a three-
// line main over Run; branded shells call Run with their own Brand so
// every message, config search path, env var, host-side path, and
// default user speaks their dialect.

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

// ErrUsage marks usage errors; shells map it to exit code 2.
var ErrUsage = errors.New("usage")

// Run dispatches one fleet command under the given brand. argv is the
// command line after the program name. Brand assignment is process-
// global (this is a CLI; not safe for concurrent multi-brand use).
func Run(b Brand, argv []string) error {
	brand = b

	if len(argv) < 1 {
		usage()
		return ErrUsage
	}
	cmd, args := argv[0], argv[1:]
	var err error
	switch cmd {
	case "init":
		err = runInit(args)
	case "status":
		err = runStatus(args)
	case "rollout":
		err = runRollout(args)
	case "specs":
		err = runSpecs(args)
	case "autostart":
		err = runAutostart(args)
	case "entries":
		err = runEntries(args)
	case "restart":
		err = runRestart(args)
	case "reload":
		err = runReload(args)
	case "hosts":
		err = runHosts(args)
	case "cert":
		err = runCert(args)
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		usage()
		return ErrUsage
	}
	return err
}

func usage() {
	fmt.Fprint(os.Stderr, bt(`tie-fleet — runner fleet administration

usage: tie-fleet <command> [flags]

commands:
  init                         write the default fleet config to the user
                               config dir (~/.config/tie-fleet/tie-fleet.toml)
  status                       one line per runner: version, commit, load
  rollout [--rev R] [--only H] [--dry-run]
                               build once, then per host: idle-gate, swap
                               binary, restart, health-check, auto-rollback
  specs show                   capabilities per runner (API)
  specs edit [--host H] FILE|  textual, idempotent config edits with backup:
               --set name:cpu:rammb:gpu   add/update [JobTypeSpecs.name]
               --drop name                remove spec section + capability
               --add-cap name             append to Capabilities
               --dry-run                  print diff, write nothing
             with --host, FILE is ignored: the host's
             the runner config (remote_config key) is fetched, edited, and pushed back
  autostart list [--host H]    services with ServiceAutostart=false (adopting runners keep running services regardless)
  autostart set NAME... [--host H]
                               set ServiceAutostart=true for named services
  entries list [--host H]      deployed-images.json service entries (v2.0.x
                               runners: pins, autostart, start-on-access)
  entries pin NAME PORT --host H
                               pin a service's external port (startup-only;
                               a later deploy resets it — re-apply after
                               deploys; then restart the runner)
  entries autostart NAME... [--host H] [--off]
                               set/clear ServiceAutostart in deployed-images.json
  restart [--only H]           idle-gate + autostart warning + service restart
  hosts list                   fleet registry: pending/active hosts (seed API)
  hosts approve|remove <id>    approve a pending joiner / tombstone a host
                               (seed from the 'seed' key in tie-fleet.toml)
  cert status                  TLS cert expiry per runner (warns <30 days)
  cert push (--only H | --all) --crt F --key F [--skip-name-check]
                               remote cert install + hot swap (POST /api/cert,
                               no restart); refuses a cert that does not cover
                               every target's API hostname
  reload [--only H] [--token T] [--restart]
                               hot config reload (no container restart): POST
                               /api/reload with the AdminToken (--token,
                               TIE_FLEET_ADMIN_TOKEN, or the [[Hosts]] token
                               key), else sudo systemctl reload; refuses
                               builds that predate hot reload (SIGHUP would kill them)

global flags (all commands): --conf PATH --ca CERT --ssh-user USER
fleet config: found via conf.LoadConfig search (current dir, then the user
config dir, then /etc/tie-fleet); --conf PATH overrides explicitly.
safety: rollout/restart refuse to touch the host the tool runs on unless
--allow-self (restarting the runner kills every service container on it,
including this tool's own session if it lives there).
`))
}

// parseFlags parses fs over args, allowing flags anywhere among the
// positional arguments (the usage text shows `specs edit FILE --set …`
// and `autostart set NAME --host H`; the flag package alone stops at the
// first positional and silently treats the rest as positionals). A
// literal "--" ends flag parsing. Errors — including -h — are returned
// wrapped in ErrUsage instead of exiting the process.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.Init(fs.Name(), flag.ContinueOnError)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrUsage, fs.Name(), err)
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// noArgs rejects positional arguments for commands that take none, so a
// typo is an error instead of being silently ignored.
func noArgs(fs *flag.FlagSet, pos []string) error {
	if len(pos) > 0 {
		return fmt.Errorf("%w: %s takes no arguments (got %q)", ErrUsage, fs.Name(), pos)
	}
	return nil
}

// commonFlags collects the flags every subcommand shares.
type commonFlags struct {
	conf    string
	ca      string
	sshUser string
}

func (c *commonFlags) register(fs *flag.FlagSet) {
	c.sshUser = brand.SSHUser
	fs.StringVar(&c.conf, "conf", "", bt("explicit fleet config file (default: conf.LoadConfig search: current dir, user config dir, /etc/tie-fleet)"))
	fs.StringVar(&c.ca, "ca", "", "CA certificate file for runner APIs (default: the system trust store)")
	fs.StringVar(&c.sshUser, "ssh-user", c.sshUser, "SSH user on runner hosts")
}
