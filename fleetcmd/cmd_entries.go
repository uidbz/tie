// entries subcommand: manage the runner's deployed-images.json — the
// v2.0.x home of the DeployedImages table (service external-port pins,
// autostart, start-on-access, memory caps). Facts of life this command
// exists for: the file is read at runner STARTUP only, and the
// `lars deploy` path REWRITES the entry from lars-project.toml,
// resetting ServiceExternalPort to 0 — so pins must be re-applied
// after deploys (observed 2026-12-22). No API edits entries; this is
// the supported path: fetch over SSH, edit, back up, write, re-read to
// verify. DeployKey values are never printed.
package fleetcmd

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

const deployedImagesFile = "deployed-images.json"

func runEntries(args []string) error {
	if len(args) < 1 {
		return errors.New(bt("usage: tie-fleet entries list [--host H] | entries pin NAME PORT --host H | entries autostart NAME... --host H [--off]"))
	}
	switch args[0] {
	case "list":
		return entriesList(args[1:])
	case "pin":
		return entriesPin(args[1:])
	case "autostart":
		return entriesAutostart(args[1:])
	default:
		return fmt.Errorf("unknown entries subcommand %q (want list|pin|autostart)", args[0])
	}
}

// findImagesFileScript locates deployed-images.json on a runner host:
// the runner process's CWD is authoritative (the runner reads the file
// from CWD), with $HOME as the legacy fallback. pgrep matches the
// brand's runner binary. Prints the absolute path, exits 1 if absent.
func findImagesFileScript() string {
	return fmt.Sprintf(`d="$(readlink /proc/$(pgrep -f %s | head -1)/cwd 2>/dev/null)"; for f in "$d/%s" "$HOME/%s"; do [ -f "$f" ] && { echo "$f"; exit 0; }; done; exit 1`,
		brand.RunnerName, deployedImagesFile, deployedImagesFile)
}

type entryTarget struct {
	host string // fleet host Name (ssh target via ssh config)
	path string // absolute remote path of the json file
}

