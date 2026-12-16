package webservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/uidbz/tie/auth"
	"github.com/uidbz/tie/internal/procstats"
	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/tiedb"
	"github.com/uidbz/tie/version"
)

type Webservice struct {
	Config WebserviceConfig
	mux    *http.ServeMux
	// handlers maps a request id to its handler and access level. Registering
	// a request states its access, so a new request cannot fall out of a
	// separate read/write table (§7.5).
	handlers map[string]registration
	db       *tiedb.TieTree
	// sem bounds how many requests run concurrently. A nil channel means no
	// ceiling. Each request acquires a slot before Reply and releases it after.
	sem chan struct{}
}

type WebserviceConfig struct {
	ListenOn string
	Insecure bool
	CertFile string
	KeyFile  string
	DbPath   string

	// LocalDir, when non-empty, switches collection resolution to a single
	// directory: every collection id X resolves to <LocalDir>/X.tie and the
	// request's namespace is ignored. It is used by the in-process (network-free)
	// transport that opens one .tie database directly; a server never sets it.
	LocalDir string

	// DisableLocking turns off the advisory exclusive lock a collection takes on
	// its .tie file when it is loaded. Locking keeps a running server and a
	// direct `tie -f` invocation (or two servers) from writing the same file at
	// once. Turn it off only on a filesystem where flock is unavailable or
	// unreliable (some network mounts).
	DisableLocking bool

	// ReadOnly opens the database for reading only: no writer goroutine, no
	// advisory lock, and write requests are refused. It is the direct-mode
	// reader that can run beside a live writer (e.g. a mount). Reads are a
	// snapshot of the file at load time.
	ReadOnly bool

	// Auth resolves each request's role from its Basic Auth credentials and gates
	// read vs write operations. Access management is done by populating it from
	// the server's config file; it is read-only at runtime.
	Auth *auth.Store

	// MaxRequestBytes caps the body of a single request. Restore batches are
	// legitimately large, so the default is generous; the point is that the
	// limit exists at all, because the body is read whole before it is parsed.
	// Zero selects defaultMaxRequestBytes.
	MaxRequestBytes int64

	// ReverseRelations restricts which relations (value1) collections index in
	// reverse. Empty/nil indexes every relation (the original behavior). Set it
	// to just the relations queried in reverse to cut association memory roughly
	// in half on metadata-heavy stores. Acts as the default for collections with
	// no CollectionReverseRelations override.
	ReverseRelations []string

	// CollectionReverseRelations pins the reverse-relation set for specific
	// (namespace, collection) pairs, overriding ReverseRelations. A pair listed
	// here indexes exactly its relations in reverse; unlisted collections use the
	// default. Applied at collection load time, so changes require a restart.
	CollectionReverseRelations []CollectionReverseRelations

	// LoadMemoryLimitMB is a soft heap ceiling (GOMEMLIMIT semantics) applied
	// while a collection is loaded from disk, bounding the peak a relaxed load
	// pacer can otherwise reach on a small machine. 0 = runtime default.
	LoadMemoryLimitMB int

	// DisableSearchCache turns off the per-collection free-text search corpus
	// cache. Searches still work, but each one rebuilds the corpus from the
	// in-memory index. Use it on a memory-constrained host.
	DisableSearchCache bool

	// SearchCacheMaxMB bounds the free-text search corpus per collection.
	// 0 selects the built-in 64 MiB default.
	SearchCacheMaxMB int

	// MaxConcurrentRequests caps how many requests execute simultaneously.
	// Zero or negative means unbounded. tiedb is concurrency-safe, so this is a
	// load-shedding knob, not a correctness requirement.
	MaxConcurrentRequests int
}

// CollectionReverseRelations overrides the reverse-relation set for one
// collection. Relations lists the value1 relations that collection indexes in
// reverse (replacing the WebserviceConfig.ReverseRelations default for it).
type CollectionReverseRelations struct {
	Namespace  string
	Collection string
	Relations  []string
}

