// serve project main.go
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/h2non/filetype"
	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/internal/daemon"
	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/version"
)

// User is a single account entry in the filehost config. Passwords are stored
// in plaintext, so the config file must be tightly permissioned.
type User struct {
	Username string
	Password string
	// Role is "read" (download only), "write" (upload + download) or "admin"
	// (write + the /-/admin/ management routes). Empty defaults to "write".
	Role string
}

// configUsers maps the config file's [[Users]] entries onto the shared
// validating type, where duplicate names and empty passwords are refused.
func configUsers(us []User) []auth.UserConfig {
	out := make([]auth.UserConfig, 0, len(us))
	for _, u := range us {
		out = append(out, auth.UserConfig{Username: u.Username, Password: u.Password, Role: u.Role})
	}
	return out
}

// FilehostConfig is the full tie-filehost configuration, loaded from TOML.
// TLS is expected to be terminated by a reverse proxy in front of the filehost
// (run Insecure on localhost); alternatively point CertFile/KeyFile at a cert
// pair to serve HTTPS directly.
type FilehostConfig struct {
	ListenOn string
	Insecure bool
	CertFile string
	KeyFile  string
	// BlobPath is the root directory where content-addressed blobs are stored.
	// Deprecated in favor of BlobPaths; when BlobPaths is empty a single
	// "default" store is synthesized from BlobPath (permanent retention).
	BlobPath string
	// BlobPaths configures one or more named stores. Uploads route to a store
	// by the Tie-Store header (empty targets the "default" store, or the first
	// listed); reads search all stores by hash. Each store keeps its own
	// retention index and DefaultRetention, so dedup is per-store. A store may
	// spread over several disks with [[BlobPaths.Branches]] (ADR 0003).
	BlobPaths []BlobPathConfig
	// ScrubInterval is how often every blob is re-read and checked against
	// its content address, as a Go duration measured from the start of the
	// previous pass (e.g. "720h" for monthly). Empty or "0" disables the
	// scrub. A blob that fails is moved to .quarantine/ on its branch.
	ScrubInterval string
	// ScrubBandwidthMB caps the scrub's read rate in megabytes per second, so
	// it does not starve serving. Empty/0 uses the default (20); a negative
	// value removes the cap.
	ScrubBandwidthMB float64
	// UsageScanInterval is how often each branch is walked to recount its
	// blobs and bytes for /-/admin/stats (uploads and sweeps adjust the counts
	// in between). Empty uses the default (6h); "0" scans only at start-up.
	UsageScanInterval string
	// ReapInterval is how often expired blobs are reaped, as a Go duration
	// string (e.g. "1h"). Empty or "0" disables the reaper.
	ReapInterval string
	// ReapDryRun makes each reap pass report what it would remove — per blob in
	// the log, and as a summary — without deleting anything. Use it to check a
	// retention policy against a real store before letting the reaper act.
	ReapDryRun bool
	// LogFile is the path structured JSON logs are appended to. Empty logs only
	// to stderr (pretty).
	LogFile string
	// LogLevel is the minimum level emitted: debug, info, warn, error. Empty
	// defaults to info.
	LogLevel string
	// CachePath is an optional directory on faster storage (e.g. an SSD or
	// tmpfs) where blobs are copied on first access and served from thereafter.
	// Leave empty to disable; blobs are served directly from BlobPath.
	CachePath string
	// CacheSizeGB is the LRU eviction budget for CachePath in gibibytes.
	// Defaults to 1. Ignored when CachePath is empty.
	CacheSizeGB float64
	// Users are the accounts allowed to authenticate. Empty leaves the filehost
	// open (see AnonymousAccess).
	Users []User
	// AnonymousAccess is the role granted to a request with no valid credentials:
	// "write" (fully open — the default, preserving unauthenticated uploads),
	// "read" (anonymous downloads, uploads require a write user), or "none"
	// (every request requires auth).
	AnonymousAccess string
	// MaxConcurrentRequests caps how many requests are served at once; 0 uses
	// the default (defaultMaxConcurrentRequests). Overflow answers 503. Bounds
	// the file descriptors and goroutines one client can hold open.
	MaxConcurrentRequests int
	// MaxRequestBytesMB caps a single request body in megabytes. Uploads are
	// legitimately large, so the default is generous (defaultMaxRequestBytesMB);
	// the point is that an internet-exposed server never accepts an unbounded
	// body. 0 selects the default.
	MaxRequestBytesMB int
}

