package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/io/fhclient"
	"github.com/uidbz/tie/io/synclib"
	"github.com/uidbz/tie/metadata"
)

// syncBlob is one generated blob and its address.
type syncBlob struct {
	body []byte
	hash string
}

func hashesOf(bs []syncBlob) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.hash
	}
	return out
}

// sync_test.go drives synclib.Sync end to end against real filehost handlers,
// the way TestFhclientKeysAndHas drives the fhclient primitives: two
// in-process testHosts stand in for the two sites, so the tests exercise the
// real Keys/Has/upload/retention paths rather than a re-implementation.

// newStoreTestServer is the replication_test.go harness generalized: any set
// of named stores (with per-store DefaultRetention) behind one httptest front.
func newStoreTestServer(t *testing.T, stores ...BlobPathConfig) *testHost {
	t.Helper()
	for i := range stores {
		if stores[i].Path == "" {
			stores[i].Path = t.TempDir()
		}
	}
	srv := &server{}
	if err := srv.initStores(FilehostConfig{BlobPaths: stores}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.routes(mux, auth.NewStore(nil, auth.RoleWrite))
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return &testHost{s: srv, hs: hs, st: srv.storeByName(stores[0].Name)}
}

// makeBlob returns fresh content and its content address.
func makeBlob(t *testing.T, label string) ([]byte, string) {
	t.Helper()
	body := []byte("blob " + label)
	hash, err := metadata.HashReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return body, hash
}

// upload stores body at its own address on url's store, with retention
// ("" = server default), through the real PUT path.
func syncUpload(t *testing.T, url, store, retention string, body []byte, hash string) {
	t.Helper()
	c := fhclient.New(url, nil)
	got, err := c.PutContext(context.Background(), hash, bytes.NewReader(body), int64(len(body)),
		fhclient.PutOptions{Store: store, Retention: retention})
	if err != nil {
		t.Fatalf("upload %s to %s/%s: %v", hash, url, store, err)
	}
	if got != hash {
		t.Fatalf("upload answered %q, want %q", got, hash)
	}
}

// storeKeys pages fhclient.Keys over one store of url.
func storeKeys(t *testing.T, url, store string) []string {
	t.Helper()
	c := fhclient.New(url, nil)
	var got []string
	cursor := ""
	for {
		page, err := c.Keys(context.Background(), store, cursor, 0)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, page.Keys...)
		if page.Next == "" {
			return got
		}
		cursor = page.Next
	}
}

func syncClients(srcURL, dstURL, store string) (*fhclient.Client, *fhclient.Client) {
	src := fhclient.New(srcURL, nil)
	dst := fhclient.New(dstURL, nil)
	src.Store, dst.Store = store, store
	return src, dst
}

// Sync pushes exactly the set difference across Keys pages and Has batches:
// small batch forces several pages and chunks, and the target keeps only the
// blobs the source has.
func TestSyncDiffAcrossPages(t *testing.T) {
	src, dst := newTestServer(t), newTestServer(t)
	var all []syncBlob
	for i := range 7 {
		body, hash := makeBlob(t, fmt.Sprintf("diff-%d", i))
		all = append(all, syncBlob{body, hash})
	}
	slices.SortFunc(all, func(a, b syncBlob) int { return strings.Compare(a.hash, b.hash) })
	for _, b := range all {
		syncUpload(t, src.hs.URL, "", "", b.body, b.hash)
	}
	var wantBytes int64
	for _, b := range all[:3] { // target already holds the three lowest hashes
		syncUpload(t, dst.hs.URL, "", "", b.body, b.hash)
	}
	for _, b := range all[3:] {
		wantBytes += int64(len(b.body))
	}

	s, dstC := syncClients(src.hs.URL, dst.hs.URL, "")
	sum, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{Batch: 2})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Scanned != 7 || sum.Missing != 4 || sum.Pushed != 4 || sum.Bytes != wantBytes {
		t.Fatalf("summary = %+v, want scanned 7 missing 4 pushed 4 bytes %d", sum, wantBytes)
	}
	keys := storeKeys(t, dst.hs.URL, "default")
	if !slices.Equal(keys, hashesOf(all)) {
		t.Fatalf("target keys = %v\nwant %v", keys, hashesOf(all))
	}
	// Content addresses guarantee identity, but check the bytes anyway.
	for _, b := range all[3:] {
		body, err := io.ReadAll(mustGet(t, dst.hs.URL, b.hash))
		if err != nil || !bytes.Equal(body, b.body) {
			t.Fatalf("target blob %s: %v %q", b.hash, err, body)
		}
	}
}