// NewWebservice builds an empty service: it knows no request types until they
// are registered on it (api.RegisterAll installs the tie protocol).
func NewWebservice(config WebserviceConfig) *Webservice {
	ws := &Webservice{}
	ws.mux = http.NewServeMux()
	ws.Config = config
	ws.handlers = map[string]registration{}
	ws.db = tiedb.NewDB(true)
	ws.db.SetReadOnly(config.ReadOnly)
	if config.ReadOnly {
		// A read-only reader must be able to open beside a live writer, which
		// holds an exclusive lock; readers therefore take no lock.
		ws.db.SetLocking(false)
	} else {
		ws.db.SetLocking(!config.DisableLocking)
	}
	ws.db.SetDefaultReverseRelations(config.ReverseRelations)
	if config.LoadMemoryLimitMB > 0 {
		ws.db.SetLoadMemoryLimit(int64(config.LoadMemoryLimitMB) * 1024 * 1024)
	}
	if config.DisableSearchCache {
		ws.db.SetSearchCacheBytes(0)
	} else if config.SearchCacheMaxMB > 0 {
		ws.db.SetSearchCacheBytes(int64(config.SearchCacheMaxMB) * 1024 * 1024)
	}
	if len(config.CollectionReverseRelations) > 0 {
		overrides := make(map[tiedb.CollectionKey][]string, len(config.CollectionReverseRelations))
		for _, o := range config.CollectionReverseRelations {
			// The key must equal what collectionKey resolves when the
			// collection is opened. In LocalDir mode the namespace is
			// ignored and the database IS the directory, so a key built from
			// DbPath(namespace) could never match a local collection (#157).
			dir := ws.DbPath(o.Namespace)
			if config.LocalDir != "" {
				dir = config.LocalDir
			}
			overrides[tiedb.CollectionKey{Database: dir, Collection: o.Collection}] = o.Relations
		}
		ws.db.SetReverseRelationsOverrides(overrides)
	}
	ws.db.SetBlobPolicy(tiedb.HexHashBlobPolicy(metadata.IsHexHash))
	if config.MaxConcurrentRequests > 0 {
		ws.sem = make(chan struct{}, config.MaxConcurrentRequests)
	}

	return ws
}

// HandleVersion registers GET /-/version: the running build as JSON, for a
// client that authenticates. The RPC answer is only reachable by a client
// that speaks the envelope and authenticates, so before this an operator
// could identify a live filehost with curl and not a live triplestore — the
// question that matters when checking whether the fix that just landed is
// the one this box is running. It asks for credentials rather than the read
// role: a filehost that grants anonymous read (its blobs are open to the
// runner) would otherwise publish its build string to the internet too.
func (ws *Webservice) HandleVersion(serverName string) {
	h := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := version.WriteJSON(w, serverName); err != nil {
			slog.Error("version endpoint: writing build info", "err", err)
		}
	}
	if ws.Config.Auth != nil {
		h = ws.Config.Auth.RequireAuthenticated(h)
	}
	ws.mux.HandleFunc("GET /-/version", h)
}

// AdminStatsReply is the triplestore's GET /-/admin/stats body: the process
// and every loaded collection. Fields are only ever added.
type AdminStatsReply struct {
	Server   string            `json:"server"`
	Time     string            `json:"time"`
	Process  procstats.Process `json:"process"`
	Requests AdminRequestStats `json:"requests"`
	// Collections lists the collections loaded since start-up (collections
	// load on first use; one never opened is not listed).
	Collections []tiedb.CollectionStats `json:"collections"`
}

// AdminRequestStats describes request concurrency.
type AdminRequestStats struct {
	// MaxConcurrent is the MaxConcurrentRequests ceiling (0 = unbounded).
	MaxConcurrent int `json:"max_concurrent"`
	// InFlight is how many requests hold a slot right now (only counted when
	// there is a ceiling).
	InFlight int `json:"in_flight"`
}

