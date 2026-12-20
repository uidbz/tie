package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uidbz/tie/client"
	"github.com/uidbz/tie/metadata"
)

// TestErrorPrefixNamesTheCommand: failures used to read `tie: Add Error: …` —
// which command, and why say "Error" twice? main now prefixes the command the
// operator ran (§6.8).
func TestErrorPrefixNamesTheCommand(t *testing.T) {
	root := newRootCommand(newTestApp(t))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"tie"}, "tie:"},
		{[]string{"tie", "--help"}, "tie:"},
		{[]string{"tie", "get", "k1"}, "tie get:"},
		{[]string{"tie", "-C", "other.toml", "tag", "files", "jazz"}, "tie tag files:"},
		{[]string{"tie", "--format", "json", "del", "k1", "--all"}, "tie del:"},
		{[]string{"tie", "verify", "--check-blobs"}, "tie verify:"},
		{[]string{"tie", "repair", "plan"}, "tie repair plan:"},
		// a local flag is not a command, and a value is not either
		{[]string{"tie", "get", "-c", "Other", "k"}, "tie get:"},
		{[]string{"tie", "-c", "Other", "tag", "del", "jazz"}, "tie tag del:"},
	} {
		if got := errorPrefix(root, tc.args); got != tc.want {
			t.Errorf("%v -> %q, want %q", tc.args, got, tc.want)
		}
	}
}

// TestUsageErrorsArePlainAndExitTwo: a wrong argument list is a usage error (2),
// and its message is a sentence, not "Need 1 arg: tag" or "Tag add Error: …".
func TestUsageErrorsArePlainAndExitTwo(t *testing.T) {
	a := newTestApp(t)
	for _, args := range [][]string{
		{"tag", "files"},
		{"tag", "add"},
		{"tag", "rename", "one"},
		{"add", "k", "v"},
		{"upload"},
		{"versions", "list"},
	} {
		_, _, code, runErr := runTie(t, a, "", args...)
		if code != exitUsage {
			t.Errorf("`tie %s` exited %d, want %d", strings.Join(args, " "), code, exitUsage)
		}
		if runErr == nil {
			t.Errorf("`tie %s` reported no error", strings.Join(args, " "))
			continue
		}
		msg := runErr.Error()
		if strings.Contains(msg, "Error") {
			t.Errorf("`tie %s` still says Error twice: %q", strings.Join(args, " "), msg)
		}
		if r := msg[0]; r >= 'A' && r <= 'Z' {
			t.Errorf("`tie %s` message is capitalised: %q", strings.Join(args, " "), msg)
		}
	}
}

// TestOperationalErrorsArePlain: a server failure reads as what failed, in lower
// case, and exits 4 (§6.5, §6.8).
func TestOperationalErrorsArePlain(t *testing.T) {
	cfg := client.Config{
		TripleStoreURL: "http://127.0.0.1:1",
		Namespace:      "testing",
		Collection:     "testing",
	}
	a := &app{config: cfg, tie: client.NewTieClientFor(cfg, "")}
	_, _, code, runErr := runTie(t, a, "", "verify")
	if code != exitOperational {
		t.Fatalf("verify against a dead store exited %d, want %d", code, exitOperational)
	}
	msg := runErr.Error()
	if strings.Contains(msg, "Error:") {
		t.Errorf("the failure still carries an Error: prefix: %q", msg)
	}
	if r := msg[0]; r >= 'A' && r <= 'Z' {
		t.Errorf("the failure message is capitalised: %q", msg)
	}
}

// TestProgressNeedsATerminal: the bar is for a person watching. On a pipe or in
// cron it is thousands of carriage-return frames, and -q means quiet (§6.8).
func TestProgressNeedsATerminal(t *testing.T) {
	if progressWanted(false, false) {
		t.Error("a bar was drawn on a non-terminal")
	}
	if progressWanted(true, true) {
		t.Error("a bar was drawn under -q")
	}
	if !progressWanted(false, true) {
		t.Error("no bar was drawn on a terminal")
	}
}