// resolveEntryTargets finds the file on each selected host.
func resolveEntryTargets(cf commonFlags, host string) ([]entryTarget, error) {
	cfg, err := loadFleetConfig(cf.conf)
	if err != nil {
		return nil, err
	}
	ssh := sshRunner{user: cf.sshUser}
	var hosts []Host
	for _, h := range cfg.Hosts {
		if host == "" || h.Name == host {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no fleet host named %q", host)
	}
	var out []entryTarget
	for _, h := range hosts {
		p, err := ssh.run(h.Name, findImagesFileScript())
		if err != nil {
			if host != "" {
				return nil, err
			}
			continue // a host without a v2 runner: skip in fleet-wide list
		}
		out = append(out, entryTarget{host: h.Name, path: strings.TrimSpace(p)})
	}
	return out, nil
}

func fetchEntries(ssh sshRunner, t entryTarget) ([]map[string]any, error) {
	raw, err := ssh.run(t.host, "cat "+t.path)
	if err != nil {
		return nil, err
	}
	imgs, _, err := decodeImages([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%s:%s: %w", t.host, t.path, err)
	}
	return imgs, nil
}

func numField(e map[string]any, key string) (int, bool) {
	if v, ok := e[key]; ok {
		if f, ok := v.(float64); ok {
			return int(f), true
		}
	}
	return 0, false
}

func boolField(e map[string]any, key string) bool {
	b, _ := e[key].(bool)
	return b
}

func fmtEntry(e map[string]any) string {
	name, _ := e["Name"].(string)
	port, _ := numField(e, "ServiceExternalPort")
	return fmt.Sprintf("%-36s service=%-5v port=%-5d autostart=%-5v on_access=%-5v idle_s=%-4d memMB=%d",
		name, boolField(e, "IsService"), port, boolField(e, "ServiceAutostart"),
		boolField(e, "ServiceStartOnAccess"), mustNum(e, "ServiceInactivityTimeout"), mustNum(e, "ServiceMemoryMB"))
}

func mustNum(e map[string]any, key string) int {
	n, _ := numField(e, key)
	return n
}

func entriesList(args []string) error {
	var cf commonFlags
	fs := flag.NewFlagSet("entries list", flag.ContinueOnError)
	cf.register(fs)
	var host string
	fs.StringVar(&host, "host", "", "only this fleet host")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if err := noArgs(fs, pos); err != nil {
		return err
	}
	targets, err := resolveEntryTargets(cf, host)
	if err != nil {
		return err
	}
	ssh := sshRunner{user: cf.sshUser}
	for _, t := range targets {
		imgs, err := fetchEntries(ssh, t)
		if err != nil {
			return err
		}
		sort.Slice(imgs, func(i, j int) bool {
			a, _ := imgs[i]["Name"].(string)
			b, _ := imgs[j]["Name"].(string)
			return a < b
		})
		fmt.Printf("%s: %s (%d entries)\n", t.host, t.path, len(imgs))
		for _, e := range imgs {
			if boolField(e, "IsService") {
				fmt.Println("  " + fmtEntry(e))
			}
		}
	}
	return nil
}

// editEntries applies set() to every named entry (or reports missing
// ones) and re-marshals. Pure and tested; the SSH round-trip wraps it.
func editEntries(data []byte, names []string, set func(e map[string]any) (string, error)) (out []byte, report []string, missing []string, err error) {
	imgs, enveloped, err := decodeImages(data)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, name := range names {
		found := false
		for _, e := range imgs {
			if n, _ := e["Name"].(string); n == name {
				found = true
				r, err := set(e)
				if err != nil {
					return nil, nil, nil, err
				}
				report = append(report, r)
			}
		}
		if !found {
			missing = append(missing, name)
		}
	}
	b, err := encodeImages(imgs, enveloped)
	if err != nil {
		return nil, nil, nil, err
	}
	return append(b, '\n'), report, missing, nil
}

// decodeImages/encodeImages accept both shapes seen in the wild: a
// bare JSON array (older runners) and the {"Images":[...]} envelope
// (v2.0.x deployed-images.json). The envelope shape is preserved.
func decodeImages(data []byte) (imgs []map[string]any, enveloped bool, err error) {
	if err := json.Unmarshal(data, &imgs); err == nil {
		return imgs, false, nil
	}
	var env struct {
		Images []map[string]any `json:"Images"`
	}
	if err := json.Unmarshal(data, &env); err == nil && env.Images != nil {
		return env.Images, true, nil
	}
	return nil, false, errors.New("unexpected shape (want a JSON array of image entries, or an object with an Images array)")
}

func encodeImages(imgs []map[string]any, enveloped bool) ([]byte, error) {
	if enveloped {
		return json.MarshalIndent(map[string]any{"Images": imgs}, "", "  ")
	}
	return json.MarshalIndent(imgs, "", "  ")
}

// pushEdited backs up the remote file, writes the edited copy, then
// re-reads it to verify the bytes landed.
func pushEdited(ssh sshRunner, t entryTarget, edited []byte) error {
	tmp, err := os.CreateTemp("", "deployed-images-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := os.WriteFile(tmp.Name(), edited, 0o600); err != nil {
		return err
	}
	if _, err := ssh.run(t.host, "cp -a "+t.path+" "+t.path+".fleet-bak"); err != nil {
		return fmt.Errorf("remote backup: %w", err)
	}
	if err := ssh.copyTo(tmp.Name(), t.host, t.path); err != nil {
		return err
	}
	back, err := ssh.run(t.host, "cat "+t.path)
	if err != nil {
		return fmt.Errorf("verify read-back failed (file was written; check %s.fleet-bak): %w", t.path, err)
	}
	if _, _, perr := decodeImages([]byte(back)); perr != nil {
		return fmt.Errorf("remote file no longer parses (restore %s.fleet-bak): %w", t.path, perr)
	}
	return nil
}

func entriesPin(args []string) error {
	var cf commonFlags
	fs := flag.NewFlagSet("entries pin", flag.ContinueOnError)
	cf.register(fs)
	var host string
	fs.StringVar(&host, "host", "", "fleet host to edit (required)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if host == "" {
		return errors.New("entries pin needs --host (entries live per runner)")
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: entries pin NAME PORT --host H")
	}
	name, portStr := pos[0], pos[1]
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("bad port %q (want 0 = unpin to pool ports, or 1-65535)", portStr)
	}
	targets, err := resolveEntryTargets(cf, host)
	if err != nil || len(targets) != 1 {
		if err == nil {
			err = fmt.Errorf("host %q has no deployed-images.json", host)
		}
		return err
	}
	t := targets[0]
	ssh := sshRunner{user: cf.sshUser}
	imgs, err := fetchEntries(ssh, t)
	if err != nil {
		return err
	}
	// Conflict gate: the pool never hands out pinned ports, so a pin
	// that collides with another pinned entry or with a running pool
	// port fails at the next start instead of now. Fail now.
	if port > 0 { // unpin (0) can never collide
		for _, e := range imgs {
			n, _ := e["Name"].(string)
			p, ok := numField(e, "ServiceExternalPort")
			if ok && p == port && n != name {
				return fmt.Errorf("port %d already pinned by %s", port, n)
			}
		}
	}
	data, err := ssh.run(t.host, "cat "+t.path)
	if err != nil {
		return err
	}
	edited, report, missing, err := editEntries([]byte(data), []string{name}, func(e map[string]any) (string, error) {
		old, _ := numField(e, "ServiceExternalPort")
		e["ServiceExternalPort"] = port
		return fmt.Sprintf("%s: ServiceExternalPort %d -> %d", name, old, port), nil
	})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("not in %s:%s: %s (entries list --host %s to see names)", t.host, t.path, strings.Join(missing, ", "), t.host)
	}
	for _, r := range report {
		fmt.Println("  " + r)
	}
	if err := pushEdited(ssh, t, edited); err != nil {
		return err
	}
	fmt.Printf("wrote %s:%s\n", t.host, t.path)
	fmt.Println(bt("takes effect at the next " + brand.RunnerName + " restart (lars-fleet restart --only " + t.host + "); a later deploy REWRITES this entry from lars-project.toml and resets the pin — re-apply after deploys"))
	return nil
}