// HandleAdminStats registers GET /-/admin/stats, the read-only state an admin
// view polls: process memory and uptime, request concurrency, and per loaded
// collection its entry and record counts, file size, free slots, write queue
// and caches (tiedb.CollectionStats). It needs the admin role: it names every
// collection. Reading it takes no collection lock longer than a counter read.
func (ws *Webservice) HandleAdminStats(serverName string) {
	h := func(w http.ResponseWriter, r *http.Request) {
		rep := AdminStatsReply{
			Server:      serverName,
			Time:        time.Now().UTC().Format(time.RFC3339),
			Process:     procstats.Snapshot(serverName),
			Requests:    AdminRequestStats{MaxConcurrent: cap(ws.sem), InFlight: len(ws.sem)},
			Collections: ws.db.CollectionStats(),
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			slog.Error("admin stats endpoint: writing reply", "err", err)
		}
	}
	if ws.Config.Auth != nil {
		h = ws.Config.Auth.Require(auth.AccessAdmin, h)
	}
	ws.mux.HandleFunc("GET /-/admin/stats", h)
}

// ListenAndServe serves the API until the process is asked to stop. It returns
// an error rather than exiting: whether a failure kills the process is main's
// call (cmd/tie-triplestore), not a library's. On SIGINT/SIGTERM it drains
// in-flight handlers, closes the DB, and returns nil.
func (ws *Webservice) ListenAndServe(routes func(*http.ServeMux)) error {
	routes(ws.mux)

	if !ws.Config.Insecure && (ws.Config.CertFile == "" || ws.Config.KeyFile == "") {
		return errors.New("set CertFile and KeyFile in the config file, or set Insecure = true")
	}

	srv := &http.Server{Addr: ws.Config.ListenOn, Handler: ws.mux}

	// On SIGINT/SIGTERM, stop accepting connections and let in-flight handlers
	// finish (so any write they enqueue is captured), THEN close the DB. Ordering
	// matters: closing the DB before draining handlers could drop a request's
	// write that had not yet reached the writer's queue.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		slog.Info("shutting down: draining requests and syncing DB")
		if err := srv.Shutdown(context.Background()); err != nil {
			slog.Error("HTTP shutdown error", "err", err)
		}
		ws.Close()
	}()

	// Bind before announcing it. ListenAndServe logs and then binds, so a port
	// already in use still printed "listening" and left the caller staring at a
	// server that was never there — the example's error was unchecked, and the
	// log said it had worked.
	ln, err := net.Listen("tcp", ws.Config.ListenOn)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", ws.Config.ListenOn, err)
	}
	if ws.Config.Insecure {
		slog.Info("listening", "addr", "http://"+ln.Addr().String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("listening on %s: %w", ws.Config.ListenOn, err)
		}
		return nil
	}
	slog.Info("listening", "addr", "https://"+ln.Addr().String())
	if err := srv.ServeTLS(ln, ws.Config.CertFile, ws.Config.KeyFile); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("listening on %s: %w", ws.Config.ListenOn, err)
	}
	return nil
}

// Close flushes and closes every collection's disk writer. Call it on shutdown
// (e.g. from a SIGTERM handler) so the server durably persists its tail of
// writes rather than relying on the kernel to flush the page cache after exit.
func (ws *Webservice) Close() {
	ws.db.Close()
}

// AccessFor classifies a request id as read or write from how it was
// registered. An unknown id defaults to write (fail-safe), so a request that was
// never registered cannot be reached with read-only credentials.
func (ws *Webservice) AccessFor(reqName string) auth.Access {
	if reg, ok := ws.handlers[reqName]; ok {
		return reg.access
	}
	return auth.AccessWrite
}

// register installs a request type. Register and RegisterStream are the
// type-safe front ends; this is the shared part.
func (ws *Webservice) register(id string, reg registration) {
	if ws.handlers == nil {
		ws.handlers = map[string]registration{}
	}
	ws.handlers[id] = reg
}

// ErrCollectionNotFound is returned by the read-path collection resolution
// when the collection does not exist. Reads must not create collections:
// any read-role caller (anonymous by default) could otherwise mint an
// unbounded number of them — a file, directory, writer goroutine and
// channel buffers per name — just by querying random names.
var ErrCollectionNotFound = errors.New("collection not found")

// ErrInvalidName marks a request-supplied namespace or collection id that the
// name pattern rejects. It reaches the HTTP layer as 400 rather than 500, so a
// client bug or an attack is distinguishable from a server fault in logs and
// monitoring.
var ErrInvalidName = errors.New("invalid namespace/collection name")

