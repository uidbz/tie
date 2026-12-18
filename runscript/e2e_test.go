package runscript

// End-to-end tests: a script runs through RunSource against one httptest
// server that plays both roles a script needs, the runner (/api/filehost,
// /api/run, /api/status/) and the content-addressed filehost (PUT /upload/,
// GET /{hash}), so the real client paths are driven, not stubs.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/runner/api"
)

type fakeStack struct {
	mu    sync.Mutex
	blobs map[string][]byte
	runs  int
	// runReply answers POST /api/run; statusReply answers GET /api/status/.
	runReply    api.JobStatus
	statusReply api.JobStatus
}

func newFakeStack(t *testing.T) (*fakeStack, string) {
	t.Helper()
	f := &fakeStack{blobs: map[string][]byte{}}
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/filehost", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.DeployResponse{Message: srvURL, Store: "e2estore"})
	})
	mux.HandleFunc("POST /api/run", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.runs++
		reply := f.runReply
		f.mu.Unlock()
		json.NewEncoder(w).Encode(reply)
	})
	mux.HandleFunc("GET /api/status/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		reply := f.statusReply
		f.mu.Unlock()
		json.NewEncoder(w).Encode(reply)
	})
	mux.HandleFunc("PUT /upload/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		addr, err := metadata.HashReader(bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		f.blobs[addr] = body
		f.mu.Unlock()
		io.WriteString(w, addr)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		hash := strings.TrimPrefix(r.URL.Path, "/")
		f.mu.Lock()
		body, ok := f.blobs[hash]
		f.mu.Unlock()
		if !ok {
			http.Error(w, "no such blob", http.StatusNotFound)
			return
		}
		w.Write(body)
	})
	srv := httptest.NewServer(mux)
	srvURL = srv.URL
	t.Cleanup(srv.Close)
	return f, srv.URL
}

const doneHash = "0000000000000000000000000000000000000000000000000000000000000e2e"

func (f *fakeStack) succeed(log string) {
	f.runReply = api.JobStatus{JobID: "j1"}
	f.statusReply = api.JobStatus{JobID: "j1", Status: "done", Done: true, Percent: 100, OutputHash: doneHash, Log: log}
}

func (f *fakeStack) counts() (runs, blobs int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs, len(f.blobs)
}

// inputDir makes a small input directory and returns its path in script form.
func inputDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "input")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello e2e"), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(dir)
}

