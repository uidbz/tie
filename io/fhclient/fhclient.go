// Package fhclient is the one HTTP client for a tie filehost: Stat (HEAD), Get,
// GetRange, Put, Version, and the replication reads Keys and Has.
//
// Three places used to implement "HEAD a blob" and two implemented a ranged
// GET, each with its own idea of what a status code means (§8 S6): verify
// treated 403 as "missing", repair reported the short hash, the media rescan
// accepted 206 while getlib rejected anything but 200. This package is the
// single place that decides, so a status-handling fix lands once.
//
// io/putlib and io/getlib are built on it: they add the parts that are theirs
// alone (hash verification while streaming, progress, directory manifests).
package fhclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/version"
)

// Client talks to one filehost. It is safe for concurrent use, and the same
// Client should be reused: its http.Client pools connections.
type Client struct {
	// URL is the filehost root, without a trailing slash.
	URL string
	// HTTP is the transport. Nil selects http.DefaultClient.
	HTTP *http.Client
	// Store optionally names the blob store to write to (the Tie-Store header).
	Store string
}

// New builds a client for one filehost root URL.
func New(url string, hc *http.Client) *Client {
	return &Client{URL: strings.TrimRight(url, "/"), HTTP: hc}
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// blobURL validates the content address before it reaches the URL. The
// filehost validates too; this keeps a crafted value from turning into a
// request for some other path.
func (c *Client) blobURL(hash string) (string, error) {
	if !metadata.IsHexHash(hash) {
		return "", fmt.Errorf("fhclient: %q is not a content address", hash)
	}
	return c.URL + "/" + hash, nil
}

// Stat reports whether the filehost holds hash, with its size.
//
// A 404 means absent and is not an error. Every other non-200 is an error: a
// 403 or a 5xx must never be reported as "the blob is gone", because callers
// use this to decide what to re-upload or reaping-wise what to keep.
func (c *Client) Stat(hash string) (exists bool, size int64, err error) {
	return c.StatContext(context.Background(), hash)
}

// StatContext is Stat carrying the caller's context: cancelling ctx abandons the
// request rather than waiting for the filehost to answer (#114).
func (c *Client) StatContext(ctx context.Context, hash string) (exists bool, size int64, err error) {
	url, err := c.blobURL(hash)
	if err != nil {
		return false, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, 0, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return false, 0, err
	}
	if resp.Body != nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true, resp.ContentLength, nil
	case http.StatusNotFound:
		return false, 0, nil
	default:
		return false, 0, fmt.Errorf("filehost stat %s: %s", hash, resp.Status)
	}
}

// Get returns the blob's body; the caller must close it. A 404 is reported as
// ErrNotFound so a caller can tell "absent" from "server said no".
func (c *Client) Get(hash string) (io.ReadCloser, error) {
	body, _, err := c.GetContent(hash)
	return body, err
}

// GetContext is Get carrying the caller's context: cancelling ctx abandons the
// transfer, including one already in flight (#114).
func (c *Client) GetContext(ctx context.Context, hash string) (io.ReadCloser, error) {
	body, _, err := c.GetContentContext(ctx, hash)
	return body, err
}

// GetContent returns the blob's body plus the size the server reported
// (-1 when it did not say). Callers that size a progress bar or sniff a
// manifest prefix from the length use it instead of buffering.
func (c *Client) GetContent(hash string) (body io.ReadCloser, size int64, err error) {
	return c.GetContentContext(context.Background(), hash)
}

// GetContentContext is GetContent carrying the caller's context (#114).
func (c *Client) GetContentContext(ctx context.Context, hash string) (body io.ReadCloser, size int64, err error) {
	resp, err := c.get(ctx, hash, nil)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// ErrNotFound says the filehost has no such blob (a 404 answer).
var ErrNotFound = fmt.Errorf("blob not found")

// GetRange fetches the first n bytes of a blob. partial reports whether the
// server honored the Range request (206); when it answered 200 instead, data
// holds the whole blob and the caller should treat the prefix as a full read.
func (c *Client) GetRange(hash string, n int) (data []byte, partial bool, err error) {
	return c.GetRangeContext(context.Background(), hash, n)
}

// GetRangeContext is GetRange carrying the caller's context (#114).
func (c *Client) GetRangeContext(ctx context.Context, hash string, n int) (data []byte, partial bool, err error) {
	url, err := c.blobURL(hash)
	if err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", n-1))
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		b, err := io.ReadAll(io.LimitReader(resp.Body, int64(n)))
		return b, true, err
	case http.StatusOK:
		b, err := io.ReadAll(resp.Body)
		return b, false, err
	case http.StatusNotFound:
		return nil, false, ErrNotFound
	default:
		return nil, false, fmt.Errorf("filehost GET %s: %s", hash, resp.Status)
	}
}

