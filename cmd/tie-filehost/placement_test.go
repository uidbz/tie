package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/uidbz/tie/auth"
)

func TestPlacementPolicies(t *testing.T) {
	const tb = uint64(1 << 40)
	t.Run("ff fills in order", func(t *testing.T) {
		_, st, p := multiStore(t, 3, "ff")
		fakeDisks(t, map[string]diskSpace{
			p[0]: {total: tb, free: tb / 10, known: true},
			p[1]: {total: tb, free: tb, known: true},
		})
		if _, on := put(t, st, []byte("one")); on != p[0] {
			t.Errorf("ff placed on %s, want the first branch with room %s", on, p[0])
		}
		st.branches[0].minFree = freeSpec{fraction: 0.5} // now "full"
		if _, on := put(t, st, []byte("two")); on != p[1] {
			t.Errorf("ff placed on %s, want %s once the first is full", on, p[1])
		}
	})
	t.Run("mfs takes the most free bytes", func(t *testing.T) {
		_, st, p := multiStore(t, 3, "mfs")
		fakeDisks(t, map[string]diskSpace{
			p[0]: {total: 4 * tb, free: 2 * tb, known: true},  // 50% free, most bytes
			p[1]: {total: tb, free: tb * 9 / 10, known: true}, // 90% free
			p[2]: {total: tb, free: tb / 2, known: true},
		})
		if _, on := put(t, st, []byte("x")); on != p[0] {
			t.Errorf("mfs placed on %s, want %s", on, p[0])
		}
	})
	t.Run("pfrd weighs by free fraction", func(t *testing.T) {
		_, st, p := multiStore(t, 2, "")
		fakeDisks(t, map[string]diskSpace{
			p[0]: {total: 4 * tb, free: tb, known: true},     // 0.25 — more bytes
			p[1]: {total: tb, free: tb * 3 / 4, known: true}, // 0.75
		})
		old := pickRandom
		t.Cleanup(func() { pickRandom = old })
		// Weights 0.25 and 0.75 out of 1.0: [0, .25) picks a, [.25, 1) picks b.
		for x, want := range map[float64]string{0.1: p[0], 0.3: p[1], 0.99: p[1]} {
			pickRandom = func() float64 { return x }
			b, err := st.pickBranch(10)
			if err != nil || b.path != want {
				t.Errorf("pfrd with r=%v chose %v (%v), want %s", x, b, err, want)
			}
		}
	})
	t.Run("unknown size goes where most bytes are free", func(t *testing.T) {
		_, st, p := multiStore(t, 2, "ff")
		fakeDisks(t, map[string]diskSpace{
			p[0]: {total: tb, free: tb / 4, known: true},
			p[1]: {total: 8 * tb, free: tb, known: true},
		})
		b, err := st.pickBranch(-1)
		if err != nil || b.path != p[1] {
			t.Errorf("unknown-size placement chose %v (%v), want %s", b, err, p[1])
		}
	})
	t.Run("nc, ro and offline branches take nothing", func(t *testing.T) {
		_, st, p := multiStore(t, 4, "ff")
		st.branches[0].mode = modeNC
		st.branches[1].mode = modeRO
		st.branches[2].online = false
		if _, on := put(t, st, []byte("y")); on != p[3] {
			t.Errorf("placed on %s, want the only rw branch %s", on, p[3])
		}
	})
}

// TestFullStoreAnswers507: when no branch can take the blob, the upload fails
// before any byte is staged, with 507 rather than a generic 500.
func TestFullStoreAnswers507(t *testing.T) {
	srv, st, p := multiStore(t, 2, "")
	fakeDisks(t, map[string]diskSpace{
		p[0]: {total: 1000, free: 100, known: true},
		p[1]: {total: 1000, free: 100, known: true},
	})
	for _, b := range st.branches {
		b.minFree = freeSpec{bytes: 50}
	}
	mux := http.NewServeMux()
	srv.routes(mux, auth.NewStore(nil, auth.RoleWrite))
	hs := httptest.NewServer(mux)
	defer hs.Close()

	body := bytes.Repeat([]byte("z"), 80) // 80 + 50 floor > 100 free
	req, _ := http.NewRequest(http.MethodPut, hs.URL+"/upload", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("upload to a full store = %d, want 507", resp.StatusCode)
	}
	for _, root := range st.roots() {
		if n := len(listBlobs(root)); n != 0 {
			t.Errorf("%s holds %d blobs after a refused upload", root, n)
		}
	}
	// A small enough blob still fits.
	if _, _, _, err := putBlob(st, bytes.NewReader([]byte("ok")), "", 2); err != nil {
		t.Errorf("a blob that fits was refused: %v", err)
	}
	if _, _, _, err := putBlob(st, bytes.NewReader(body), "", int64(len(body))); !errors.Is(err, errNoSpace) {
		t.Errorf("putBlob on a full store = %v, want errNoSpace", err)
	}
}