// Sync carries the source's retention onto the target explicitly: an expiring
// blob gets the same remaining lifetime, a permanent blob stays permanent even
// when the target store has a DefaultRetention that would otherwise apply.
// This is the ADR-0001 requirement the #159 primitives do not cover.
func TestSyncCarriesRetention(t *testing.T) {
	src := newTestServer(t)
	dst := newStoreTestServer(t, BlobPathConfig{Name: "default", DefaultRetention: "1h"})

	bodyTemp, hashTemp := makeBlob(t, "retention-temp")
	bodyPerm, hashPerm := makeBlob(t, "retention-perm")
	syncUpload(t, src.hs.URL, "", "48h", bodyTemp, hashTemp)
	syncUpload(t, src.hs.URL, "", "", bodyPerm, hashPerm)

	s, dstC := syncClients(src.hs.URL, dst.hs.URL, "")
	if _, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Unix()
	rt, err := dstC.Retention(hashTemp)
	if err != nil {
		t.Fatal(err)
	}
	if d := rt.ExpiresAt - (now + int64(48*time.Hour/time.Second)); d < -120 || d > 120 {
		t.Errorf("temporary blob expires at %d (%+vs from now), want about +48h", rt.ExpiresAt, time.Duration(rt.ExpiresAt-now)*time.Second)
	}
	rp, err := dstC.Retention(hashPerm)
	if err != nil {
		t.Fatal(err)
	}
	if rp.ExpiresAt != 0 {
		t.Errorf("permanent blob arrived with expires_at %d; the target's 1h DefaultRetention must not stamp it", rp.ExpiresAt)
	}
	// The source answer the carry is computed from (exercises Retention's
	// "absent from the index = permanent" shape end to end).
	if r, err := s.Retention(hashPerm); err != nil || r.ExpiresAt != 0 || r.HasOwner {
		t.Errorf("source retention for permanent blob = %+v, %v", r, err)
	}
}

// A dry run plans the whole difference — and touches nothing on the target.
func TestSyncDryRunPushesNothing(t *testing.T) {
	src, dst := newTestServer(t), newTestServer(t)
	var wantBytes int64
	for i := range 4 {
		body, hash := makeBlob(t, fmt.Sprintf("dry-%d", i))
		syncUpload(t, src.hs.URL, "", "", body, hash)
		wantBytes += int64(len(body))
	}

	s, dstC := syncClients(src.hs.URL, dst.hs.URL, "")
	sum, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{DryRun: true, Batch: 3})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Scanned != 4 || sum.Missing != 4 || sum.Pushed != 0 || sum.Bytes != wantBytes {
		t.Fatalf("dry-run summary = %+v, want scanned 4 missing 4 pushed 0 bytes %d", sum, wantBytes)
	}
	if keys := storeKeys(t, dst.hs.URL, "default"); len(keys) != 0 {
		t.Errorf("dry run pushed blobs to the target: %v", keys)
	}
}

// A second run of the same sync finds nothing missing: Has answers present for
// every key, so zero bytes move. This is what makes periodic re-runs cheap.
func TestSyncIdempotent(t *testing.T) {
	src, dst := newTestServer(t), newTestServer(t)
	for i := range 5 {
		body, hash := makeBlob(t, fmt.Sprintf("idem-%d", i))
		syncUpload(t, src.hs.URL, "", "", body, hash)
	}
	s, dstC := syncClients(src.hs.URL, dst.hs.URL, "")
	first, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{Batch: 2})
	if err != nil {
		t.Fatal(err)
	}
	second, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{Batch: 2})
	if err != nil {
		t.Fatal(err)
	}
	if first.Pushed != 5 {
		t.Fatalf("first run pushed %d, want 5", first.Pushed)
	}
	if second.Scanned != 5 || second.Missing != 0 || second.Pushed != 0 || second.Bytes != 0 {
		t.Fatalf("second run = %+v, want scanned 5 and nothing else", second)
	}
}

// TestSyncSkipsRotAtTheSource: a source blob whose bytes no longer match its
// address is refused by the target (422) — rot never propagates to a backup —
// and the run copies everything after it instead of stalling there, then
// reports the skip as an error wrapping fhclient.ErrChecksumMismatch.
func TestSyncSkipsRotAtTheSource(t *testing.T) {
	src := newTestServer(t)
	var hashes []string
	for i := range 3 {
		body, hash := makeBlob(t, fmt.Sprintf("rot-%d", i))
		syncUpload(t, src.hs.URL, "", "", body, hash)
		hashes = append(hashes, hash)
	}
	slices.Sort(hashes)
	p, err := PathFromHash(src.st.primaryPath(), hashes[0])
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	data[0] ^= 0xff
	os.WriteFile(p, data, 0644)

	dURL := dstURL(t)
	s, dstC := syncClients(src.hs.URL, dURL, "")
	sum, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{})
	if !errors.Is(err, fhclient.ErrChecksumMismatch) || !errors.Is(err, synclib.ErrIncomplete) {
		t.Fatalf("sync over a rotten source blob = %v, want ErrIncomplete wrapping ErrChecksumMismatch", err)
	}
	if sum.Pushed != 2 || len(sum.Failed) != 1 || sum.Failed[0].Hash != hashes[0] {
		t.Errorf("summary = %+v, want 2 pushed and the rotten one failed", sum)
	}
	if keys := storeKeys(t, dURL, "default"); !slices.Equal(keys, hashes[1:]) {
		t.Errorf("target keys = %v, want %v (and never the rotten blob)", keys, hashes[1:])
	}
}

