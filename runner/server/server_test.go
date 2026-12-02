package server

// The assembled server, end to end: real handlers, real scheduler,
// fake store and fake container runtime. These tests pin the HTTP
// contract the frozen route table promises.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/deploy"
	"github.com/uidbz/tie/runner/dispatch"
	"github.com/uidbz/tie/runner/executor"
	"github.com/uidbz/tie/runner/fleet"
	"github.com/uidbz/tie/runner/images"
	"github.com/uidbz/tie/runner/pipeline"
	"github.com/uidbz/tie/runner/scheduler"
	"github.com/uidbz/tie/runner/sec"
	"github.com/uidbz/tie/runner/service"
	"github.com/uidbz/tie/runner/store"
)

// fakeLocal runs jobs in memory: instant success, or a delay that Stop
// (and ctx cancel) cut short.
type fakeLocal struct {
	delay time.Duration

	mu      sync.Mutex
	stopped map[string]*stopOnce
}

type stopOnce struct {
	once sync.Once
	ch   chan struct{}
}

func (f *fakeLocal) Run(ctx context.Context, job *api.JobStatus, opts executor.RunOptions) executor.ExitInfo {
	name := executor.ContainerName(job.Handler)
	so := &stopOnce{ch: make(chan struct{})}
	f.mu.Lock()
	if f.stopped == nil {
		f.stopped = map[string]*stopOnce{}
	}
	f.stopped[name] = so
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.stopped, name)
		f.mu.Unlock()
	}()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
		case <-so.ch:
		}
	}
	return executor.ExitInfo{}
}

func (f *fakeLocal) Stop(containerName string) error {
	f.mu.Lock()
	so := f.stopped[containerName]
	f.mu.Unlock()
	if so == nil {
		return fmt.Errorf("no container %s", containerName)
	}
	so.once.Do(func() { close(so.ch) })
	return nil
}

type harnessCfg struct {
	images       []images.Image
	backends     []string
	capabilities []string
	scheduleCnt  int
	totalCPU     int
	delay        time.Duration
	joinToken    string
	seedURL      string
	extDir       string
	hostConfig   func(*api.FleetHost) any
	dockerBin    string
	filehost     string
	statsTimeout time.Duration
}

type harness struct {
	t        *testing.T
	srv      *httptest.Server
	st       *store.Fake
	sched    *scheduler.Manager
	images   *images.Registry
	fleetReg *fleet.Registry
	local    *fakeLocal
	svc      *service.Manager
	certs    *sec.CertManager

	reloads    int
	certPath   string
	keyPath    string
	filehost   string
	storeName  string
	adminToken string
	extDir     string
	backends   []string
}