// get is the shared GET path for non-ranged requests.
func (c *Client) get(ctx context.Context, hash string, extra map[string]string) (*http.Response, error) {
	url, err := c.blobURL(hash)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp, nil
	case http.StatusNotFound:
		resp.Body.Close()
		return nil, ErrNotFound
	default:
		body := readSnip(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("filehost GET %s: %s%s", hash, resp.Status, body)
	}
}

// PutOptions carries the optional upload headers and progress hook.
type PutOptions struct {
	// Retention is the Tie-Retention header (a Go duration or "infinite").
	Retention string
	// OwnerToken is the Tie-Owner header, the secret that later lets the owner
	// change the blob's retention.
	OwnerToken string
	// Store names the target store; empty falls back to Client.Store.
	Store string
	// MediaType, when set, is sent as Content-Type.
	MediaType string
	// Progress, when non-nil, receives every chunk of the body that is sent.
	// Its errors are discarded: progress is cosmetic and must never tear down
	// an in-flight upload.
	Progress io.Writer
}

// Headers returns the upload headers for opts, in the order the filehost
// expects.
func (c *Client) Headers(opts PutOptions) http.Header {
	h := http.Header{}
	if opts.MediaType != "" {
		h.Set("Content-Type", opts.MediaType)
	}
	if opts.Retention != "" {
		h.Set("Tie-Retention", opts.Retention)
	}
	if opts.OwnerToken != "" {
		h.Set("Tie-Owner", opts.OwnerToken)
	}
	store := opts.Store
	if store == "" {
		store = c.Store
	}
	if store != "" {
		h.Set("Tie-Store", store)
	}
	return h
}

// Put uploads body under the content address hash and returns the hash the
// server answered. A non-2xx body is an error message (401/403 from auth, 400
// for a bad store or retention, 5xx), never a hash, so it is surfaced as-is
// instead of becoming a misleading checksum mismatch.
func (c *Client) Put(hash string, body io.Reader, size int64, opts PutOptions) (string, error) {
	return c.PutContext(context.Background(), hash, body, size, opts)
}