// defaultMaxRequestBytes caps a request body when the config does not. A body
// is held whole in memory before it is parsed, so the cap has to exist; it is
// generous because a Batch (restore, repair) legitimately carries many ops.
const defaultMaxRequestBytes = 256 << 20

func (ws *Webservice) maxRequestBytes() int64 {
	if ws.Config.MaxRequestBytes > 0 {
		return ws.Config.MaxRequestBytes
	}
	return defaultMaxRequestBytes
}

// statusForError maps an application error to an HTTP status. Application
// errors used to be answered as 200 with Success:false, which leaves curl,
// proxies and monitoring blind to them (§4.15).
func statusForError(err error) int {
	switch {
	case errors.Is(err, ErrCollectionNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrInvalidName):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// answerError writes an application error with a real status code and the JSON
// ReplyStatus body the client decodes, so the message still reaches it.
func answerError(w http.ResponseWriter, status int, prepend string, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, ErrorToJsonString(prepend, err))
}

// collectionNamePattern bounds namespace and collection ids to name-safe
// characters. Both arrive straight from the request and are used to build
// filesystem paths (DbPath join + "<collection>.tie"); without this,
// Namespace: "../../home/x" creates or appends .tie files anywhere the
// service user can write, and Drop deletes them.
var collectionNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validCollectionName(s string) bool { return collectionNamePattern.MatchString(s) }

// ValidCollectionName reports whether s is a name-safe collection id. It is the
// same pattern a server applies to request-supplied names; direct mode uses it
// to keep an `In(name)` (or a config entry) from naming an unintended path.
func ValidCollectionName(s string) bool { return validCollectionName(s) }

func (ws *Webservice) DbPath(namespace string) string {
	return filepath.Join(ws.Config.DbPath, namespace)
}

// collectionKey validates the request-supplied namespace and collection id
// and builds the tiedb key. This is the single validation point for every
// request-supplied collection name.
//
// In LocalDir mode the namespace is ignored (it names a directory on a server,
// which a direct .tie-file open does not have) while the collection id is
// still validated: it is the file's basename without ".tie".
func (ws *Webservice) collectionKey(namespace, collection string) (tiedb.CollectionKey, error) {
	if ws.Config.LocalDir != "" {
		if !validCollectionName(collection) {
			return tiedb.CollectionKey{}, fmt.Errorf("%w %q", ErrInvalidName, collection)
		}
		return tiedb.CollectionKey{Database: ws.Config.LocalDir, Collection: collection}, nil
	}
	if !validCollectionName(namespace) || !validCollectionName(collection) {
		return tiedb.CollectionKey{}, fmt.Errorf("%w %q/%q", ErrInvalidName, namespace, collection)
	}
	return tiedb.CollectionKey{Database: ws.DbPath(namespace), Collection: collection}, nil
}

// GetCollection resolves a request's collection. Write requests may create
// it; read requests only ever look it up, and get ErrCollectionNotFound for
// an absent one (handlers answer that like an empty collection).
func (ws *Webservice) GetCollection(namespace, collection string, writable bool) (*tiedb.Collection, error) {
	key, err := ws.collectionKey(namespace, collection)
	if err != nil {
		return nil, err
	}
	if writable {
		col, err := ws.db.TryGetCollection(key)
		if err != nil {
			return nil, err
		}
		return col, nil
	}
	col, ok := ws.db.LookupCollection(key)
	if !ok {
		return nil, ErrCollectionNotFound
	}
	if err := col.Err(); err != nil {
		return nil, err
	}
	return col, nil
}

func (ws *Webservice) DropCollection(namespace, collection string) error {
	key, err := ws.collectionKey(namespace, collection)
	if err != nil {
		return err
	}

	return ws.db.DropCollection(key)
}

func (ws *Webservice) RequestHandler(w http.ResponseWriter, r *http.Request) {
	// The body is read whole before it is parsed, so it must be capped: one
	// oversized request used to be enough to exhaust memory (§4.15).
	r.Body = http.MaxBytesReader(w, r.Body, ws.maxRequestBytes())
	raw_data, errRead := io.ReadAll(r.Body)
	r.Body.Close()
	reqName := r.PathValue("request")
	slog.Info("request", "from", r.RemoteAddr, "request", reqName)

	if ok, status := ws.Config.Auth.Authorize(r, ws.AccessFor(reqName)); !ok {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
		}
		http.Error(w, http.StatusText(status), status)
		slog.Warn("access denied", "from", r.RemoteAddr, "request", reqName, "status", status)
		return
	}
	username, _, _ := r.BasicAuth()

	if errRead != nil {
		slog.Warn("reading request body", "from", r.RemoteAddr, "request", reqName, "err", errRead)
		answerError(w, http.StatusRequestEntityTooLarge, "Request body too large:", errRead)
		return
	}

	reg, known := ws.handlers[reqName]
	if known {
		if ws.readOnlyRefused(reg, raw_data) {
			answerError(w, http.StatusForbidden, "Read-only database:", errors.New("write requests are disabled"))
			return
		}
		// Write requests may create the collection; reads only look it up.
		writable := reg.access == auth.AccessWrite
		env := &Environment{username, func(ns, col string) (*tiedb.Collection, error) {
			return ws.GetCollection(ns, col, writable)
		}, ws}
		ws.serve(reg, env, raw_data, w)
		return
	}

	// An unknown request id used to answer 200 with an empty body, which the
	// client then failed to JSON-decode.
	slog.Warn("unrecognized request", "from", r.RemoteAddr, "request", reqName)
	answerError(w, http.StatusNotFound, "Unknown request:", fmt.Errorf("%q", reqName))
}

