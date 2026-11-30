package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/images"
)

// GET /api/logs/{jobid} serves the complete container log — the file beside the
// store that the job record points at instead of holding (see runner/joblog).
// These tests pin who may read it, what happens when there is no file, and that
// Range works, because a follower's whole economy is asking for the bytes it
// does not have yet.

func TestJobLogEndpoint(t *testing.T) {
	h := newHarness(t, harnessCfg{images: []images.Image{{Name: "tool:v2", DeployKey: "k"}}})

	rec := h.do(http.MethodPost, "/api/run", jobReqJSON("tool:v2"), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("run: %d %s", rec.Code, rec.Body.String())
	}
	var created api.JobStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	h.waitFor(created.JobID, func(j *api.JobStatus) bool { return j.Done })

	// A job whose log stayed in the record has no file to serve, and 404 says
	// so without pretending the job is gone.
	if rec := h.do(http.MethodGet, "/api/logs/"+created.JobID, "", "tie", "k"); rec.Code != http.StatusNotFound {
		t.Errorf("log endpoint for a job with no log file: %d, want 404", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/api/logs/"+"no-such-job", "", "tie", "k"); rec.Code != http.StatusNotFound {
		t.Errorf("log endpoint for an unknown job: %d, want 404", rec.Code)
	}

	path := h.st.JobLogPath(created.JobID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const whole = "first chunk\nsecond chunk\nthird chunk\n"
	if err := os.WriteFile(path, []byte(whole), 0o644); err != nil {
		t.Fatal(err)
	}

	// Authorization comes before the file: the complete log holds more than
	// the bounded copy /api/status already returns, so it needs the job
	// image's DeployKey, as cancel does.
	if rec := h.do(http.MethodGet, "/api/logs/"+created.JobID, "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("log without auth: %d, want 401", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/api/logs/"+created.JobID, "", "tie", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("log with the wrong DeployKey: %d, want 401", rec.Code)
	}

	rec = h.do(http.MethodGet, "/api/logs/"+created.JobID, "", "tie", "k")
	if rec.Code != http.StatusOK {
		t.Fatalf("log fetch: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != whole {
		t.Errorf("log body is %d bytes, want the whole file", rec.Body.Len())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}

	// A follower asks for what it has not seen yet.
	rec = doWithHeader(h, http.MethodGet, "/api/logs/"+created.JobID, http.Header{
		"Range": []string{"bytes=12-"},
	}, "tie", "k")
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("ranged fetch: %d, want 206 (%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != whole[12:] {
		t.Errorf("ranged body = %q, want %q", got, whole[12:])
	}
	if cr := rec.Header().Get("Content-Range"); cr == "" {
		t.Error("ranged reply carries no Content-Range")
	}

	// An offset past the end (the file was replaced or reaped under a
	// follower) is the signal to start over, not a silent empty body.
	rec = doWithHeader(h, http.MethodGet, "/api/logs/"+created.JobID, http.Header{
		"Range": []string{"bytes=9999-"},
	}, "tie", "k")
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("offset past the end: %d, want 416", rec.Code)
	}
}

// doWithHeader is the harness's do() with extra request headers, needed for
// Range.
func doWithHeader(h *harness, method, path string, hdr http.Header, user, pass string) *httptest.ResponseRecorder {
	h.t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.RequestURI = req.URL.RequestURI()
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	return rec
}