// TestLookupSpansBranches: every read path finds a blob on any branch, and a
// claimed upload of bytes already on another branch dedups instead of copying.
func TestLookupSpansBranches(t *testing.T) {
	srv, st, p := multiStore(t, 3, "ff")
	// Plant one blob per branch by hand.
	var hashes []string
	for i, b := range st.branches {
		data := []byte(fmt.Sprintf("blob on branch %d", i))
		h, _ := hashOf(t, data)
		dest, _ := PathFromHash(b.path, h)
		os.MkdirAll(dest[:strings.LastIndex(dest, "/")], 0755)
		if err := os.WriteFile(dest, data, 0644); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, h)
	}
	mux := http.NewServeMux()
	srv.routes(mux, auth.NewStore(nil, auth.RoleWrite))
	hs := httptest.NewServer(mux)
	defer hs.Close()

	for i, h := range hashes {
		resp, err := http.Get(hs.URL + "/" + h)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != fmt.Sprintf("blob on branch %d", i) {
			t.Errorf("GET blob on branch %d = %d %q", i, resp.StatusCode, got)
		}
		head, _ := http.Head(hs.URL + "/" + h)
		head.Body.Close()
		if head.StatusCode != 200 {
			t.Errorf("HEAD blob on branch %d = %d", i, head.StatusCode)
		}
	}

	keys, more, err := listStoreKeysAfter(st.roots(), "", 10)
	if err != nil || more || len(keys) != 3 {
		t.Fatalf("keys across branches = %v more=%v err=%v, want all 3", keys, more, err)
	}
	for i := 1; i < len(keys); i++ {
		if keys[i-1] >= keys[i] {
			t.Errorf("keys not ascending: %v", keys)
		}
	}
	// Paging across branches: limit 2 then the rest.
	page1, more, _ := listStoreKeysAfter(st.roots(), "", 2)
	page2, more2, _ := listStoreKeysAfter(st.roots(), page1[len(page1)-1], 2)
	if len(page1) != 2 || !more || len(page2) != 1 || more2 {
		t.Errorf("paging = %v (more %v) then %v (more %v)", page1, more, page2, more2)
	}

	// Dedup: re-uploading the bytes of the blob on branch 2 adds no copy on
	// branch 0, where ff would otherwise place it.
	data := []byte("blob on branch 2")
	h, existed, _, err := putBlob(st, bytes.NewReader(data), hashes[2], int64(len(data)))
	if err != nil || !existed || h != hashes[2] {
		t.Fatalf("claimed re-upload = %s existed=%v err=%v", h, existed, err)
	}
	h, existed, _, err = putBlob(st, bytes.NewReader(data), "", int64(len(data)))
	if err != nil || !existed {
		t.Fatalf("hashless re-upload = %s existed=%v err=%v", h, existed, err)
	}
	if n := len(st.locateAll(hashes[2])); n != 1 {
		t.Errorf("re-uploads left %d copies, want 1", n)
	}
	if _, err := os.Stat(p[0]); err != nil {
		t.Fatal(err)
	}
}

// hashOf returns the content address of data.
func hashOf(t *testing.T, data []byte) (string, int) {
	t.Helper()
	h, err := hashBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	return h, len(data)
}

// TestReaperPausesWhileABranchIsOffline: a directory manifest on a missing disk
// cannot protect its children, so nothing may be swept until it is back.
func TestReaperPausesWhileABranchIsOffline(t *testing.T) {
	srv, st, _ := multiStore(t, 2, "ff")
	h, _ := put(t, st, []byte("expired"))
	now := time.Now().Unix()
	setExpired(t, st, h, now-10)
	st.branches[1].online = false
	if deleted, _ := srv.reapOnce(now, false); deleted != 0 {
		t.Fatalf("reaper removed %d blobs with a branch offline", deleted)
	}
	if _, ok := st.locate(h); !ok {
		t.Fatal("expired blob swept while a branch was offline")
	}
	st.branches[1].online = true
	if deleted, _ := srv.reapOnce(now, false); deleted != 1 {
		t.Errorf("reaper removed %d once every branch was back, want 1", deleted)
	}
}

// TestSweepRemovesEveryCopyAndSparesReadOnly: a blob on two branches loses both
// copies; a blob with a copy on an ro branch is left whole for a later pass.
func TestSweepRemovesEveryCopyAndSparesReadOnly(t *testing.T) {
	srv, st, _ := multiStore(t, 3, "ff")
	h, _ := put(t, st, []byte("two copies"))
	src, _ := st.locate(h)
	dup, _ := PathFromHash(st.branches[1].path, h)
	os.MkdirAll(dup[:strings.LastIndex(dup, "/")], 0755)
	data, _ := os.ReadFile(src.path)
	os.WriteFile(dup, data, 0644)

	held, _ := put(t, st, []byte("on a read-only disk"))
	hc, _ := st.locate(held)
	ro, _ := PathFromHash(st.branches[2].path, held)
	os.MkdirAll(ro[:strings.LastIndex(ro, "/")], 0755)
	os.Rename(hc.path, ro)
	st.branches[2].mode = modeRO

	now := time.Now().Unix()
	setExpired(t, st, h, now-10)
	setExpired(t, st, held, now-10)
	if deleted, _ := srv.reapOnce(now, false); deleted != 1 {
		t.Errorf("reapOnce removed %d, want 1 (the ro blob is kept)", deleted)
	}
	if c := st.locateAll(h); len(c) != 0 {
		t.Errorf("%d copies of the reaped blob remain", len(c))
	}
	if _, ok := st.locate(held); !ok {
		t.Error("a blob on a read-only branch was deleted")
	}
	if _, ok := st.retention.get(held); !ok {
		t.Error("the ro blob's retention entry was dropped, so it would never be retried")
	}
}