// SetReadOnlyGuard marks a write-classified request as safe to run against a
// read-only database when guard(raw) returns true. It is called during
// registration (single-threaded), so the registry map needs no lock.
func (ws *Webservice) SetReadOnlyGuard(id string, guard func(raw []byte) bool) {
	reg, ok := ws.handlers[id]
	if !ok {
		return
	}
	reg.readOnlyGuard = guard
	ws.handlers[id] = reg
}

// readOnlyAllowed reports whether a write-classified request may run against a
// read-only database. Only CheckIndex (without Repair) opts in.
func readOnlyAllowed(reg registration, raw []byte) bool {
	return reg.readOnlyGuard != nil && reg.readOnlyGuard(raw)
}

// serve runs a registered handler under the configured concurrency ceiling.
func (ws *Webservice) serve(reg registration, env *Environment, raw []byte, w http.ResponseWriter) {
	// The handler decodes into a fresh request value, so concurrent requests
	// never share mutable state. The HTTP server already runs each request on
	// its own goroutine; the in-process transport may call concurrently too.
	if ws.sem != nil {
		ws.sem <- struct{}{}
		defer func() { <-ws.sem }()
	}
	reg.serve(env, raw, w)
}

// localEnv builds the environment an in-process request runs with. Local mode
// has no credentials: access is governed by filesystem permissions on the .tie
// file. The registered access level still decides whether a collection may be
// created, so a read cannot mint one — the same rule the HTTP handler applies.
func (ws *Webservice) localEnv(access auth.Access) *Environment {
	writable := access == auth.AccessWrite
	return &Environment{
		Username: "local",
		Collection: func(namespace, collection string) (*tiedb.Collection, error) {
			return ws.GetCollection(namespace, collection, writable)
		},
		Webservice: ws,
	}
}

// localResponseWriter adapts an io.Writer to http.ResponseWriter so the shared
// handler registry can answer without an HTTP server. Status defaults to 200,
// matching net/http: a handler that only writes a body succeeds.
type localResponseWriter struct {
	header http.Header
	w      io.Writer
	status int
	wrote  bool
}

func newLocalResponseWriter(w io.Writer) *localResponseWriter {
	return &localResponseWriter{header: http.Header{}, w: w}
}

func (l *localResponseWriter) Header() http.Header { return l.header }

func (l *localResponseWriter) WriteHeader(code int) {
	if l.status == 0 {
		l.status = code
	}
}

