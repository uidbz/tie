package runscript

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/uidbz/tie/io/compose"
)

func runOffline(t *testing.T, src string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("TIE_RUNNER", "")
	var out, errb bytes.Buffer
	code = RunSource(context.Background(), DefaultBrand, "t.tie", src, nil, &out, &errb)
	return code, out.String(), errb.String()
}

func testClient() *Client {
	return newClient(&session{brand: DefaultBrand, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}})
}

func TestTreeCopyOnWrite(t *testing.T) {
	c := testClient()
	base := c.Tree("h1")
	x, err := base.File("x")
	if err != nil {
		t.Fatal(err)
	}
	y, err := base.File("y")
	if err != nil {
		t.Fatal(err)
	}
	if len(base.sources[0].Paths) != 0 {
		t.Errorf("base mutated: %v", base.sources[0].Paths)
	}
	if got := x.sources[0].Paths; len(got) != 1 || got[0] != "x" {
		t.Errorf("x = %v", got)
	}
	if got := y.sources[0].Paths; len(got) != 1 || got[0] != "y" {
		t.Errorf("y = %v", got)
	}
}

func TestTreeMergeDoesNotAlias(t *testing.T) {
	c := testClient()
	a, _ := c.Tree("a").File("1")
	m1, err := a.Merge([]any{c.Tree("b")})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := a.Merge([]any{c.Tree("c")})
	if err != nil {
		t.Fatal(err)
	}
	if m1.sources[1].Hash != "b" || m2.sources[1].Hash != "c" || len(a.sources) != 1 {
		t.Errorf("m1=%+v m2=%+v a=%+v", m1.sources, m2.sources, a.sources)
	}
	if _, err := a.Merge([]any{"not a tree"}); err == nil || !strings.Contains(err.Error(), "not a tree") {
		t.Errorf("err = %v", err)
	}
}

func TestTreeBuilderErrors(t *testing.T) {
	c := testClient()
	g, _ := c.Tree("h").Glob("*.x")
	if _, err := g.Glob("*.y"); err == nil {
		t.Error("second glob must fail")
	}
	if _, err := g.As("n"); err == nil {
		t.Error("as on a glob must fail")
	}
	if _, err := c.Tree("h").As("n"); err == nil {
		t.Error("as with no file must fail")
	}
	if _, err := newTree(c, nil).File("x"); err == nil || !strings.Contains(err.Error(), "tie.from") {
		t.Errorf("no source: %v", err)
	}
	if !c.s.failed.Load() {
		t.Error("builder failures are sticky")
	}
}

func TestTreeOptionalMarksAll(t *testing.T) {
	c := testClient()
	a, _ := c.Tree("a").File("x")
	m, _ := a.Merge([]any{c.From("s")})
	o, err := m.Optional()
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range o.sources {
		if !s.Optional {
			t.Errorf("source %d not optional", i)
		}
	}
	if m.sources[0].Optional {
		t.Error("optional mutated the receiver")
	}
	if _, ok := any(o.sources[0]).(compose.Spec); !ok {
		t.Error("spec type")
	}
}

func TestTreeScriptBuilds(t *testing.T) {
	code, out, errb := runOffline(t, `
const base = tie.from("align");
const picked = base.file("a.txt").as("first.txt");
const more = tie.tree("0123").glob("*.tsv").optional();
const merged = picked.merge([more, tie.from("other").files(["x", "y"])]);
const _ = print(tie.has("align"));
merged
`)
	if code != 0 || out != "false\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
}

func TestTreeScriptBuilderErrorRaises(t *testing.T) {
	code, _, errb := runOffline(t, "tie.tree(\"h\").glob(\"*.a\").glob(\"*.b\")")
	if code != 1 || !strings.Contains(errb, "already has glob") {
		t.Fatalf("code=%d err=%q", code, errb)
	}
}

func TestSeedHashRecordsStep(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	code, out, errb := runOffline(t, `
const _ = tie.seed("s", "`+hash+`");
tie.has("s")
`)
	if code != 0 || out != "true\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
}
