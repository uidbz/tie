package runscript

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every script in docs/scripting.md must compile: the guide is the contract,
// and the checker is the judge. Fenced blocks that mention the script global
// are scripts; the starter at the top is also pinned by the Template test.
func TestScriptingGuideSnippetsCompile(t *testing.T) {
	b, err := os.ReadFile("../docs/scripting.md")
	if err != nil {
		t.Skip("docs not present:", err)
	}
	fence := regexp.MustCompile("(?s)```([a-z]*)\n(.*?)```")
	n := 0
	for _, m := range fence.FindAllStringSubmatch(string(b), -1) {
		lang, body := m[1], m[2]
		if lang == "bash" || !strings.Contains(body, "const ") {
			continue
		}
		// The pipeline snippets end in calls on handles declared above them;
		// each block is a whole script, so it must stand alone.
		n++
		if err := Check(DefaultBrand, "docs.tie", body); err != nil {
			t.Errorf("snippet %d does not compile: %v\n%s", n, err, body)
		}
	}
	if n < 4 {
		t.Errorf("only %d snippets found; the guide changed shape?", n)
	}
}

func TestLanguagePrimerExpressionsCompile(t *testing.T) {
	for _, src := range []string{
		`const names = ["a", "b"]; names.map(n => n + ".txt")`,
		`const names = ["a", "b"]; names.filter(n => n != "a")`,
		`const names = ["a"]; if (len(names) > 1) { "big" } else { "small" }`,
		`const base = {a: 1}; {...base, extra: 1}`,
		`try { tie.runner() } catch (e) { "fallback" }`,
		`const r = try { tie.upload("x").hash() } catch (e) { "recovered" }; r`,
		`const p = tie.pipeline("p").stepCPU("a", "i", tie.tree("0123"), {}); const run = p.submit(); const done = try { run.wait() } catch (e) { run }; done.stepStatus("a")`,
		`strings.upper(os.env("HOME")) + filepath.join("a", "b") + now()`,
		`json.stringify({a: [1, 2]})`,
	} {
		if err := Check(DefaultBrand, "p.tie", src); err != nil {
			t.Errorf("%s\n  -> %v", src, err)
		}
	}
}