func (l *localResponseWriter) Write(p []byte) (int, error) {
	if l.status == 0 {
		l.status = http.StatusOK
	}
	if len(p) > 0 {
		l.wrote = true
	}
	return l.w.Write(p)
}

func (l *localResponseWriter) Status() int {
	if l.status == 0 {
		return http.StatusOK
	}
	return l.status
}

// readOnlyRefused is the one read-only gate the HTTP path and both in-process
// paths run (#155): write-classified requests are blocked unless a registered
// guard says this particular one is safe (e.g. CheckIndex without Repair).
func (ws *Webservice) readOnlyRefused(reg registration, raw []byte) bool {
	return ws.Config.ReadOnly && reg.access == auth.AccessWrite && !readOnlyAllowed(reg, raw)
}

// dispatchDenial is a refusal prepareDispatch decided on: the status code,
// and the message split the way answerError wants it (prepend + detail) so
// the two in-process entry points answer identically.
type dispatchDenial struct {
	status  int
	prepend string
	detail  string
}

// prepareDispatch is the one set of checks every in-process request shares
// (#155): known request id, the same request-size cap the HTTP path enforces
// with MaxBytesReader (#149), and the read-only write block.
func (ws *Webservice) prepareDispatch(reqID string, raw []byte) (reg registration, denial *dispatchDenial) {
	reg, known := ws.handlers[reqID]
	if !known {
		return registration{}, &dispatchDenial{
			status:  http.StatusNotFound,
			prepend: "Unknown request:",
			detail:  fmt.Sprintf("%q", reqID),
		}
	}
	if int64(len(raw)) > ws.maxRequestBytes() {
		return registration{}, &dispatchDenial{
			status:  http.StatusRequestEntityTooLarge,
			prepend: "Request too large:",
			detail:  fmt.Sprintf("body of %d bytes exceeds the %d byte limit", len(raw), ws.maxRequestBytes()),
		}
	}
	if ws.readOnlyRefused(reg, raw) {
		return registration{}, &dispatchDenial{
			status:  http.StatusForbidden,
			prepend: "Read-only database:",
			detail:  "write requests are disabled",
		}
	}
	return reg, nil
}

// answerPanicLocal turns a recovered panic into the 500 answer net/http would
// give the same request. Without recovery a corrupt file — tiedb.loadPass
// panics on read errors — kills the CLI process and its Close never runs
// (#149). The stack goes to the log; a body is only written when none has
// started, since an error cannot be appended to a half-written reply.
func answerPanicLocal(lw *localResponseWriter, reqID string, rec any) {
	slog.Error("panic in in-process handler", "request", reqID, "panic", rec,
		"stack", string(debug.Stack()))
	if !lw.wrote {
		answerError(lw, http.StatusInternalServerError, "Internal error:", fmt.Errorf("panic: %v", rec))
	} else {
		lw.status = http.StatusInternalServerError
	}
}

// recoverLocal is answerPanicLocal wired to recover(); it must be the
// directly deferred function for recover to stop the panic.
func recoverLocal(lw *localResponseWriter, reqID string) {
	if rec := recover(); rec != nil {
		answerPanicLocal(lw, reqID, rec)
	}
}

// Dispatch serves one registered request without HTTP. It writes the reply
// body to w and returns the status code the HTTP handler would have used.
//
// Authentication is deliberately absent: an in-process caller already has the
// .tie file open. The request's registered access level is still honored for
// collection creation, so reads never create one. Like the HTTP path, the
// request size is capped and a panicking handler is answered as a 500 rather
// than unwinding the caller's goroutine (#149).
func (ws *Webservice) Dispatch(reqID string, raw []byte, w io.Writer) (status int) {
	lw := newLocalResponseWriter(w)
	// LIFO: recoverLocal runs first, then the status is read back from the
	// writer — a recovered panic still reports the 500 it answered with.
	defer func() { status = lw.Status() }()
	defer recoverLocal(lw, reqID)
	reg, denial := ws.prepareDispatch(reqID, raw)
	if denial != nil {
		answerError(lw, denial.status, denial.prepend, errors.New(denial.detail))
		return lw.Status()
	}
	ws.serve(reg, ws.localEnv(reg.access), raw, lw)
	return lw.Status()
}