func entriesAutostart(args []string) error {
	var cf commonFlags
	fs := flag.NewFlagSet("entries autostart", flag.ContinueOnError)
	cf.register(fs)
	var host string
	var off bool
	fs.StringVar(&host, "host", "", "fleet host to edit (required)")
	fs.BoolVar(&off, "off", false, "clear autostart instead of setting it")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if host == "" {
		return errors.New("entries autostart needs --host (entries live per runner)")
	}
	if len(pos) == 0 {
		return errors.New("entries autostart needs service NAMEs")
	}
	targets, err := resolveEntryTargets(cf, host)
	if err != nil || len(targets) != 1 {
		if err == nil {
			err = fmt.Errorf("host %q has no deployed-images.json", host)
		}
		return err
	}
	t := targets[0]
	ssh := sshRunner{user: cf.sshUser}
	data, err := ssh.run(t.host, "cat "+t.path)
	if err != nil {
		return err
	}
	edited, report, missing, err := editEntries([]byte(data), pos, func(e map[string]any) (string, error) {
		n, _ := e["Name"].(string)
		old := boolField(e, "ServiceAutostart")
		e["ServiceAutostart"] = !off
		return fmt.Sprintf("%s: ServiceAutostart %v -> %v", n, old, !off), nil
	})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("not in %s:%s: %s", t.host, t.path, strings.Join(missing, ", "))
	}
	for _, r := range report {
		fmt.Println("  " + r)
	}
	if err := pushEdited(ssh, t, edited); err != nil {
		return err
	}
	fmt.Printf("wrote %s:%s\n", t.host, t.path)
	fmt.Println(bt("takes effect at the next " + brand.RunnerName + " restart"))
	return nil
}