// TestUploadOnAPipeHasNoBarFrames: the bar used to render to stderr whatever
// stderr was, filling a cron log with frames.
func TestUploadOnAPipeHasNoBarFrames(t *testing.T) {
	a := newTestApp(t)
	path := filepath.Join(t.TempDir(), "up.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 256*1024), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code, runErr := runTie(t, a, "", "upload", path)
	if code != 0 {
		t.Fatalf("upload exited %d: %v", code, runErr)
	}
	if strings.Contains(stderr, "\r") {
		t.Errorf("the progress bar rendered to a non-terminal stderr:\n%q", stderr)
	}
	if !strings.Contains(stdout, "up.bin") {
		t.Errorf("upload reported no result row:\n%s", stdout)
	}
}

// stubFilehost answers the two requests an upload makes: HEAD /{hash} — does
// the store already hold this content? — and PUT /upload/{hash}. putStatus is
// what the PUT answers, so a test can make the store refuse a write. A 404 from
// the HEAD is what tells the client to upload rather than skip the PUT.
func stubFilehost(t *testing.T, putStatus int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			http.NotFound(w, r)
		case http.MethodPut:
			if putStatus != http.StatusOK {
				http.Error(w, http.StatusText(putStatus), putStatus)
				return
			}
			// A real store answers with the content address it stored under,
			// and putlib validates that against the address the client computed
			// — a stub that invents one fails the upload as a checksum mismatch.
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			h, err := metadata.HashReader(bytes.NewReader(body))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, h)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func writeUploadFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "up.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestUploadReportsARefusedWrite: a filehost that refuses the write — a
// read-only account, a full store — used to produce a row with an empty hash
// beside the filename and exit 0, so a script read a refusal as a result. The
// failure is now reported on stderr and the exit code is non-zero, and the row
// is no longer printed as though something had been stored.
func TestUploadReportsARefusedWrite(t *testing.T) {
	a := newTestApp(t)
	path := writeUploadFixture(t)

	stdout, _, code, runErr := runTie(t, a, "", "upload",
		"--server", stubFilehost(t, http.StatusForbidden), path)

	if code == 0 {
		t.Errorf("a refused upload exited 0; stdout:\n%s", stdout)
	}
	if runErr == nil || !strings.Contains(runErr.Error(), "403") {
		t.Errorf("the failure does not report the refusal: %v", runErr)
	}
	if strings.Contains(stdout, filepath.Base(path)) {
		t.Errorf("a refused upload printed a row for it:\n%s", stdout)
	}
}

// TestUploadReportsAChecksumMismatch: the filehost answers 422 when the body
// does not hash to its content address. That is the other way an item can fail
// while the transport succeeded, and it was silent in the same way.
func TestUploadReportsAChecksumMismatch(t *testing.T) {
	a := newTestApp(t)
	path := writeUploadFixture(t)

	stdout, _, code, runErr := runTie(t, a, "", "upload",
		"--server", stubFilehost(t, http.StatusUnprocessableEntity), path)

	if code == 0 {
		t.Errorf("a checksum mismatch exited 0; stdout:\n%s", stdout)
	}
	if runErr == nil || !strings.Contains(runErr.Error(), "422") {
		t.Errorf("the failure does not report the mismatch: %v", runErr)
	}
	if strings.Contains(stdout, filepath.Base(path)) {
		t.Errorf("a mismatched upload printed a row for it:\n%s", stdout)
	}
}

// TestUploadSucceedsAndPrintsTheHash: the success path is unchanged — exit 0
// and a row carrying the hash the store reported.
func TestUploadSucceedsAndPrintsTheHash(t *testing.T) {
	a := newTestApp(t)
	path := writeUploadFixture(t)

	stdout, _, code, runErr := runTie(t, a, "", "upload",
		"--server", stubFilehost(t, http.StatusOK), path)

	if code != 0 {
		t.Fatalf("upload exited %d: %v", code, runErr)
	}
	if !strings.Contains(stdout, wantHash(t, path)) {
		t.Errorf("stdout does not carry the stored hash:\n%s", stdout)
	}
	if !strings.Contains(stdout, filepath.Base(path)) {
		t.Errorf("stdout does not carry the filename:\n%s", stdout)
	}
}

// wantHash is the content address the client computes for the fixture, which is
// what a well-behaved store answers an upload with.
func wantHash(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h, err := metadata.HashReader(f)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
