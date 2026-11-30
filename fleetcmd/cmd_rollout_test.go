// Rollout safety regressions: the binary and the runner config swap and
// roll back as one pair. A failed cutover that restores .prev while
// leaving the new binary's config in place (a store directory the old
// binary cannot even open) crash-loops the rolled-back runner.
package fleetcmd

import (
	"strings"
	"testing"
)

func TestRolloutBackupScriptSnapshotsPair(t *testing.T) {
	b := backupScript("/opt/tie-runner", "tie-runner-config.toml")
	for _, want := range []string{
		"cp -a /opt/tie-runner /opt/tie-runner.prev",
		"cp -a ~/tie-runner-config.toml ~/tie-runner-config.toml.rollout-bak",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("backup script missing %q:\n%s", want, b)
		}
	}
	// A missing config must not abort the backup (guarded, not bare).
	if strings.Contains(b, "test -f ~/tie-runner-config.toml &&") {
		t.Errorf("unguarded && under set -e aborts on a missing config:\n%s", b)
	}
}

func TestRolloutRollbackScriptRestoresPair(t *testing.T) {
	rb := rollbackScript("/opt/tie-runner", "tie-runner-config.toml", "sudo systemctl restart tie-runner")
	for _, want := range []string{
		"mv -f /opt/tie-runner.prev /opt/tie-runner",
		"sudo setcap cap_net_bind_service+ep /opt/tie-runner",
		"mv -f ~/tie-runner-config.toml.rollout-bak ~/tie-runner-config.toml",
		"sudo systemctl restart tie-runner",
	} {
		if !strings.Contains(rb, want) {
			t.Errorf("rollback script missing %q:\n%s", want, rb)
		}
	}
	// Restore order: config back before the service restarts, or the
	// restored binary starts against the config that killed the swap.
	if strings.Index(rb, "rollout-bak ~/tie-runner-config.toml") > strings.Index(rb, "sudo systemctl restart") {
		t.Errorf("config restore must precede the restart:\n%s", rb)
	}
}