func runScript(t *testing.T, script string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("TIE_RUNNER", "")
	var out, errb bytes.Buffer
	code = RunSource(context.Background(), DefaultBrand, "e2e.tie", script, args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestE2ECleanScriptExitsZero(t *testing.T) {
	f, url := newFakeStack(t)
	f.succeed("Pulling from x\n#!TIE progress 5\nhello from the app\n")
	code, stdout, stderr := runScript(t, fmt.Sprintf(`
const lab = tie.with({runner: %q});
const run = lab.upload(%q).runCPU("add5:latest", {n: 42, name: "x"});
const _ = print("OUT:", run.appOutput());
run.hash()
`, url, inputDir(t)))
	if code != 0 {
		t.Fatalf("code=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "hello from the app") || strings.Contains(stdout, "#!TIE") || strings.Contains(stdout, "Pulling from") {
		t.Errorf("appOutput not filtered: %q", stdout)
	}
	if !strings.Contains(stdout, doneHash) {
		t.Errorf("final value (the hash) not printed: %q", stdout)
	}
	runs, blobs := f.counts()
	if runs != 1 || blobs < 2 {
		t.Errorf("runs=%d blobs=%d", runs, blobs)
	}
}

func TestE2EChainRunsOnOutput(t *testing.T) {
	f, url := newFakeStack(t)
	f.succeed("")
	code, _, stderr := runScript(t, fmt.Sprintf(`
const lab = tie.with({runner: %q});
const a = lab.upload(%q).runCPU("one:latest", {});
const b = a.runCPU("two:latest", {});
b.jobID()
`, url, inputDir(t)))
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr)
	}
	if runs, _ := f.counts(); runs != 2 {
		t.Errorf("runs = %d, want 2", runs)
	}
}

func TestE2EFailedRunRaisesWithJobMessage(t *testing.T) {
	f, url := newFakeStack(t)
	f.runReply = api.JobStatus{JobID: "j1", ErrorMsg: "image exploded"}
	f.statusReply = api.JobStatus{JobID: "j1", Status: "failed", Done: true, ErrorMsg: "image exploded"}
	code, stdout, stderr := runScript(t, fmt.Sprintf(`
const lab = tie.with({runner: %q});
const run = lab.upload(%q).runCPU("add5:latest", {});
const _ = print("NOT-REACHED");
run
`, url, inputDir(t)))
	if code != 1 || strings.Contains(stdout, "NOT-REACHED") {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if !strings.Contains(stderr, "image exploded") {
		t.Errorf("stderr should carry the job's message: %q", stderr)
	}
}

func TestE2EFailedUploadStopsChain(t *testing.T) {
	f, url := newFakeStack(t)
	f.succeed("")
	code, stdout, stderr := runScript(t, fmt.Sprintf(`
const lab = tie.with({runner: %q});
const run = lab.upload("/definitely/not/here").runCPU("add5:latest", {});
const _ = print("NOT-REACHED");
run
`, url))
	if code != 1 || strings.Contains(stdout, "NOT-REACHED") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if runs, _ := f.counts(); runs != 0 {
		t.Errorf("a failed upload submitted %d jobs", runs)
	}
}

func TestE2ETryRecoversButExitIsOne(t *testing.T) {
	f, url := newFakeStack(t)
	f.succeed("")
	code, stdout, stderr := runScript(t, fmt.Sprintf(`
const lab = tie.with({runner: %q});
const r = try { lab.upload("/definitely/not/here").hash() } catch (e) { "recovered" };
const _ = print(r);
const ok = lab.upload(%q).runCPU("add5:latest", {});
ok.jobID()
`, url, inputDir(t)))
	if code != 1 {
		t.Fatalf("code = %d, want 1 (a recovered failure is still a failure)", code)
	}
	if !strings.Contains(stdout, "recovered") || !strings.Contains(stdout, "j1") {
		t.Errorf("script must keep going after catch: %q", stdout)
	}
	if !strings.Contains(stderr, "recovered with try") {
		t.Errorf("stderr = %q", stderr)
	}
	if runs, _ := f.counts(); runs != 1 {
		t.Errorf("runs = %d", runs)
	}
}

func TestE2EArgsPassThrough(t *testing.T) {
	code, stdout, stderr := runScript(t, `
const _ = print(tie.args());
len(tie.args())
`, "--flag", "value")
	if code != 0 || !strings.Contains(stdout, `["--flag","value"]`) || !strings.Contains(stdout, "2") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestE2ECancelStopsARunningJob(t *testing.T) {
	f, url := newFakeStack(t)
	f.runReply = api.JobStatus{JobID: "j1"}
	f.statusReply = api.JobStatus{JobID: "j1", Status: "running", Percent: 10} // never finishes
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	t.Setenv("TIE_RUNNER", "")
	var out, errb bytes.Buffer
	start := time.Now()
	code := RunSource(ctx, DefaultBrand, "e2e.tie", fmt.Sprintf(`
tie.with({runner: %q}).upload(%q).runCPU("slow:latest", {})
`, url, inputDir(t)), nil, &out, &errb)
	if code != 1 {
		t.Fatalf("code = %d, stderr=%q", code, errb.String())
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("cancel took %v", d)
	}
}

func TestE2EAppUploadedAndInjected(t *testing.T) {
	f, url := newFakeStack(t)
	f.succeed("")
	app := filepath.ToSlash(filepath.Join(t.TempDir(), "app"))
	os.MkdirAll(app, 0o755)
	os.WriteFile(filepath.Join(app, "start.py"), []byte("print(1)"), 0o644)
	code, stdout, stderr := runScript(t, fmt.Sprintf(`
const lab = tie.with({runner: %q, app: %q});
lab.upload(%q).runCPU("add5:latest", {}).jobID()
`, url, app, inputDir(t)))
	if code != 0 || !strings.Contains(stdout, "Uploading App... Done!") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
