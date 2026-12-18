package runscript

import (
	"strings"
	"testing"
)

func TestTemplateCompilesUnderEveryBrand(t *testing.T) {
	brands := []Brand{DefaultBrand, {GlobalName: "acme", Ext: ".acme"}}
	opts := []TemplateOpts{
		{Image: "app:latest"},
		{Image: "app:latest", Runner: "https://runner.example:1163"},
		{Image: "app:latest", Runner: "r.example", App: "test-app", Reference: "docs: https://docs.example/scripting"},
		{Image: `we"ird:tag`, Runner: `a"b`},
	}
	for _, b := range brands {
		for i, o := range opts {
			src := Template(b, o)
			if err := Check(b, "tpl", src); err != nil {
				t.Errorf("%s/%d: %v\n%s", b.globalName(), i, err, src)
			}
			if !strings.Contains(src, b.globalName()+".") && !strings.Contains(src, "= "+b.globalName()+";") {
				t.Errorf("%s/%d: global not used:\n%s", b.globalName(), i, src)
			}
		}
	}
}

func TestTemplateShape(t *testing.T) {
	src := Template(DefaultBrand, TemplateOpts{Image: "img:1", Runner: "https://r", App: "test-app"})
	for _, want := range []string{
		`const lab = tie.with({runner: "https://r", app: "test-app"});`,
		`lab.upload(input).runCPU("img:1", settings)`,
		`run.download(output)`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("missing %q in\n%s", want, src)
		}
	}
}
