package main

// Tests for the filehost credentials the runner's deploy downloads carry.
//
// A filehost configured with AnonymousAccess = "none" answers an anonymous GET
// with 401, so a locked-down store cannot serve deploys until the runner
// authenticates. An operator who leaves the keys empty must get exactly the
// behaviour that existed before these keys did: an anonymous download, which
// is what an open read policy expects.

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/runner/deploy"

	"github.com/uidbz/conf"
)

// gatedBlobServer is a filehost that answers only with credentials: 401 for
// anything else, the blob for the configured pair. It returns the server and
// the content address of the blob it serves.
func gatedBlobServer(t *testing.T, user, pass string) (*httptest.Server, string) {
	t.Helper()
	content := "deploy payload " + strings.Repeat("x", 128)
	hash, err := metadata.HashReader(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="tie"`)
			http.Error(w, "credentials required", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	return srv, hash
}

// TestFilehostClientWithoutCredentials pins the default: no username means no
// client, so getlib falls back to http.DefaultClient and the download is
// anonymous exactly as it was before the keys existed.
func TestFilehostClientWithoutCredentials(t *testing.T) {
	withScratchConfig(t)
	config.Filehost = "http://fh:1162"
	config.FilehostPassword = "orphan" // a password without a username is not a profile

	if c := filehostClient(); c != nil {
		t.Errorf("filehostClient() = %v, want nil for an empty username", c)
	}
}

// TestDownloadProjectWithCredentials is the point of the change: a deploy
// against a filehost that refuses anonymous reads succeeds when the operator
// configured an account.
func TestDownloadProjectWithCredentials(t *testing.T) {
	withScratchConfig(t)
	t.Setenv("TMPDIR", t.TempDir()) // DownloadProject keys its cache under os.TempDir()
	srv, hash := gatedBlobServer(t, "tie", "s3cret")

	config.Filehost = srv.URL
	config.FilehostUsername = "tie"
	config.FilehostPassword = "s3cret"

	b := &deploy.Builder{Filehost: filehostAccess, Client: filehostClient()}
	got, err := b.DownloadProject(hash)
	if err != nil {
		t.Fatalf("DownloadProject against a credentialed filehost: %v", err)
	}
	body, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), "deploy payload ") {
		t.Errorf("downloaded %q, want the blob", body)
	}
}

// TestDownloadProjectWithoutCredentialsIsRejected shows the gate is real: the
// same filehost, the same hash, no configured account — the download fails.
// Without this the first test could pass against a server that never checked.
func TestDownloadProjectWithoutCredentialsIsRejected(t *testing.T) {
	withScratchConfig(t)
	t.Setenv("TMPDIR", t.TempDir())
	srv, hash := gatedBlobServer(t, "tie", "s3cret")

	config.Filehost = srv.URL

	b := &deploy.Builder{Filehost: filehostAccess, Client: filehostClient()}
	if _, err := b.DownloadProject(hash); err == nil {
		t.Error("DownloadProject succeeded against a filehost that requires credentials")
	}
}

// TestFilehostCredentialRoundTrip is the operator-facing contract: the keys
// survive a save and a reload, because a credential that silently disappears
// on restart turns every deploy into a 401.
func TestFilehostCredentialRoundTrip(t *testing.T) {
	withScratchConfig(t)

	src := defaultServerConfig()
	src.FilehostUsername = "tie"
	src.FilehostPassword = "s3cret"
	if err := src.Save(); err != nil {
		t.Fatal(err)
	}

	fresh := defaultServerConfig()
	if _, err := conf.LoadFromCurrentDir(configFileName, &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.FilehostUsername != "tie" || fresh.FilehostPassword != "s3cret" {
		t.Errorf("credentials lost across a reload: %q / %q", fresh.FilehostUsername, fresh.FilehostPassword)
	}
}
