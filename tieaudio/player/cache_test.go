package player

import (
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

// TestOpenAudioCachedHit verifies that when the cache hook returns an existing
// local file, the player opens that file directly and never touches the URL.
func TestOpenAudioCachedHit(t *testing.T) {
	cached := copyTestdata(t, t.TempDir(), "sine_vorbis.ogg")
	called := false
	cachePath := func(url string) (string, error) {
		called = true
		if url != "http://example.invalid/track" {
			t.Errorf("cachePath called with %q", url)
		}
		return cached, nil
	}
	d, err := openAudioCached(cachePath, "http://example.invalid/track")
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

// TestOpenAudioCachedMissFallsBack verifies that an empty cache result falls
// back to downloading the URL to a temp file.
func TestOpenAudioCachedMissFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join("testdata", "sine_vorbis.ogg"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "audio/ogg")
		w.Write(data)
	}))
	defer srv.Close()

	d, err := openAudioCached(func(url string) (string, error) { return "", nil }, srv.URL+"/track.ogg")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0 (downloaded on miss)", d.SampleRate())
	}
}

// TestOpenAudioCachedStalePathFallsBack verifies that a cache path that no
// longer opens (evicted or removed) falls back to a fresh download rather
// than failing the track.
func TestOpenAudioCachedStalePathFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join("testdata", "sine_vorbis.ogg"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "audio/ogg")
		w.Write(data)
	}))
	defer srv.Close()

	stale := filepath.Join(t.TempDir(), "gone.ogg") // never created
	d, err := openAudioCached(func(url string) (string, error) { return stale, nil }, srv.URL+"/track.ogg")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0 (re-downloaded past a stale cache path)", d.SampleRate())
	}
}

// TestOpenAudioCachedNonURLPassthrough verifies that local paths bypass the
// cache hook entirely.
func TestOpenAudioCachedNonURLPassthrough(t *testing.T) {
	local := copyTestdata(t, t.TempDir(), "sine_vorbis.ogg")
	cachePath := func(url string) (string, error) {
		t.Errorf("cachePath called for non-URL %q", url)
		return "", nil
	}
	d, err := openAudioCached(cachePath, local)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.SampleRate() <= 0 {
		t.Errorf("SampleRate = %d, want > 0", d.SampleRate())
	}
}