// The request-level ceilings an internet-exposed filehost runs with. Uploads
// stream straight to disk, so the body cap is about bounding a hostile client,
// not about any legitimate workflow's size.
const (
	defaultMaxConcurrentRequests = 64
	defaultMaxRequestBytesMB     = 8192
)

// limitMiddleware bounds concurrency with a counting semaphore and caps each
// request body with http.MaxBytesReader, mirroring the triplestore's
// webservice guards. A declared body (Content-Length) over the cap is refused
// before a single byte is read; a chunked body that grows past it is cut off
// mid-stream, and the handler stores nothing because putBlob verifies the hash
// before committing. Both paths answer 413 (see isBodyTooLarge).
func limitMiddleware(next http.Handler, maxConcurrent int, maxBodyBytes int64) http.Handler {
	sem := make(chan struct{}, maxConcurrent)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			http.Error(w, "Server busy", http.StatusServiceUnavailable)
			return
		}
		if maxBodyBytes > 0 {
			if r.ContentLength > maxBodyBytes {
				http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// isBodyTooLarge recognises the error http.MaxBytesReader returns when a body
// outgrows its cap. It is a distinct type, not a sentinel (net/http dropped
// ErrBodyTooLarge), so errors.As is the only way to see it; putBlob passes the
// read error through unwrapped, but As survives wrapping anyway. Without this,
// an over-cap upload falls into the generic store-failure branch and answers
// 500, which tells the client nothing about what it did wrong.
func isBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}

func defaultConfig() FilehostConfig {
	return FilehostConfig{
		ListenOn:        ":1162",
		BlobPath:        "/data",
		ReapInterval:    "1h",
		CacheSizeGB:     1,
		AnonymousAccess: "write",

		MaxConcurrentRequests: defaultMaxConcurrentRequests,
		MaxRequestBytesMB:     defaultMaxRequestBytesMB,
	}
}

// parseIntervalDefault parses a Go duration config value: empty selects def,
// "0" (or any zero duration) disables the job it controls.
func parseIntervalDefault(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	return time.ParseDuration(s)
}

// parseRetention reads the Tie-Retention header into an absolute unix expiry.
// Absent or "infinite" means permanent (0). Otherwise the value is a Go
// duration (e.g. "72h") added to now.
func parseRetention(r *http.Request, now time.Time) (int64, error) {
	v := r.Header.Get("Tie-Retention")
	if v == "" || v == "infinite" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, err
	}
	return now.Add(d).Unix(), nil
}

const (
	shardLevels  = 2    // directory nesting depth; uniform hashes cap dir count at 256^shardLevels
	dirWidth     = 2    // hex chars per level
	hashFunction = "hh" // highway hash
)

// PathFromHash maps a content address to its sharded location under dest. It
// rejects anything that is not a well-formed hash, so a request-supplied
// value (ServeMux hands wildcards back unescaped — %2F becomes /) can never
// traverse out of the store root.
func PathFromHash(dest, hash string) (string, error) {
	if !metadata.IsHexHash(hash) {
		return "", fmt.Errorf("malformed content address %q", hash)
	}
	for i := 0; i < shardLevels*dirWidth; i += dirWidth {
		dest = filepath.Join(dest, hash[i:i+dirWidth])
	}

	return filepath.Join(dest, hash), nil
}