func newHarness(t *testing.T, cfg harnessCfg) *harness {
	t.Helper()
	h := &harness{t: t, adminToken: "admintok", storeName: "tie", extDir: cfg.extDir, filehost: cfg.filehost,
		backends: append([]string(nil), cfg.backends...)}
	if cfg.extDir == "" {
		cfg.extDir = t.TempDir()
		h.extDir = cfg.extDir
	}
	h.st = store.NewFake()
	h.local = &fakeLocal{delay: cfg.delay}
	h.images = images.New(func([]images.Image) error { return nil }, cfg.images...)
	h.fleetReg = fleet.Load(filepath.Join(t.TempDir(), "fleet-registry.json"))
	h.certs = &sec.CertManager{}
	h.svc = service.New(service.Config{
		Images: h.images, Bin: "docker-does-not-exist",
		ExtDir: cfg.extDir, Ports: service.NewPortPool(3000, 3100),
	})

	if cfg.totalCPU == 0 {
		cfg.totalCPU = 4
	}
	caps := cfg.capabilities
	if caps == nil {
		caps = []string{"CPUv1"}
	}

	var srv *Server
	pipe := pipeline.New(pipeline.Config{
		Store:        h.st,
		Filehost:     cfg.filehost,
		StoreName:    h.storeName,
		SubmitJob:    func(req api.JobRequest, dm string) (*api.JobStatus, error) { return srv.submitJob(req, dm) },
		CancelJob:    func(id string) error { return srv.d.Sched.Cancel(id) },
		ValidateStep: func(req api.JobRequest) error { return srv.validateJobRequest(req) },
	})
	h.sched = scheduler.New(scheduler.Config{
		Local: h.local, Store: h.st,
		TotalCPU: cfg.totalCPU, TotalRAMMB: 8192,
		ResolveSpec: func(jt string) (executor.Spec, bool) {
			if jt == "CPUv1" {
				return executor.Spec{CPU: 1, RAMMB: 512}, true
			}
			return executor.Spec{}, false
		},
		OnFinished: pipe.JobFinished,
	})

	srv = New(Deps{
		Store: h.st, Sched: h.sched, Pipe: pipe, Svc: h.svc,
		Images: h.images, Auth: &sec.Auth{}, Certs: h.certs,
		Fleet: h.fleetReg,
		Dispatch: &dispatch.Router{
			Capabilities: func() []string { return caps },
			Backends:     func() []string { return h.backends },
			ResolveSpec:  h.sched.SpecFor,
			CanFit:       h.sched.CanFit,
		},
		Filehost:        func() string { return h.filehost },
		StoreName:       func() string { return h.storeName },
		AdminToken:      func() string { return h.adminToken },
		FleetJoinToken:  func() string { return cfg.joinToken },
		FleetSeed:       func() string { return cfg.seedURL },
		Backends:        func() []string { return h.backends },
		Capabilities:    func() []string { return caps },
		StatsTimeout:    func() time.Duration { return cfg.statsTimeout },
		ScheduleCount:   func() int { return cfg.scheduleCnt },
		ExtDir:          func() string { return cfg.extDir },
		TLSCertPath:     func() string { return h.certPath },
		TLSKeyPath:      func() string { return h.keyPath },
		Version:         "v9.9.9",
		GitCommit:       "abc123",
		BuildDate:       "1970-01-01",
		Reload:          func() error { h.reloads++; return nil },
		BuildHostConfig: cfg.hostConfig,
		Builder: &deploy.Builder{
			Bin:      orElse(cfg.dockerBin, "docker-does-not-exist"),
			Registry: func() string { return "registry.invalid" },
			Filehost: func() string { return h.filehost },
		},
	})
	h.srv = httptest.NewServer(srv.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

func orElse(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func (h *harness) do(method, path, body string, user, pass string) *httptest.ResponseRecorder {
	h.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, rdr)
	if err != nil {
		h.t.Fatal(err)
	}
	// Incoming server requests carry RequestURI (the forwarding paths
	// replay it); http.NewRequest leaves it empty.
	req.RequestURI = req.URL.RequestURI()
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	return rec
}

const goodHash = "0000000000000000000000000000000000000000000000000000000000000abc"

func jobReqJSON(handler string) string {
	return fmt.Sprintf(`{"JobType":"CPUv1","Handler":%q,"InputHash":%q}`, handler, goodHash)
}

// waitFor polls GET /api/status until cond(reply) holds or the deadline
// passes.
func (h *harness) waitFor(jobID string, cond func(*api.JobStatus) bool) *api.JobStatus {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last api.JobStatus
	for time.Now().Before(deadline) {
		rec := h.do(http.MethodGet, "/api/status/"+jobID, "", "", "")
		json.Unmarshal(rec.Body.Bytes(), &last)
		if cond(&last) {
			return &last
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("job %s never reached the expected state (last: %+v)", jobID, last)
	return nil
}

func TestJobLifecycle(t *testing.T) {
	h := newHarness(t, harnessCfg{images: []images.Image{{Name: "tool:v2", DeployKey: "k"}}})

	rec := h.do(http.MethodPost, "/api/run", jobReqJSON("tool:v2"), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("run: %d %s", rec.Code, rec.Body.String())
	}
	var created api.JobStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.JobID == "" || created.DeployManager != h.srv.URL {
		t.Errorf("created job identity: %+v", created)
	}

	h.waitFor(created.JobID, func(j *api.JobStatus) bool { return j.Done })

	rec = h.do(http.MethodGet, "/api/jobs", "", "", "")
	var jobs []*api.JobStatus
	json.Unmarshal(rec.Body.Bytes(), &jobs)
	if len(jobs) != 1 || jobs[0].JobID != created.JobID {
		t.Errorf("jobs list: %+v", jobs)
	}

	rec = h.do(http.MethodGet, "/api/running", "", "", "")
	if rec.Body.String() != "[]\n" {
		t.Errorf("running after completion: %s", rec.Body.String())
	}
	rec = h.do(http.MethodGet, "/api/active", "", "", "")
	var active api.JobStatus
	json.Unmarshal(rec.Body.Bytes(), &active)
	if active.JobID != "" {
		t.Errorf("active when idle: %+v", active)
	}

	// Cancelling a finished job hits the DeployKey gate first (the live
	// record lingers for a week), then 404: nothing queued or running.
	if rec := h.do(http.MethodDelete, "/api/jobs/"+created.JobID, "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("cancel finished job without auth: %d", rec.Code)
	}
	if rec := h.do(http.MethodDelete, "/api/jobs/"+created.JobID, "", "tie", "k"); rec.Code != http.StatusNotFound {
		t.Errorf("cancel finished job: %d", rec.Code)
	}
}

func TestJobValidation(t *testing.T) {
	h := newHarness(t, harnessCfg{})

	rec := h.do(http.MethodPost, "/api/run", `{"JobType":"CPUv1","Handler":"tool:v2","InputHash":"short"}`, "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid hash (wrong length)") {
		t.Errorf("short hash: %d %s", rec.Code, rec.Body.String())
	}

	// A job type nobody in the fleet is capable of: dispatch rejects
	// before validation (historic reply: error body, HTTP 200).
	rec = h.do(http.MethodPost, "/api/run", `{"JobType":"GHOST","Handler":"tool:v2","InputHash":"`+goodHash+`"}`, "", "")
	if !strings.Contains(rec.Body.String(), "No suitable backends!") {
		t.Errorf("uncapable type: %d %s", rec.Code, rec.Body.String())
	}
}

func TestJobCancelAuthAndFlow(t *testing.T) {
	h := newHarness(t, harnessCfg{
		delay:  3 * time.Second,
		images: []images.Image{{Name: "slow:latest", DeployKey: "k1"}},
	})

	rec := h.do(http.MethodPost, "/api/run", jobReqJSON("slow:latest"), "", "")
	var created api.JobStatus
	json.Unmarshal(rec.Body.Bytes(), &created)

	// Queued/running: wrong or missing DeployKey must not cancel.
	if rec := h.do(http.MethodDelete, "/api/jobs/"+created.JobID, "", "tie", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("cancel wrong key: %d", rec.Code)
	}
	if rec := h.do(http.MethodDelete, "/api/jobs/"+created.JobID, "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("cancel no auth: %d", rec.Code)
	}

	h.waitFor(created.JobID, func(j *api.JobStatus) bool { return j.Status == api.StatusRunning })

	if rec := h.do(http.MethodDelete, "/api/jobs/"+created.JobID, "", "tie", "k1"); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	j := h.waitFor(created.JobID, func(j *api.JobStatus) bool { return j.Done })
	if j.Status != api.StatusCancelled {
		t.Errorf("final status: %+v", j)
	}
}

func TestQueueAndCapacityEndpoints(t *testing.T) {
	h := newHarness(t, harnessCfg{delay: 2 * time.Second})

	ids := map[string]bool{}
	// Two different handlers: same-handler jobs serialize, same as the
	// real runner.
	for _, handler := range []string{"tool:v2", "other:v1"} {
		rec := h.do(http.MethodPost, "/api/run", jobReqJSON(handler), "", "")
		var c api.JobStatus
		json.Unmarshal(rec.Body.Bytes(), &c)
		ids[c.JobID] = true
	}

	// One runs, one waits (fake local has no capacity limit; both run).
	// Both should show running quickly.
	deadline := time.Now().Add(5 * time.Second)
	var running []*api.JobStatus
	for time.Now().Before(deadline) {
		rec := h.do(http.MethodGet, "/api/running", "", "", "")
		json.Unmarshal(rec.Body.Bytes(), &running)
		if len(running) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(running) != 2 {
		t.Fatalf("expected 2 running jobs, got %d", len(running))
	}

	rec := h.do(http.MethodGet, "/api/active", "", "", "")
	var active api.JobStatus
	json.Unmarshal(rec.Body.Bytes(), &active)
	if !ids[active.JobID] {
		t.Errorf("active job not one of ours: %+v", active)
	}

	rec = h.do(http.MethodGet, "/api/queue", "", "", "")
	if rec.Body.String() != "[]\n" {
		t.Errorf("queue: %s", rec.Body.String())
	}

	rec = h.do(http.MethodGet, "/api/stats?local=true", "", "", "")
	var stats api.JobStats
	json.Unmarshal(rec.Body.Bytes(), &stats)
	if stats.Running != 2 {
		t.Errorf("stats.Running = %d, want 2 (snapshot overlay)", stats.Running)
	}
	if stats.Total != 2 {
		t.Errorf("store stats total: %+v", stats)
	}
}

// A fleet answer has to say what it could not ask. A peer that is down used to
// leave its numbers out with nothing in the reply to say so — the operator found
// out by noticing the fleet looked smaller than it is, after waiting for the
// peer that never answers.
func TestStatsFleetFanOutNamesMissingBackends(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.JobStats{Total: 40, Succeeded: 40, ProdJobs: 40})
	}))
	t.Cleanup(healthy.Close)
	down := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	down.Close() // connection refused from here on

	h := newHarness(t, harnessCfg{
		backends:     []string{down.URL, healthy.URL},
		statsTimeout: 200 * time.Millisecond,
	})
	h.st.UpsertJob(&api.JobStatus{JobID: "local-1", Status: api.StatusDone, Handler: "x:v1"})

	start := time.Now()
	rec := h.do(http.MethodGet, "/api/stats", "", "", "")
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("stats: %d %s", rec.Code, rec.Body.String())
	}
	var reply api.StatsReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Total != 41 {
		t.Errorf("Total = %d, want 41 (this runner's 1 plus the healthy peer's 40): %s", reply.Total, rec.Body.String())
	}
	if len(reply.MissingBackends) != 1 {
		t.Fatalf("MissingBackends = %+v, want the down peer named once", reply.MissingBackends)
	}
	if reply.MissingBackends[0].Backend != down.URL {
		t.Errorf("named %q, want %q", reply.MissingBackends[0].Backend, down.URL)
	}
	if reply.MissingBackends[0].Reason == "" {
		t.Error("the reply names the backend but says nothing about why")
	}
	if elapsed > time.Second {
		t.Errorf("one down backend cost %v; it gets a %v deadline and the fan-out is concurrent",
			elapsed, 200*time.Millisecond)
	}
}

