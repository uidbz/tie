package runscript

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// Every exported method of a handle needs an explicit signature (a *T result
// is otherwise typed T | null and breaks chains).
func TestEverySignatureCovered(t *testing.T) {
	for _, h := range handleTypes() {
		for i := 0; i < h.typ.NumMethod(); i++ {
			name := h.typ.Method(i).Name
			if name == "OpaqueType" {
				continue
			}
			if _, ok := h.sigs[name]; !ok {
				t.Errorf("%s.%s has no signature", h.typ.Elem().Name(), name)
			}
		}
		for name := range h.sigs {
			if _, ok := h.typ.MethodByName(name); !ok {
				t.Errorf("%s: signature for missing method %s", h.typ.Elem().Name(), name)
			}
		}
	}
}

const templateScript = `
const lab = tie.with({runner: "https://runner.example", debug: false});
const input = "in";
const settings = {mynumber: 42};
const run = lab.upload(input).runCPU("img:latest", settings);
const _ = print("==> App output:", run.appOutput());
run.download("out")
`

func TestTemplateShapeCompiles(t *testing.T) {
	if err := Check(DefaultBrand, "t.tie", templateScript); err != nil {
		t.Fatal(err)
	}
}

func TestTypoIsCaughtBeforeAnyCall(t *testing.T) {
	var out, errb bytes.Buffer
	code := RunSource(context.Background(), DefaultBrand, "t.tie",
		"const _ = print(\"first\");\ntie.uplod(\"x\")", nil, &out, &errb)
	if code != 1 || out.Len() != 0 {
		t.Fatalf("code=%d out=%q", code, out.String())
	}
	if !strings.Contains(errb.String(), "uplod") {
		t.Errorf("stderr = %q", errb.String())
	}
}

func TestNoRunnerFailsFast(t *testing.T) {
	t.Setenv("TIE_RUNNER", "")
	var out, errb bytes.Buffer
	code := RunSource(context.Background(), DefaultBrand, "t.tie",
		"const _ = print(\"before\");\ntie.upload(\"x\")", nil, &out, &errb)
	if code != 1 {
		t.Fatalf("code = %d", code)
	}
	if out.String() != "before\n" {
		t.Errorf("stdout = %q", out.String())
	}
	if !strings.Contains(errb.String(), "no runner") || !strings.Contains(errb.String(), "TIE_RUNNER") {
		t.Errorf("stderr = %q", errb.String())
	}
}

func TestWithRejectsUnknownKey(t *testing.T) {
	var out, errb bytes.Buffer
	code := RunSource(context.Background(), DefaultBrand, "t.tie",
		`tie.with({runnr: "x"})`, nil, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), `unknown key "runnr"`) {
		t.Fatalf("code=%d stderr=%q", code, errb.String())
	}
}

func TestRecoveredFailureStillExitsOne(t *testing.T) {
	t.Setenv("TIE_RUNNER", "")
	var out, errb bytes.Buffer
	code := RunSource(context.Background(), DefaultBrand, "t.tie",
		`const r = try { tie.upload("x").hash() } catch (e) { "recovered" };
r`, nil, &out, &errb)
	if code != 1 || out.String() != "recovered\n" {
		t.Fatalf("code=%d out=%q", code, out.String())
	}
	if !strings.Contains(errb.String(), "recovered with try") {
		t.Errorf("stderr = %q", errb.String())
	}
}

func TestBrandGlobalAndRunnerEnv(t *testing.T) {
	b := Brand{GlobalName: "acme", Ext: ".acme", RunnerEnvVar: "ACME_RUNNER", DefaultRunner: "runner.acme.test"}
	t.Setenv("ACME_RUNNER", "")
	if got := b.seedRunner(); got != "https://runner.acme.test" {
		t.Errorf("default runner = %q", got)
	}
	t.Setenv("ACME_RUNNER", "other:1163")
	if got := b.seedRunner(); got != "https://other:1163" {
		t.Errorf("env runner = %q", got)
	}
	if err := Check(b, "x", `acme.runner()`); err != nil {
		t.Errorf("brand global: %v", err)
	}
}

func TestClientDebugFollowsProcessDebug(t *testing.T) {
	t.Setenv("TIE_DEBUG", "")
	if newClient(&session{brand: DefaultBrand}).debug {
		t.Error("debug must default off")
	}
	t.Setenv("TIE_DEBUG", "1")
	if !newClient(&session{brand: DefaultBrand}).debug {
		t.Error("debug must follow TIE_DEBUG")
	}
	c, err := newClient(&session{brand: DefaultBrand}).With(map[string]any{"debug": false})
	if err != nil || c.debug {
		t.Errorf("with({debug: false}) must override: %v %v", c, err)
	}
}
