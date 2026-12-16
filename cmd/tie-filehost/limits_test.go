package main

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/metadata"
)

// newLimitedHost is newTestServer with the production request ceilings in
// front of the routes, so the middleware and the handlers' error mapping are
// exercised together rather than separately.
func newLimitedHost(t *testing.T, maxConcurrent int, maxBodyBytes int64) *testHost {
	t.Helper()
	dir := t.TempDir()
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: []BlobPathConfig{{Name: "default", Path: dir}}}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.routes(mux, auth.NewStore(nil, auth.RoleWrite))
	hs := httptest.NewServer(limitMiddleware(mux, maxConcurrent, maxBodyBytes))
	t.Cleanup(hs.Close)
	return &testHost{s: srv, hs: hs, st: srv.storeByName("default")}
}

// storedBlobs lists the content-addressed blobs actually on disk in a store,
// ignoring the store's own bookkeeping files.
func storedBlobs(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && metadata.IsHexHash(d.Name()) {
			found = append(found, d.Name())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

// TestDeclaredBodyOverCapNeverReachesTheHandler covers the cheap path: a
// client that announces more than the ceiling is refused before a byte is
// read, and answers 413 rather than 500.
func TestDeclaredBodyOverCapNeverReachesTheHandler(t *testing.T) {
	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	h := httptest.NewServer(limitMiddleware(next, 8, 1024))
	defer h.Close()

	req, err := http.NewRequest(http.MethodPut, h.URL+"/upload", bytes.NewReader(bytes.Repeat([]byte("x"), 2048)))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req) // Content-Length: 2048
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("declared 2048 vs cap 1024: got %d, want 413", resp.StatusCode)
	}
	if reached {
		t.Error("over-cap request reached the handler; the Content-Length guard must refuse it first")
	}
}

// TestChunkedBodyOverCapAnswers413 covers the path that cannot be caught up
// front: a chunked body with no declared length. MaxBytesReader trips mid-copy,
// putBlob returns *http.MaxBytesError, and the upload handler must map it to
// 413 instead of falling through to the generic "Error saving file on server"
// 500 — and must store nothing.
func TestChunkedBodyOverCapAnswers413(t *testing.T) {
	h := newLimitedHost(t, 8, 1024)

	req, err := http.NewRequest(http.MethodPut, h.hs.URL+"/upload", bytes.NewReader(bytes.Repeat([]byte("x"), 4096)))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1 // chunked: nothing to check up front
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("chunked 4096 vs cap 1024: got %d, want 413", resp.StatusCode)
	}
	if got := storedBlobs(t, h.st.primaryPath()); len(got) != 0 {
		t.Errorf("over-cap upload stored %v; nothing must be committed", got)
	}
}

// TestUnderCapUploadStillSucceeds is the guard against the 413 mapping
// swallowing legitimate uploads, including one that lands exactly on the cap.
func TestUnderCapUploadStillSucceeds(t *testing.T) {
	h := newLimitedHost(t, 8, 1024)

	req, err := http.NewRequest(http.MethodPut, h.hs.URL+"/upload", bytes.NewReader(bytes.Repeat([]byte("y"), 1024)))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload exactly at the cap: got %d, want 200", resp.StatusCode)
	}
	if got := storedBlobs(t, h.st.primaryPath()); len(got) != 1 {
		t.Errorf("stored %v, want the one blob", got)
	}
}

// TestLimitMiddlewareOverflowAndRelease pins the semaphore: maxConcurrent
// in-flight requests are served, the next one is refused 503 without queueing,
// and the slot comes back when a request finishes.
func TestLimitMiddlewareOverflowAndRelease(t *testing.T) {
	const maxInFlight = 2
	entered := make(chan struct{}, maxInFlight)
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
	h := httptest.NewServer(limitMiddleware(next, maxInFlight, 0))
	defer h.Close()

	var wg sync.WaitGroup
	for i := 0; i < maxInFlight; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(h.URL + "/")
			if err != nil {
				t.Errorf("in-flight request: %v", err)
				return
			}
			resp.Body.Close()
		}()
	}
	// Both slots are occupied only once both handlers have actually entered.
	for i := 0; i < maxInFlight; i++ {
		<-entered
	}

	resp, err := http.Get(h.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("request over the cap: got %d, want 503", resp.StatusCode)
	}

	close(release)
	wg.Wait()

	resp, err = http.Get(h.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("after the slots freed: got %d, want 200", resp.StatusCode)
	}
}
