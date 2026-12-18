package runscript

import (
	"os"
	"strings"

	"github.com/uidbz/tie/runclient"
)

// Brand names a distribution's face of the scripting API. The engine is
// brand-free; a branded command-line tool passes its own Brand to RunFile.
type Brand struct {
	// GlobalName is the script global that holds the client ("tie").
	GlobalName string
	// Ext is the script file extension with its dot (".tie").
	Ext string
	// CLIName is the command named in advice such as "resume with
	// <CLIName> status <id>" (runclient.CLIName).
	CLIName string
	// AuthUser is the Basic Auth user runners expect (runclient.AuthUser).
	AuthUser string
	// RunnerEnvVar names the environment variable holding the seed runner.
	RunnerEnvVar string
	// DefaultRunner is used when neither the script nor RunnerEnvVar names
	// a runner. Empty means a script must name one.
	DefaultRunner string
	// DebugEnvVar, when set in the environment, turns on the request
	// dumps (it is mapped onto TIE_DEBUG).
	DebugEnvVar string
	// TempPrefix is the os.MkdirTemp pattern for downloaded app files.
	TempPrefix string
	// DeployKeys resolves an image's deploy key, which resuming a
	// pipeline needs. May be nil.
	DeployKeys func(image string) (string, error)
}

// DefaultBrand is the open-source default.
var DefaultBrand = Brand{
	GlobalName:   "tie",
	Ext:          ".tie",
	CLIName:      "tie-run",
	AuthUser:     "tie",
	RunnerEnvVar: "TIE_RUNNER",
	TempPrefix:   "tie-*",
}

func (b Brand) globalName() string {
	if b.GlobalName == "" {
		return "tie"
	}
	return b.GlobalName
}

func (b Brand) tempPrefix() string {
	if b.TempPrefix == "" {
		return "tie-*"
	}
	return b.TempPrefix
}

// apply sets the process-wide runclient seams. A command-line process runs
// one script, so process-global is fine (the same contract as fleetcmd).
func (b Brand) apply() {
	if b.AuthUser != "" {
		runclient.AuthUser = b.AuthUser
	}
	if b.CLIName != "" {
		runclient.CLIName = b.CLIName
	}
	if b.DebugEnvVar != "" {
		if v := os.Getenv(b.DebugEnvVar); v != "" && os.Getenv("TIE_DEBUG") == "" {
			os.Setenv("TIE_DEBUG", v)
		}
	}
}

// seedRunner resolves the runner a script starts with: the environment
// variable (a bare host gets https://), then the brand default.
func (b Brand) seedRunner() string {
	if b.RunnerEnvVar != "" {
		if v := strings.TrimSpace(os.Getenv(b.RunnerEnvVar)); v != "" {
			return normalizeRunner(v)
		}
	}
	return normalizeRunner(b.DefaultRunner)
}

func normalizeRunner(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "://") {
		return s
	}
	return "https://" + s
}
