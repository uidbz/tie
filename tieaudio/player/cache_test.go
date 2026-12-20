package player

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func copyTestdata(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, name)
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

// serveTestdata is an httptest server that returns a testdata file for any
// request, with the given content type.
func serveTestdata(t *testing.T, name, contentType string) *httptest.Server {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Write(data)
	}))
}

// passthroughStream is a CacheStream that hands the body back unchanged — the
// simplest valid implementation, for exercising the streaming open path.
func passthroughStream(url string, body io.Reader, contentType string) (io.ReadCloser, error) {
	if rc, ok := body.(io.ReadCloser); ok {
		return rc, nil
	}
	return io.NopCloser(body), nil
}

func TestOpenAudioCachedHit(t *testing.T) {
	cached := copyTestdata(t, t.TempDir(), "sine_vorbis.ogg")
	called := false
	cachePath := func(url string, prime bool) (string, error) {
		called = true
		if url != "http://example.invalid/track" {
			t.Errorf("cachePath called with %q", url)
		}
		return cached, nil
	}
	d, err := openAudioCached(cachePath, nil, "http://example.invalid/track", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !called {
		t.Error("cachePath was not called")
	}
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0 (opened from cache)", d.SampleRate())
	}
}

func TestOpenAudioCachedMissFallsBack(t *testing.T) {
	srv := serveTestdata(t, "sine_vorbis.ogg", "audio/ogg")
	defer srv.Close()

	// No CacheStream: a miss falls back to the temp-file download.
	d, err := openAudioCached(func(url string, prime bool) (string, error) { return "", nil }, nil, srv.URL+"/track.ogg", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0 (downloaded on miss)", d.SampleRate())
	}
}

func TestOpenAudioCachedStalePathFallsBack(t *testing.T) {
	srv := serveTestdata(t, "sine_vorbis.ogg", "audio/ogg")
	defer srv.Close()

	stale := filepath.Join(t.TempDir(), "gone.ogg") // never created
	d, err := openAudioCached(func(url string, prime bool) (string, error) { return stale, nil }, nil, srv.URL+"/track.ogg", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0 (re-downloaded past a stale cache path)", d.SampleRate())
	}
}

func TestOpenAudioCachedNonURLPassthrough(t *testing.T) {
	local := copyTestdata(t, t.TempDir(), "sine_vorbis.ogg")
	cachePath := func(url string, prime bool) (string, error) {
		t.Errorf("cachePath called for non-URL %q", url)
		return "", nil
	}
	d, err := openAudioCached(cachePath, nil, local, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0", d.SampleRate())
	}
}

func TestOpenAudioCachedStream(t *testing.T) {
	srv := serveTestdata(t, "sine_vorbis.ogg", "audio/ogg")
	defer srv.Close()

	streamed := false
	cacheStream := func(url string, body io.Reader, contentType string) (io.ReadCloser, error) {
		streamed = true
		if contentType != "audio/ogg" {
			t.Errorf("contentType = %q, want audio/ogg", contentType)
		}
		return passthroughStream(url, body, contentType)
	}
	// A prime=false miss with a CacheStream set streams instead of downloading.
	d, err := openAudioCached(func(url string, prime bool) (string, error) { return "", nil }, cacheStream, srv.URL+"/track.ogg", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !streamed {
		t.Error("CacheStream was not called on a miss")
	}
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0 (streamed)", d.SampleRate())
	}
	// The streamed decoder produces audio: this is the point of streaming —
	// sound starts from the live body, not after a whole-file download.
	buf := make([]float32, 256)
	n, rerr := d.ReadSamples(buf)
	if rerr != nil && rerr != io.EOF {
		t.Fatalf("ReadSamples from the stream: %v", rerr)
	}
	if n == 0 {
		t.Error("ReadSamples returned no samples from the streamed track")
	}
}

func TestOpenAudioCachedPrimeMissDoesNotStream(t *testing.T) {
	srv := serveTestdata(t, "sine_vorbis.ogg", "audio/ogg")
	defer srv.Close()

	streamed := false
	cacheStream := func(url string, body io.Reader, contentType string) (io.ReadCloser, error) {
		streamed = true
		return passthroughStream(url, body, contentType)
	}
	// prime=true (pre-fetch) with a "" result falls back to the download, not
	// the stream — the pre-fetch wants the whole blob, ready to play.
	d, err := openAudioCached(func(url string, prime bool) (string, error) { return "", nil }, cacheStream, srv.URL+"/track.ogg", true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if streamed {
		t.Error("CacheStream was called for a prime=true miss; expected the download fallback")
	}
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0", d.SampleRate())
	}
}
func TestIsBuffering(t *testing.T) {
	// A playing player with nothing buffered is buffering: the ring is empty,
	// so no sound has started even though the transport reports playing. This
	// is the state the loading indicator exists for.
	p, err := NewPlayerWithOptions(nil, PlayerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !p.IsPlaying() {
		t.Fatal("expected the player to be playing")
	}
	if !p.IsBuffering() {
		t.Error("IsBuffering = false for a playing player with an empty ring; want true")
	}

	// Stopped and paused are not buffering, whatever the ring holds.
	p.Stop()
	if p.IsBuffering() {
		t.Error("IsBuffering = true while stopped")
	}
	p.Play()
	p.Pause()
	if p.IsBuffering() {
		t.Error("IsBuffering = true while paused")
	}
}
