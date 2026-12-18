package runscript

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/uidbz/fynerisor/core3"
)

// RunFile runs the script file at path under brand b and returns the process
// exit code: 0 on success; 1 for an unreadable file, a compile error, a run
// error, or any step that failed (even one the script recovered from).
// args are the command-line arguments after the script name.
func RunFile(ctx context.Context, b Brand, path string, args []string) int {
	src, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return RunSource(ctx, b, path, string(src), args, os.Stdout, os.Stderr)
}

// RunSource is RunFile for a script already in memory, with explicit output
// streams. name appears in diagnostics.
func RunSource(ctx context.Context, b Brand, name, src string, args []string, stdout, stderr io.Writer) int {
	b.apply()
	rt, err := newRuntime(b, stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	prog, err := rt.Compile(src, name)
	if err != nil {
		fmt.Fprint(stderr, core3.Pretty(err))
		return 1
	}
	s := &session{brand: b, args: args, headless: true, stdout: stdout, stderr: stderr}
	out, err := prog.Run(ctx, map[string]any{b.globalName(): newClient(s)})
	if err != nil {
		fmt.Fprint(stderr, core3.Pretty(err))
		return 1
	}
	if shouldPrint(out) {
		fmt.Fprintln(stdout, core3.Format(out))
	}
	if s.failed.Load() {
		fmt.Fprintln(stderr, "note: a step failed earlier in the script (recovered with try); exiting 1")
		return 1
	}
	return 0
}

// Check compiles src under brand b without running it; any mistake the
// checker finds is returned.
func Check(b Brand, name, src string) error {
	rt, err := newRuntime(b, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	_, err = rt.Compile(src, name)
	return err
}

func newRuntime(b Brand, stdout, stderr io.Writer) (*core3.Runtime, error) {
	return core3.New(core3.WithStdout(stdout), core3.WithStderr(stderr), core3.WithDecls(Decls(b)...))
}

// shouldPrint reports whether a script's final value is worth printing: not
// null and not a handle (a chain that ends in a step returns its handle).
func shouldPrint(v any) bool {
	if v == nil {
		return false
	}
	_, isHandle := v.(interface{ OpaqueType() string })
	return !isHandle
}