// A runner that lists itself in Backends (the seed in the field did) must not
// have its own numbers added twice: the fan-out drops the entry that is this
// runner, and it is not named as missing — it answered, it is just us.
func TestStatsDoesNotCountTheRunnerItselfTwice(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.JobStats{Total: 40, Succeeded: 40})
	}))
	t.Cleanup(peer.Close)

	h := newHarness(t, harnessCfg{})
	h.st.UpsertJob(&api.JobStatus{JobID: "local-1", Status: api.StatusDone, Handler: "x:v1"})
	// The trailing slash exercises origin normalization: this is the same
	// listener the request arrives on.
	h.backends = []string{h.srv.URL + "/", peer.URL}

	rec := h.do(http.MethodGet, "/api/stats", "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stats: %d %s", rec.Code, rec.Body.String())
	}
	var reply api.StatsReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Total != 41 {
		t.Errorf("Total = %d, want 41 (local 1 + peer 40, not this runner twice): %s", reply.Total, rec.Body.String())
	}
	if len(reply.MissingBackends) != 0 {
		t.Errorf("MissingBackends = %+v; the self entry answered and must not be reported missing", reply.MissingBackends)
	}
}

// local=true asks nothing of the fleet, so there is nothing that could be
// missing — and the answer stays the plain aggregate older clients read.
func TestStatsLocalSkipsTheFanOut(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	down.Close()

	h := newHarness(t, harnessCfg{backends: []string{down.URL}})
	h.st.UpsertJob(&api.JobStatus{JobID: "local-1", Status: api.StatusDone, Handler: "x:v1"})

	rec := h.do(http.MethodGet, "/api/stats?local=true", "", "", "")
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["MissingBackends"]; ok {
		t.Errorf("a local answer carries a fleet report: %s", rec.Body.String())
	}
	var stats api.JobStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Total != 1 {
		t.Errorf("local Total = %d, want 1: %s", stats.Total, rec.Body.String())
	}
}