// A blob the source lists but reaps before the fetch arrives is skipped and
// reported as an error wrapping fhclient.ErrNotFound — the rest of the run
// still lands, and nothing panics.
func TestSyncSourceVanishesMidSync(t *testing.T) {
	src := newTestServer(t)
	var hashes []string
	for i := range 3 {
		body, hash := makeBlob(t, fmt.Sprintf("vanish-%d", i))
		syncUpload(t, src.hs.URL, "", "", body, hash)
		hashes = append(hashes, hash)
	}
	slices.Sort(hashes)
	// Block the GET of one non-first hash: Keys still lists it (the file is
	// on disk), but the fetch after the Has diff gets a 404 — the reaper
	// race, reproduced without a reaper.
	//
	// Build the front by hand rather than via newTestServer so one hash can
	// be intercepted.
	srv := src.s
	mux := http.NewServeMux()
	srv.routes(mux, auth.NewStore(nil, auth.RoleWrite))
	victim := hashes[2]
	filtered := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/"+victim {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	hs := httptest.NewServer(filtered)
	t.Cleanup(hs.Close)

	dURL := dstURL(t)
	s, dstC := syncClients(hs.URL, dURL, "")
	sum, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{})
	if err == nil {
		t.Fatal("sync of a vanished blob returned no error")
	}
	if !errors.Is(err, fhclient.ErrNotFound) {
		t.Errorf("error does not wrap fhclient.ErrNotFound: %v", err)
	}
	if !strings.Contains(err.Error(), victim) {
		t.Errorf("error does not name the vanished hash: %v", err)
	}
	if sum.Pushed != 2 {
		t.Errorf("partial summary = %+v, want the two lower blobs pushed", sum)
	}
	if keys := storeKeys(t, dURL, "default"); !slices.Equal(keys, hashes[:2]) {
		t.Errorf("target keys = %v, want %v", keys, hashes[:2])
	}
}

// --all pairwise: only the named store moves; sibling stores on either side
// are untouched, and the store name rides every request (Keys path, Tie-Store
// header on Has and upload).
func TestSyncStorePairwise(t *testing.T) {
	src := newStoreTestServer(t, BlobPathConfig{Name: "default"}, BlobPathConfig{Name: "beta"})
	dst := newStoreTestServer(t, BlobPathConfig{Name: "default"}, BlobPathConfig{Name: "beta"})
	bodyBeta, hashBeta := makeBlob(t, "pairwise-beta")
	bodyDef, hashDef := makeBlob(t, "pairwise-default")
	syncUpload(t, src.hs.URL, "beta", "", bodyBeta, hashBeta)
	syncUpload(t, src.hs.URL, "default", "", bodyDef, hashDef)

	s, dstC := syncClients(src.hs.URL, dst.hs.URL, "beta")
	sum, err := synclib.Sync(context.Background(), s, dstC, synclib.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Scanned != 1 || sum.Pushed != 1 {
		t.Fatalf("summary = %+v, want scanned 1 pushed 1", sum)
	}
	if keys := storeKeys(t, dst.hs.URL, "beta"); !slices.Equal(keys, []string{hashBeta}) {
		t.Errorf("target beta keys = %v, want [%s]", keys, hashBeta)
	}
	if keys := storeKeys(t, dst.hs.URL, "default"); len(keys) != 0 {
		t.Errorf("target default store touched by a beta sync: %v", keys)
	}
	// The source's default blob never entered the diff either way.
	if keys := storeKeys(t, dst.hs.URL, "default"); slices.Contains(keys, hashDef) {
		t.Errorf("cross-store leak: %s reached the target's default store", hashDef)
	}
}

// mustGet downloads a blob or fails the test.
func mustGet(t *testing.T, url, hash string) io.ReadCloser {
	t.Helper()
	resp, err := http.Get(url + "/" + hash)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("GET %s: %s", hash, resp.Status)
	}
	return resp.Body
}

// dstURL is a throwaway empty target for tests that build their own source
// front end.
func dstURL(t *testing.T) string {
	t.Helper()
	return newTestServer(t).hs.URL
}
