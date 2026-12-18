package runscript

import (
	"strconv"
	"strings"
)

// TemplateOpts fill in a starter script.
type TemplateOpts struct {
	// Image is the image the starter runs ("myapp:latest").
	Image string
	// Runner, when set, is written into the script; empty leaves the runner
	// to the environment.
	Runner string
	// App, when set, is a path or URL of an app the starter injects.
	App string
	// Reference, when set, is a line naming the documentation.
	Reference string
}

// Template returns a starter script for brand b: upload an input, run it,
// print the app's output and download the result.
func Template(b Brand, o TemplateOpts) string {
	g := b.globalName()
	var sb strings.Builder
	sb.WriteString("// " + g + " run script (Risor v3).\n")
	if o.Reference != "" {
		sb.WriteString("// " + o.Reference + "\n")
	}
	var cfg []string
	if o.Runner != "" {
		cfg = append(cfg, "runner: "+strconv.Quote(o.Runner))
	}
	if o.App != "" {
		cfg = append(cfg, "app: "+strconv.Quote(o.App))
	}
	if len(cfg) > 0 {
		sb.WriteString("const lab = " + g + ".with({" + strings.Join(cfg, ", ") + "});\n")
	} else {
		sb.WriteString("const lab = " + g + ";\n")
	}
	sb.WriteString("const input = \"test-input\";\n")
	sb.WriteString("const output = \"test-output\";\n")
	sb.WriteString("const settings = {mynumber: 42};\n\n")
	sb.WriteString("const run = lab.upload(input).runCPU(" + strconv.Quote(o.Image) + ", settings);\n")
	sb.WriteString("const _ = print(\"==> App output:\\n\" + run.appOutput());\n\n")
	sb.WriteString("run.download(output)\n")
	return sb.String()
}