// TestStatusEmptyOwnerNotForwarded: an internally submitted job carries
// an empty DeployManager. It belongs to this runner; the status forward
// guard must not bounce it to an empty backend URL.
func TestStatusEmptyOwnerNotForwarded(t *testing.T) {
	h := newHarness(t, harnessCfg{})
	h.st.UpsertJob(&api.JobStatus{JobID: "internal-1", Status: api.StatusDone, Handler: "x:v1"})
	rec := h.do(http.MethodGet, "/api/status/internal-1", "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("empty-owner status: %d %s", rec.Code, rec.Body.String())
	}
	var j api.JobStatus
	json.Unmarshal(rec.Body.Bytes(), &j)
	if j.JobID != "internal-1" || j.Status != api.StatusDone {
		t.Errorf("empty-owner status record: %+v", j)
	}
}

// TestCapabilitiesScheduleCount: the capabilities reply reports how many
// recurring schedules the binary evaluates.
func TestCapabilitiesScheduleCount(t *testing.T) {
	h := newHarness(t, harnessCfg{scheduleCnt: 3})
	rec := h.do(http.MethodGet, "/api/capabilities", "", "", "")
	var rep api.CapabilityReply
	json.Unmarshal(rec.Body.Bytes(), &rep)
	if rep.ScheduledJobCount != 3 {
		t.Errorf("ScheduledJobCount = %d, want 3", rep.ScheduledJobCount)
	}
}

// TestStatusUnknownJobIs404 pins that an unknown job ID is a 404 (with
// the not-found record as body), not a 200 record: a 200 made fleet
// lookups pick the first reachable runner and made "not here"
// indistinguishable from a failed job.
func TestStatusUnknownJobIs404(t *testing.T) {
	h := newHarness(t, harnessCfg{})
	rec := h.do(http.MethodGet, "/api/status/nope", "", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown job: status %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}
	var r api.JobStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("404 body is not a JobStatus: %v", err)
	}
	if r.JobID != "nope" || r.ErrorMsg == "" {
		t.Fatalf("not-found record = %+v", r)
	}
}
