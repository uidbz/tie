package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uidbz/tie/runscript"
)

func TestScriptFileDispatch(t *testing.T) {
	cases := []struct {
		args []string
		path string
		rest []string
		ok   bool
	}{
		{[]string{"tie-run", "run.tie"}, "run.tie", []string{}, true},
		{[]string{"tie-run", "x/run.tie", "--flag", "v"}, "x/run.tie", []string{"--flag", "v"}, true},
		{[]string{"tie-run", "status", "run.tie"}, "", nil, false},
		{[]string{"tie-run", "--debug", "run.tie"}, "", nil, false},
		{[]string{"tie-run"}, "", nil, false},
		{[]string{"tie-run", "run.risor"}, "", nil, false},
	}
	for _, c := range cases {
		path, rest, ok := scriptFile(c.args)
		if ok != c.ok || path != c.path || strings.Join(rest, "|") != strings.Join(c.rest, "|") {
			t.Errorf("scriptFile(%v) = %q %v %v, want %q %v %v", c.args, path, rest, ok, c.path, c.rest, c.ok)
		}
	}
}

func TestNewScriptWritesACompilableStarter(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "demo")
	root := newRootCommand()
	if err := root.Run(context.Background(), []string{"tie-run", "new-script", "app:latest", file, "--runner", "https://r.example"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(file + ".tie")
	if err != nil {
		t.Fatalf("starter not written with the extension added: %v", err)
	}
	if err := runscript.Check(runscript.DefaultBrand, "demo.tie", string(b)); err != nil {
		t.Fatalf("starter does not compile: %v\n%s", err, b)
	}
	if !strings.Contains(string(b), `runner: "https://r.example"`) || !strings.Contains(string(b), `"app:latest"`) {
		t.Errorf("starter = %s", b)
	}
	// An existing file is not overwritten without --force.
	if err := newRootCommand().Run(context.Background(), []string{"tie-run", "new-script", "app:latest", file}); err == nil {
		t.Error("overwrote an existing file")
	}
	if err := newRootCommand().Run(context.Background(), []string{"tie-run", "new-script", "app:latest", file, "--force"}); err != nil {
		t.Errorf("--force: %v", err)
	}
}

func TestNewScriptNeedsAnImage(t *testing.T) {
	if err := newRootCommand().Run(context.Background(), []string{"tie-run", "new-script"}); err == nil {
		t.Error("an image is required")
	}
}