func (s *server) uploadHandler(w http.ResponseWriter, r *http.Request, h string) {
	defer func() {
		if r.Body != nil {
			r.Body.Close()
		}
	}()

	st := s.storeByName(r.Header.Get("Tie-Store"))
	if st == nil {
		http.Error(w, "Unknown store: "+r.Header.Get("Tie-Store"), http.StatusBadRequest)
		return
	}

	now := time.Now()
	expiresAt, errRet := st.uploadExpiry(r, now)
	if errRet != nil {
		http.Error(w, "Invalid Tie-Retention: "+errRet.Error(), http.StatusBadRequest)
		return
	}
	token := r.Header.Get("Tie-Owner")

	// A claimed hash that is already on disk is a dedup re-upload. Claim it under
	// the retention lock before touching the body, so a reap pass cannot delete
	// these bytes between the check and the record (see blobStore.claimExisting).
	if h != "" {
		claimed, claimedIsDir, errClaim := st.claimExisting(h, expiresAt, token, now.Unix())
		switch {
		case errClaim != nil:
			slog.Error("claiming stored blob", "store", st.name, "err", errClaim)
			http.Error(w, "Error saving file on server: "+errClaim.Error(), http.StatusInternalServerError)
			return
		case claimed:
			if claimedIsDir {
				st.addDir(h)
			}
			slog.Info("dedup upload", "hash", h, "store", st.name)
			fmt.Fprint(w, h)
			return
		}
	}

	hashHex, existed, isDir, err := putBlob(st, r.Body, h, r.ContentLength)
	switch {
	case errors.Is(err, errNoSpace):
		slog.Error("no branch has room for an upload", "store", st.name, "size", r.ContentLength)
		http.Error(w, "Insufficient storage: no branch of store "+st.name+" has room", http.StatusInsufficientStorage)
		return
	case errors.Is(err, errChecksumMismatch):
		slog.Warn("checksum mismatch; nothing stored", "expected", h)
		http.Error(w, "Checksum mismatch", http.StatusUnprocessableEntity)
		return
	case isBodyTooLarge(err):
		slog.Warn("request over the body cap; nothing stored", "store", st.name, "err", err)
		http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		slog.Error("storing blob", "store", st.name, "err", err)
		http.Error(w, "Error saving file on server: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if err := st.retention.recordUpload(hashHex, expiresAt, token, now.Unix(), existed); err != nil {
		slog.Error("recording retention", "err", err)
	}
	// Index directory manifests as they land, so the reaper's mark phase walks
	// this set instead of opening every blob in the store (§5.2 item 9).
	if isDir {
		st.addDir(hashHex)
	}
	slog.Info("stored blob", "hash", hashHex, "store", st.name)
	fmt.Fprint(w, hashHex)
}

func (s *server) downloadHandler(w http.ResponseWriter, r *http.Request, hash string, st *blobStore) {
	slog.Info("serving blob", "hash", hash)
	// The name passed to ServeContent is the blob's file name, which is what
	// http.ServeFile would have used.
	s.serveBlob(w, r, hash, hash, st)
}

// serveBlob answers a GET for hash. With a read cache configured, a cached
// copy is served through its handle — so an eviction mid-request cannot turn a
// download into a 404 — and a cold blob is answered straight from the store
// while the cache fills behind the response. Copying the whole blob before the
// first byte used to put seconds to minutes between a client's request and the
// first byte of a multi-GB object (§4.16).
func (s *server) serveBlob(w http.ResponseWriter, r *http.Request, name, hash string, st *blobStore) {
	c, ok := st.locate(hash)
	if !ok {
		http.NotFound(w, r)
		return
	}
	path := c.path
	info, err := os.Stat(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.cache != nil {
		if h, ok := s.cache.peek(hash); ok {
			s.stats.cacheHits.Add(1)
			defer h.Close()
			if ct := sniffReader(h.Section()); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			http.ServeContent(w, r, name, info.ModTime(), h.Section())
			return
		}
		s.stats.cacheMisses.Add(1)
		defer s.cache.fill(hash, path)
	}
	// Blobs are stored under their hash with no extension, so http.ServeContent
	// falls back to net/http's content sniffer, whose signature table omits
	// common formats (e.g. FLAC), yielding application/octet-stream. Sniff the
	// magic number ourselves so the store serves a correct type; ServeContent
	// honours a Content-Type we set here rather than re-detecting.
	if ct := sniffContentType(path); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// sniffContentType returns a MIME type detected from the file's leading bytes
// via magic-number matching, or "" when the type is unrecognised or the file
// cannot be read. filetype inspects at most the first 262 bytes.
func sniffContentType(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	return sniffReader(f)
}

// sniffReader detects the type of whatever r reads, so the same magic-number
// match works on a store file and on a cache handle.
func sniffReader(r io.Reader) string {
	head := make([]byte, 262)
	n, _ := io.ReadFull(r, head)
	return sniffHead(head[:n])
}

func sniffHead(head []byte) string {
	if len(head) == 0 {
		return ""
	}
	if t, err := filetype.Get(head); err == nil && t != filetype.Unknown {
		return t.MIME.Value
	}
	return ""
}

// versionHandler reports the running build as JSON: {"server":"tie-filehost",
// "build":{version, commit, date, dirty, goVersion}} — the same shape as the
// triplestore's Version reply, so `tie version` can print both alike.
func (s *server) versionHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if err := version.WriteJSON(w, "tie-filehost"); err != nil {
		slog.Error("version endpoint: writing build info", "err", err)
	}
}

// statHandler reports whether a blob exists in the store, without transferring
// it. It answers HEAD /{hash}: 200 with a Content-Length when the blob is
// present, 404 when absent. Existence is checked against the store's branches
// directly — a blob is the durable content of record, so a blob that
// happens to be only in the cache still counts as existing, and a never-uploaded
// or reaped blob is a clean 404. The blob is never copied into the cache for a
// stat, and no body is read or written, so a full-store sweep costs one stat per
// hash.
func (s *server) statHandler(w http.ResponseWriter, r *http.Request, hash string, st *blobStore) {
	c, ok := st.locate(hash)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	info, err := os.Stat(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		slog.Error("stat blob", "hash", hash, "err", err)
		http.Error(w, "Error stat blob", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)
}

func (s *server) namedDownloadHandler(w http.ResponseWriter, r *http.Request, hash string, st *blobStore) {
	filename := r.PathValue("filename")
	slog.Info("serving blob", "hash", hash, "filename", filename)
	s.serveBlob(w, r, filename, hash, st)
}

// setRetentionHandler is the explicit owner action to change a blob's expiry.
// It requires a matching Tie-Owner token when the blob is already owned; an
// unowned blob is claimed by the first token presented. Unlike upload, it may
// both shorten and extend the retention.
func (s *server) setRetentionHandler(w http.ResponseWriter, r *http.Request, hash string, st *blobStore) {
	token := r.Header.Get("Tie-Owner")
	if !st.retention.authorized(hash, token) {
		http.Error(w, "Forbidden: owner token required", http.StatusForbidden)
		return
	}
	now := time.Now()
	expiresAt, err := parseRetention(r, now)
	if err != nil {
		http.Error(w, "Invalid Tie-Retention: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := st.retention.setRetention(hash, expiresAt, token, now.Unix()); err != nil {
		http.Error(w, "Error saving retention: "+err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprintln(w, "ok")
}

// getRetentionHandler reports a blob's current expiry. A blob absent from the
// index is permanent. The owner token hash is never returned.
func (s *server) getRetentionHandler(w http.ResponseWriter, r *http.Request, hash string) {
	resp := struct {
		ExpiresAt int64 `json:"expires_at"`
		HasOwner  bool  `json:"has_owner"`
	}{}
	if st, found := s.findBlob(hash); found {
		if e, ok := st.retention.get(hash); ok {
			resp.ExpiresAt = e.ExpiresAt
			resp.HasOwner = e.OwnerTokenHash != ""
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error("encoding retention response", "err", err)
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "init-branch":
			os.Exit(initBranchMain(os.Args[2:]))
		case "drain":
			os.Exit(drainMain(os.Args[2:]))
		}
	}
	flags := daemon.ParseFlags("tie-filehost", "tie-filehost.toml", `Content-addressed file server
-----------------------------
Configuration (data path, listen address, TLS) is read from a TOML file.
TLS is normally terminated by a reverse proxy: run Insecure on localhost, or
set CertFile/KeyFile to serve HTTPS directly.
`)

	cfg := defaultConfig()
	if err := daemon.LoadConfig(flags.ConfigPath, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}

	cleanup := daemon.SetupLogging("tie-filehost", cfg.LogFile, cfg.LogLevel)
	defer cleanup()

	if cfg.BlobPath == "" && len(cfg.BlobPaths) == 0 {
		slog.Error("please provide a BlobPath or BlobPaths in the config file")
		os.Exit(1)
	}

	var reapInterval time.Duration
	if cfg.ReapInterval != "" {
		var err error
		if reapInterval, err = time.ParseDuration(cfg.ReapInterval); err != nil {
			slog.Error("invalid ReapInterval", "err", err)
			os.Exit(1)
		}
	}

	authStore, errAuth := auth.BuildStore(configUsers(cfg.Users), cfg.AnonymousAccess, auth.RoleWrite)
	if errAuth != nil {
		slog.Error("invalid users or AnonymousAccess in config", "err", errAuth)
		os.Exit(1)
	}

	scrubInterval, errScrub := parseIntervalDefault(cfg.ScrubInterval, 0)
	if errScrub != nil {
		slog.Error("invalid ScrubInterval", "err", errScrub)
		os.Exit(1)
	}
	usageInterval, errUsage := parseIntervalDefault(cfg.UsageScanInterval, defaultUsageScanInterval)
	if errUsage != nil {
		slog.Error("invalid UsageScanInterval", "err", errUsage)
		os.Exit(1)
	}

	srv := &server{}
	if err := srv.initStores(cfg); err != nil {
		slog.Error("configuring blob stores", "err", err)
		os.Exit(1)
	}
	srv.stats.reapInterval, srv.stats.reapDryRun = reapInterval, cfg.ReapDryRun
	for _, st := range srv.stores {
		slog.Info("blob store", "name", st.name, "branches", len(st.branches),
			"policy", st.policy, "defaultRetention", st.defaultRetention)
		for _, b := range st.branches {
			slog.Info("branch", "store", st.name, "id", b.id, "path", b.path, "mode", b.mode, "online", b.online)
		}
	}
	if off := srv.offlineBranches(); len(off) > 0 {
		slog.Warn("offline branches: the reaper will not sweep until every branch is back", "branches", off)
	}

	if cfg.CachePath != "" {
		maxBytes := int64(cfg.CacheSizeGB * 1024 * 1024 * 1024)
		if maxBytes <= 0 {
			maxBytes = 1 << 30 // 1 GiB default when CacheSizeGB is unset/zero
		}
		var errCache error
		srv.stats.cacheMaxBytes = maxBytes
		if srv.cache, errCache = newBlobCache(filepath.Clean(cfg.CachePath), maxBytes); errCache != nil {
			slog.Error("initializing blob cache", "err", errCache)
			os.Exit(1)
		}
		slog.Info("blob cache enabled", "path", cfg.CachePath, "size_gb", cfg.CacheSizeGB)
	}

	router := http.NewServeMux()
	srv.routes(router, authStore)

	maxConcurrent := cfg.MaxConcurrentRequests
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentRequests
	}
	maxBodyBytes := int64(cfg.MaxRequestBytesMB) * 1024 * 1024
	if maxBodyBytes <= 0 {
		maxBodyBytes = int64(defaultMaxRequestBytesMB) * 1024 * 1024
	}
	handler := limitMiddleware(router, maxConcurrent, maxBodyBytes)

	startReaper(reapInterval, cfg.ReapDryRun, srv)
	startUsageScans(usageInterval, srv)
	if scrubInterval > 0 {
		bw := cfg.ScrubBandwidthMB
		if bw == 0 {
			bw = defaultScrubBandwidthMB
		}
		srv.scrub = newScrubber(srv, scrubInterval, bw)
		srv.scrub.start()
		slog.Info("scrub enabled", "interval", scrubInterval, "bandwidthMB", bw)
	}

	if err := serve(handler, cfg); err != nil {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}

// serve binds the configured address and serves the router on it.
//
// Bind before announcing it. http.ListenAndServe logs and then binds, so a port
// already in use — the usual upgrade mistake, the old filehost still holding
// 1162 while the new one is restarted every few seconds — printed "listening"
// anyway, and the operator was left reading a log that claimed a server existed
// while every connection was refused. Here the log line only appears once the
// socket is open, and names the address the socket actually got.
func serve(router http.Handler, cfg FilehostConfig) error {
	if !cfg.Insecure && (cfg.CertFile == "" || cfg.KeyFile == "") {
		return errors.New("set CertFile and KeyFile in the config file, or set Insecure = true")
	}
	ln, err := net.Listen("tcp", cfg.ListenOn)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.ListenOn, err)
	}
	if cfg.Insecure {
		slog.Info("listening", "addr", "http://"+ln.Addr().String())
		return http.Serve(ln, router)
	}
	slog.Info("listening", "addr", "https://"+ln.Addr().String())
	return http.ServeTLS(ln, router, cfg.CertFile, cfg.KeyFile)
}