// PutContext is Put carrying the caller's context: cancelling ctx abandons the
// upload, including one whose body is already streaming (#114).
func (c *Client) PutContext(ctx context.Context, hash string, body io.Reader, size int64, opts PutOptions) (string, error) {
	if !metadata.IsHexHash(hash) {
		return "", fmt.Errorf("fhclient: %q is not a content address", hash)
	}
	if opts.Progress != nil {
		body = io.TeeReader(body, progressSink{opts.Progress})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.URL+"/upload/"+hash, body)
	if err != nil {
		return "", err
	}
	for k, vs := range c.Headers(opts) {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if size >= 0 {
		req.ContentLength = size
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		return "", fmt.Errorf("filehost upload %s: %s: %w", hash, resp.Status, ErrChecksumMismatch)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("filehost upload %s: %s: %s", hash, resp.Status, strings.TrimSpace(string(answer)))
	}
	return strings.TrimSpace(string(answer)), nil
}

// ErrChecksumMismatch is wrapped by PutContext when the filehost refused an
// upload because the body does not hash to the claimed address (422): the
// bytes are not what their address says, whether damaged in transit or rotten
// at their source.
var ErrChecksumMismatch = errors.New("the body does not hash to its content address")

// progressSink discards the progress writer's errors. Upload progress is
// cosmetic, and the total written can legitimately exceed a bar sized from file
// bytes alone (a directory upload also streams one manifest per directory),
// which makes the bar return "current number exceeds max". Propagating that
// into the request body read would tear down the in-flight stream.
type progressSink struct{ w io.Writer }

func (s progressSink) Write(p []byte) (int, error) {
	_, _ = s.w.Write(p)
	return len(p), nil
}

// Version asks the filehost which build it is running (GET /-/version).
func (c *Client) Version() (version.Info, error) {
	resp, err := c.client().Get(c.URL + "/-/version")
	if err != nil {
		return version.Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return version.Info{}, fmt.Errorf("filehost returned %s (older filehosts have no /-/version endpoint)", resp.Status)
	}
	var body struct {
		Build version.Info `json:"build"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return version.Info{}, err
	}
	return body.Build, nil
}

// KeysPage is one page of a store's keylist (GET /-/keys/{store}).
type KeysPage struct {
	Store string   `json:"store"`
	Keys  []string `json:"keys"`
	// Next is the cursor for the following page; "" on the last page.
	Next string `json:"next"`
}

// Keys lists the blob hashes of store in ascending order, strictly after
// cursor ("" = from the start), at most limit per page (0 = the server
// default). Page with the returned Next until it is "" An empty store names
// the filehost's default store (the same spelling Has uses).
func (c *Client) Keys(ctx context.Context, store, cursor string, limit int) (KeysPage, error) {
	if cursor != "" && !metadata.IsHexHash(cursor) {
		return KeysPage{}, fmt.Errorf("fhclient: cursor %q is not a content address", cursor)
	}
	q := url.Values{}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	// An empty store names the filehost's default store, spelled the way
	// Has spells it (no store name). The /-/keys/{store} route cannot match
	// an empty segment, so the name-less request goes to /-/keys.
	u := c.URL + "/-/keys/" + url.PathEscape(store)
	if store == "" {
		u = c.URL + "/-/keys"
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return KeysPage{}, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return KeysPage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return KeysPage{}, fmt.Errorf("keys %s: %s%s", store, resp.Status, readSnip(resp.Body))
	}
	var page KeysPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return KeysPage{}, err
	}
	return page, nil
}

// Has reports which of hashes the client's Store (Tie-Store; "" = the
// filehost's default store) holds (POST /-/has). The server accepts up to
// 10000 hashes per call.
func (c *Client) Has(ctx context.Context, hashes []string) (present, absent []string, err error) {
	for _, h := range hashes {
		if !metadata.IsHexHash(h) {
			return nil, nil, fmt.Errorf("fhclient: %q is not a content address", h)
		}
	}
	body, err := json.Marshal(map[string][]string{"hashes": hashes})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/-/has", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Store != "" {
		req.Header.Set("Tie-Store", c.Store)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("has: %s%s", resp.Status, readSnip(resp.Body))
	}
	var r struct {
		Present []string `json:"present"`
		Absent  []string `json:"absent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, nil, err
	}
	return r.Present, r.Absent, nil
}

// RetentionInfo is a blob's current retention as the filehost reports it
// (GET /retention/{hash}).
type RetentionInfo struct {
	// ExpiresAt is a unix timestamp; 0 means permanent (infinite).
	ExpiresAt int64 `json:"expires_at"`
	// HasOwner reports that the entry carries an owner token hash. The hash
	// itself is never returned.
	HasOwner bool `json:"has_owner"`
}

// Retention reports the expiry the filehost holds for hash (GET
// /retention/{hash}). A blob absent from the retention index — a permanent
// blob, or one no store holds at all — answers 200 with a zero ExpiresAt, so
// callers must not read that as "the blob is gone"; use Stat for existence.
func (c *Client) Retention(hash string) (RetentionInfo, error) {
	return c.RetentionContext(context.Background(), hash)
}

// RetentionContext is Retention carrying the caller's context (#114).
func (c *Client) RetentionContext(ctx context.Context, hash string) (RetentionInfo, error) {
	if !metadata.IsHexHash(hash) {
		return RetentionInfo{}, fmt.Errorf("fhclient: %q is not a content address", hash)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/retention/"+hash, nil)
	if err != nil {
		return RetentionInfo{}, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return RetentionInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return RetentionInfo{}, fmt.Errorf("retention %s: %s%s", hash, resp.Status, readSnip(resp.Body))
	}
	var info RetentionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return RetentionInfo{}, err
	}
	return info, nil
}

// readSnip returns a short, printable excerpt of a response body for an error
// message, so a proxy's HTML error page does not flood the log.
func readSnip(r io.Reader) string {
	if r == nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(r, 200))
	s := strings.TrimSpace(string(b))
	if s == "" {
		return ""
	}
	return ": " + s
}
