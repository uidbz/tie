package runscript

import (
	"strings"
	"testing"
)

func TestPipelineBuildsOffline(t *testing.T) {
	hash := strings.Repeat("cd", 32)
	code, out, errb := runOffline(t, `
const p = tie.pipeline("demo")
  .seed("raw", "`+hash+`")
  .stepCPU("align", "aligner:latest", tie.from("raw"), {threads: 4})
  .stepGPU("score", "scorer:latest", tie.from("align").glob("*.bam"), {})
  .step("custom", "x:latest", "CPUv1", tie.from("score"), {});
const _ = print("built");
p
`)
	if code != 0 || out != "built\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
}

func TestPipelineStepWithoutSourceRaises(t *testing.T) {
	code, _, errb := runOffline(t, `tie.pipeline("p").stepCPU("a", "img", tie.merge([]), {})`)
	if code != 1 || !strings.Contains(errb, "selects nothing") {
		t.Fatalf("code=%d err=%q", code, errb)
	}
}

func TestPipelineSubmitNeedsRunner(t *testing.T) {
	code, _, errb := runOffline(t, `tie.pipeline("p").stepCPU("a", "img", tie.tree("h"), {}).submit()`)
	if code != 1 || errb == "" {
		t.Fatalf("code=%d err=%q", code, errb)
	}
}