// DispatchStream serves a streaming request in-process. started reports
// whether the handler wrote any body byte: when false, err is a pre-body
// failure the caller should report as a status error rather than hand to a
// consumer expecting triples. The request size is capped and panics become
// 500s, as on the HTTP path (#149); a half-delivered body stays half-delivered
// (started=true) with the error alongside it, because a running handler
// cannot be interrupted mid-call without a context-aware engine API.
func (ws *Webservice) DispatchStream(ctx context.Context, reqID string, raw []byte, w io.Writer) (started bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	reg, denial := ws.prepareDispatch(reqID, raw)
	if denial != nil {
		return false, &StatusError{
			Status:  denial.status,
			Request: reqID,
			Message: denial.prepend + " " + denial.detail,
		}
	}
	env := ws.localEnv(reg.access)
	if reg.stream == nil {
		// The non-stream fallback buffers the JSON reply: an error body must
		// not be pushed at a consumer expecting stream records, and the JSON
		// carries the handler's real message — answering with only
		// http.StatusText threw that away (#155).
		var body bytes.Buffer
		lw := newLocalResponseWriter(&body)
		defer func() {
			if rec := recover(); rec != nil {
				answerPanicLocal(lw, reqID, rec)
				started = false // nothing reached the consumer: the body stayed buffered
				err = &StatusError{
					Status:  lw.Status(),
					Request: reqID,
					Message: fmt.Sprintf("panic: %v", rec),
				}
			}
		}()
		ws.serve(reg, env, raw, lw)
		if lw.Status() >= 300 {
			return false, &StatusError{
				Status:  lw.Status(),
				Request: reqID,
				Message: streamFallbackMessage(body.Bytes(), lw.Status()),
			}
		}
		if _, cerr := io.Copy(ctxWriter{ctx: ctx, w: w}, bytes.NewReader(body.Bytes())); cerr != nil {
			return body.Len() > 0, cerr
		}
		return body.Len() > 0, nil
	}
	tw := &trackingWriter{w: ctxWriter{ctx: ctx, w: w}}
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("panic in in-process stream handler", "request", reqID, "panic", rec,
				"stack", string(debug.Stack()))
			started = tw.wrote
			err = &StatusError{
				Status:  http.StatusInternalServerError,
				Request: reqID,
				Message: fmt.Sprintf("panic: %v", rec),
			}
		}
	}()
	if ws.sem != nil {
		ws.sem <- struct{}{}
		defer func() { <-ws.sem }()
	}
	if err := reg.stream(env, raw, tw); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tw.wrote, ctxErr
		}
		return tw.wrote, &StatusError{
			Status:  statusForError(err),
			Request: reqID,
			Message: err.Error(),
		}
	}
	return tw.wrote, nil
}

// streamFallbackMessage pulls the handler's own error text out of the JSON
// error body the non-stream fallback buffered; StatusText is only the last
// resort when that body is not a decodable error reply (#155).
func streamFallbackMessage(body []byte, status int) string {
	var rs ReplyStatus
	if err := json.Unmarshal(body, &rs); err == nil && rs.Message != "" {
		return rs.Message
	}
	return http.StatusText(status)
}

// ctxWriter stops a long stream once its context is cancelled. The underlying
// tiedb walk is not interruptible mid-call, but it stops at the next record.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

// trackingWriter records whether a stream handler wrote any body byte.
type trackingWriter struct {
	w     io.Writer
	wrote bool
}

func (t *trackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.wrote = true
	}
	return t.w.Write(p)
}

func ErrorToJsonString(prepend string, err error) string {
	msg := ReplyStatus{
		Success: false,
		Message: prepend + " " + err.Error(),
	}
	json_reply, err := json.Marshal(msg)

	if err != nil {
		// Marshal of ReplyStatus cannot realistically fail; if it does, the
		// fallback still has to be JSON the client can decode (the old one was
		// `["Success": false, ...]`, which is not JSON at all).
		fallback, _ := json.Marshal(ReplyStatus{
			Success: false,
			Message: "Internal error: " + err.Error(),
		})
		return string(fallback)
	}

	return string(json_reply)
}
