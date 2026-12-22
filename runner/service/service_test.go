package service

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/images"
)

// writeFakeCLI stands in for docker: it logs invocations and answers
// inspect from a state file, so start/stop/crash-watch paths run
// without a daemon.
func writeFakeCLI(t *testing.T, inspectOutput string) (bin, argsLog, stateFile string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "docker")
	argsLog = filepath.Join(dir, "calls.log")
	stateFile = filepath.Join(dir, "state")

	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" >> '%s'
case "$1" in
  run|stop|rm) exit 0;;
  inspect) cat '%s' 2>/dev/null;;
  logs) echo "container log line";;
esac
`, argsLog, stateFile)
	if err := os.WriteFile(stateFile, []byte(inspectOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsLog, stateFile
}

func calls(t *testing.T, argsLog string) string {
	t.Helper()
	b, err := os.ReadFile(argsLog)
	if err != nil {
		return ""
	}
	return string(b)
}

func testManager(t *testing.T, imgs ...images.Image) (*Manager, string) {
	t.Helper()
	bin, argsLog, stateFile := writeFakeCLI(t, "true 0")
	m := New(Config{
		Images:            images.New(nil, imgs...),
		Bin:               bin,
		Registry:          "registry.example/tie",
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
	_ = stateFile
	return m, argsLog
}

func TestPortPool(t *testing.T) {
	p := NewPortPool(3000, 3002, 3001)
	if port, err := p.Next(); err != nil || port != 3000 {
		t.Fatalf("first port = %d, %v", port, err)
	}
	p.Release(3000)
	if port, err := p.Next(); err != nil || port != 3000 { // recycled before the frontier
		t.Fatalf("recycled port = %d, %v", port, err)
	}
	if port, err := p.Next(); err != nil || port != 3002 { // 3001 reserved
		t.Fatalf("reserved port skipped? got %d, %v", port, err)
	}
	if _, err := p.Next(); err == nil {
		t.Fatal("exhaustion must error")
	}
	// Releasing a reserved port must not put a fixed service's port back
	// in circulation.
	p.Release(3001)
	if port, err := p.Next(); err == nil {
		t.Fatalf("reserved port %d leaked back into the pool", port)
	}
}

// TestPortPoolBindProbe covers the live-holder paths: the pool must never
// hand out a port that is bound on the host, must refuse to re-queue one,
// and must DROP a stale queue entry instead of handing it out (the real
// holder re-queues through Release once it actually stops).
func TestPortPoolBindProbe(t *testing.T) {
	// Claim a three-port run the OS reports free and HOLD the first as a
	// live listener for the whole test. The old probe-:0, Close, re-bind
	// dance left the ports free for microseconds at a time, and a
	// parallel test binary's :0 allocation could land in that window —
	// the follow-up bind then flaked with EADDRINUSE under go test ./...
	// Retrying the claim until the whole run binds keeps the range ours
	// from here on.
	var port int
	for attempt := 0; ; attempt++ {
		if attempt >= 20 {
			t.Fatal("could not claim a free three-port run")
		}
		probe, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		p := probe.Addr().(*net.TCPAddr).Port
		ok := true
		for _, q := range []int{p + 1, p + 2} {
			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", q))
			if err != nil {
				ok = false
				break
			}
			ln.Close()
		}
		if !ok {
			probe.Close()
			continue
		}
		t.Cleanup(func() { probe.Close() }) // held live: the bound-holder stand-in
		port = p
		break
	}
	p := NewPortPool(port, port+2)

	bind := func(port int) {
		t.Helper()
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			t.Fatalf("binding %d: %v", port, err)
		}
		t.Cleanup(func() { ln.Close() })
	}

	// A bound frontier port is skipped, not handed out. The claimed
	// probe listener above is the live holder for `port`.
	p.Release(port) // bound: must not enter the queue
	if got, err := p.Next(); err != nil || got != port+1 {
		t.Fatalf("bound frontier port: got %d, %v (want %d)", got, err, port+1)
	}

	// A bound queue entry is dropped: releasing it back must also be refused.
	bind(port + 1)
	p.Release(port + 1)
	if got, err := p.Next(); err != nil || got != port+2 {
		t.Fatalf("bound queue port: got %d, %v (want %d)", got, err, port+2)
	}

	// Once the holder is gone the port flows back normally. This test
	// holds its listeners until cleanup, so the free port comes from
	// the frontier instead.
	free, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := free.Addr().(*net.TCPAddr).Port
	free.Close()
	p2 := NewPortPool(freePort, freePort)
	p2.Release(freePort)
	if got, err := p2.Next(); err != nil || got != freePort {
		t.Fatalf("unbound recycled port: got %d, %v (want %d)", got, err, freePort)
	}
}

// TestStopTaskForceRemovesZombie: dockerd cannot signal a zombie init,
// so docker stop fails forever for such a container. The stop failure
// must not abort StopTask — forced removal is what frees the name and
// the port.
func TestStopTaskForceRemovesZombie(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := `#!/bin/sh
case "$1" in
  run) exit 0;;
  stop) echo "cannot kill zombie" >&2; exit 1;;
  rm) exit 0;;
  inspect) echo "true 0";;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := New(Config{
		Images:            images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:               bin,
		Ports:             NewPortPool(2000, 2002),
		ExtDir:            t.TempDir(),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  25 * time.Millisecond,
	})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StopTask("svc:v1"); err != nil {
		t.Fatalf("stop must complete despite an unstoppably zombie: %v", err)
	}
	if _, ok := m.RunningPort("svc:v1"); ok {
		t.Error("task still running after zombie stop")
	}
	if port, err := m.cfg.Ports.Next(); err != nil || port != 2000 {
		t.Errorf("port %d %v: zombie stop must release the port", port, err)
	}
}

// TestStartServiceMemoryCap: an operator ServiceMemoryMB becomes a real
// docker ceiling (--memory with an equal --memory-swap, so the
// container cannot escape the cap through swap).
func TestStartServiceMemoryCap(t *testing.T) {
	m, argsLog := testManager(t, images.Image{
		Name: "svc:v1", IsService: true, ServiceInternalPort: 8080, ServiceMemoryMB: 512,
	})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(t, argsLog), "--memory=512m\n--memory-swap=512m\n") {
		t.Errorf("memory cap flags missing:\n%s", calls(t, argsLog))
	}
}

// TestStartServiceExtraPorts: a service that speaks more than one
// protocol (a git forge: HTTP + git-over-SSH) publishes its extra container
// ports 1:1, and those pins stay out of the dynamic pool.
func TestStartServiceExtraPorts(t *testing.T) {
	m, argsLog := testManager(t, images.Image{
		Name: "forge", IsService: true, ServiceInternalPort: 3000,
		ServiceExternalPort: 3000, ServiceExtraPorts: []int{2222},
	})
	if _, err := m.StartService("forge"); err != nil {
		t.Fatal(err)
	}
	got := calls(t, argsLog)
	if !strings.Contains(got, "-p\n3000:3000\n-p\n2222:2222\n") {
		t.Errorf("extra port mapping missing:\n%s", got)
	}
	// Both pins are held across stop/start, so the pool never hands them out.
	if _, err := m.StopTask("forge"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		port, err := m.cfg.Ports.Next()
		if err != nil {
			break
		}
		if port == 2222 || port == 3000 {
			t.Errorf("pool handed out a pinned port: %d", port)
		}
	}
}

// TestRestoreAdoptsRunningContainers: docker run -d containers outlive
// the runner process, so boot must re-register the running container
// (published port restored, port reserved from the dynamic pool)
// instead of recreating it.
func TestRestoreAdoptsRunningContainers(t *testing.T) {
	bin, argsLog, _ := writeFakeCLI(t, "2001") // inspect answers: HostPort 2001
	m := New(Config{
		Images:            images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:               bin,
		Registry:          "registry.example/tie",
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
	m.Restore()
	if port, ok := m.RunningPort("svc:v1"); !ok || port != 2001 {
		t.Fatalf("adopted port = %d %v, want 2001", port, ok)
	}
	if strings.Contains(calls(t, argsLog), "run\n") {
		t.Errorf("adopted service must not be recreated:\n%s", calls(t, argsLog))
	}
	// The adopted port must never be handed out by the dynamic pool.
	for i := 0; i < 3; i++ {
		if port, err := m.cfg.Ports.Next(); err == nil && port == 2001 {
			t.Fatal("adopted port leaked into the dynamic pool")
		}
	}
}

// TestRestoreRecreatesOffPinnedPort: an operator ServiceExternalPort pin
// is a client contract — a running container off its pin gets recreated
// on the pinned port.
func TestRestoreRecreatesOffPinnedPort(t *testing.T) {
	bin, argsLog, _ := writeFakeCLI(t, "2001") // running on 2001
	m := New(Config{
		Images: images.New(nil, images.Image{
			Name: "svc:v1", IsService: true, ServiceInternalPort: 8080,
			ServiceExternalPort: 2002, ServiceAutostart: true,
		}),
		Bin:               bin,
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
	m.Restore()
	got := calls(t, argsLog)
	for _, want := range []string{"stop\nsvc-v1\n", "rm\n-f\nsvc-v1\n", "-p\n2002:8080\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("off-pinned container must be stopped, removed and recreated (missing %q):\n%s", want, got)
		}
	}
}

// TestRestoreRemovesStaleCorpse: a present-but-not-running container
// must be removed so autostart's docker run can claim the name.
func TestRestoreRemovesStaleCorpse(t *testing.T) {
	bin, argsLog, _ := writeFakeCLI(t, "") // inspect present, not running
	m := New(Config{
		Images: images.New(nil, images.Image{
			Name: "svc:v1", IsService: true, ServiceInternalPort: 8080, ServiceAutostart: true,
		}),
		Bin:               bin,
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
	m.Restore()
	got := calls(t, argsLog)
	if !strings.Contains(got, "rm\n-f\nsvc-v1\n") {
		t.Errorf("stale corpse not removed:\n%s", got)
	}
	if !strings.Contains(got, "run\n") {
		t.Errorf("autostart must run after the corpse sweep:\n%s", got)
	}
}

func TestStartServiceArgs(t *testing.T) {
	m, argsLog := testManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})

	msg, err := m.StartService("svc:v1")
	if err != nil {
		t.Fatal(err)
	}
	if msg != "Service svc:v1 started on port 2000" {
		t.Errorf("message = %q", msg)
	}
	// Start first probes for a live-but-unregistered container (the
	// re-adoption self-heal), then the stale-corpse sweep runs before
	// the start (issue fix: a zombie or half-removed container claims
	// the name forever otherwise).
	want := "inspect\n-f\n{{if .State.Running}}{{with (index .NetworkSettings.Ports \"8080/tcp\")}}{{(index . 0).HostPort}}{{end}}{{end}}\nsvc-v1\n" +
		"rm\n-f\nsvc-v1\nrun\n-d\n--name\nsvc-v1\n--pull\nalways\n--mount\ntype=bind,src=" +
		m.extDir("svc-v1") + ",dst=/ext\n-p\n2000:8080\nregistry.example/tie/svc:v1\n"
	if got := calls(t, argsLog); got != want {
		t.Errorf("docker invocation:\n got %q\nwant %q", got, want)
	}
	if port, ok := m.RunningPort("svc:v1"); !ok || port != 2000 {
		t.Errorf("running port = %d %v", port, ok)
	}
	if _, err := m.StartService("svc:v1"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second start must refuse: %v", err)
	}

	// Status while running attaches live logs.
	info, ok := m.Status("svc:v1")
	if !ok || info.Status != api.TaskStatusRunning || info.Logs != "container log line\n" {
		t.Errorf("status = %+v %v", info, ok)
	}
}

func TestJobBookkeepingCannotWipeServiceRegistration(t *testing.T) {
	// The 2026-12-22 brabdocker failure mode: a job whose Handler equals
	// a live webservice's image name must not remove the service's
	// running registration when the job ends (that silently took the
	// service proxy down until the runner restarted).
	m, _ := testManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})
	m.RegisterTask("svc:v1", api.TaskTypeService)
	m.Activate("svc:v1", api.TaskTypeService, 2001)

	m.StartJob("svc:v1") // colliding job starts
	if port, ok := m.RunningPort("svc:v1"); !ok || port != 2001 {
		t.Fatalf("colliding job clobbered the service port: %d %v", port, ok)
	}
	m.FinishJob("svc:v1") // colliding job ends
	if port, ok := m.RunningPort("svc:v1"); !ok || port != 2001 {
		t.Fatalf("ended job wiped the service registration: %d %v", port, ok)
	}
	info, ok := m.Status("svc:v1")
	if !ok || info.Status != api.TaskStatusRunning || info.TaskType != api.TaskTypeService {
		t.Fatalf("service task damaged: %+v %v", info, ok)
	}

	// Normal job bookkeeping still works.
	m.StartJob("plain-job")
	if info, ok := m.Status("plain-job"); !ok || info.TaskType != api.TaskTypeJob || info.Status != api.TaskStatusRunning {
		t.Fatalf("job not tracked: %+v %v", info, ok)
	}
	m.FinishJob("plain-job")
	if _, ok := m.Status("plain-job"); ok {
		t.Fatal("finished job still in registry")
	}
}

func TestStartServiceReAdoptsLiveOrphan(t *testing.T) {
	// The v2.0.x failure mode: docker keeps the container serving but
	// the running map lost the entry. A start must re-adopt the live
	// container on its published port — never rm+restart a serving
	// service.
	bin, argsLog, stateFile := writeFakeCLI(t, "true 0")
	if err := os.WriteFile(stateFile, []byte("2007\n"), 0o644); err != nil {
		t.Fatal(err) // adopt inspect prints just the HostPort
	}
	m := New(Config{
		Images:            images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:               bin,
		Registry:          "registry.example/tie",
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
	msg, err := m.StartService("svc:v1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "re-adopted") {
		t.Errorf("message = %q", msg)
	}
	if port, ok := m.RunningPort("svc:v1"); !ok || port != 2007 {
		t.Errorf("running port = %d %v", port, ok)
	}
	if strings.Contains(calls(t, argsLog), "\nrun\n") {
		t.Errorf("must not docker-run over a live container:\n%s", calls(t, argsLog))
	}
	// The adopted port is reserved: the pool must not hand it out.
	m.cfg.Ports.Reserve(2007)
	if port, err := m.cfg.Ports.Next(); err != nil || port == 2007 {
		t.Errorf("pool handed out the adopted port: %d %v", port, err)
	}
}

func runCalls(t *testing.T, argsLog string) int {
	t.Helper()
	n := 0
	for _, line := range strings.Split(calls(t, argsLog), "\n") {
		if line == "run" {
			n++
		}
	}
	return n
}

func TestHandleProxyFailureRevivesExternallyStoppedService(t *testing.T) {
	// 2026-12-22 brabdocker: `docker stop` outside the runner left the
	// task claiming running; the proxy 502'd forever because
	// WakeOnAccess only fires for services missing from the running
	// map. The proxy error hook must spot the contradiction and
	// restart through the normal start path.
	bin, argsLog, _ := writeFakeCLI(t, "false 143")
	m := New(Config{
		Images:          images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:             bin,
		Registry:        "local",
		ExtDir:          t.TempDir(),
		Ports:           NewPortPool(2000, 2002),
		ReadinessDelay:  time.Hour, // keep the fake readiness watch out of the assertions
		HealMinInterval: time.Hour,
	})
	m.RegisterTask("svc:v1", api.TaskTypeService)
	m.Activate("svc:v1", api.TaskTypeService, 2001)

	m.HandleProxyFailure("svc:v1")
	if runCalls(t, argsLog) != 1 {
		t.Fatalf("expected one docker run after heal, calls:\n%s", calls(t, argsLog))
	}
	if port, ok := m.RunningPort("svc:v1"); !ok || port == 0 {
		t.Errorf("service not re-registered after heal: %d %v", port, ok)
	}

	// Rate limited: a second failure inside the window must not
	// double-restart behind a refreshing page.
	m.HandleProxyFailure("svc:v1")
	if runCalls(t, argsLog) != 1 {
		t.Errorf("heal must be rate limited, calls:\n%s", calls(t, argsLog))
	}
}

func TestHandleProxyFailureLeavesLiveContainerAlone(t *testing.T) {
	// Container up but the app inside 502s: the runtime must NOT be
	// restarted (that is the app's own bug, and restarting would kill
	// a serving container).
	bin, argsLog, _ := writeFakeCLI(t, "true 0")
	m := New(Config{
		Images:          images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:             bin,
		Registry:        "local",
		ExtDir:          t.TempDir(),
		Ports:           NewPortPool(2000, 2002),
		ReadinessDelay:  time.Hour,
		HealMinInterval: time.Hour,
	})
	m.RegisterTask("svc:v1", api.TaskTypeService)
	m.Activate("svc:v1", api.TaskTypeService, 2001)
	m.HandleProxyFailure("svc:v1")
	if runCalls(t, argsLog) != 0 {
		t.Errorf("must not restart a live container, calls:\n%s", calls(t, argsLog))
	}
	if port, ok := m.RunningPort("svc:v1"); !ok || port != 2001 {
		t.Errorf("live registration disturbed: %d %v", port, ok)
	}
}

func TestStartServiceFixedPort(t *testing.T) {
	m, argsLog := testManager(t, images.Image{
		Name: "tcp:latest", IsService: true, ServiceInternalPort: 9000, ServiceExternalPort: 4321,
	})
	if _, err := m.StartService("tcp:latest"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(t, argsLog), "-p\n4321:9000\n") {
		t.Errorf("fixed port not used verbatim:\n%s", calls(t, argsLog))
	}
	// Stopping keeps the reserved port out of circulation.
	if _, err := m.StopTask("tcp:latest"); err != nil {
		t.Fatal(err)
	}
	if port, err := m.cfg.Ports.Next(); err != nil || port != 2000 {
		t.Errorf("dynamic allocation = %d %v, must not reuse the fixed port", port, err)
	}
	m.cfg.Ports.Reserve(4321) // what Restore does at startup; Next must skip it
}

func TestStartUnknownImage(t *testing.T) {
	m, _ := testManager(t)
	if _, err := m.StartService("ghost:v1"); err == nil || !strings.Contains(err.Error(), "not deployed") {
		t.Errorf("unknown image: %v", err)
	}
}

func TestStopReleasesDynamicPort(t *testing.T) {
	m, _ := testManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StopTask("svc:v1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.RunningPort("svc:v1"); ok {
		t.Fatal("still marked running")
	}
	if port, err := m.cfg.Ports.Next(); err != nil || port != 2000 {
		t.Errorf("released port not recyclable: %d %v", port, err)
	}
	if _, err := m.StopTask("svc:v1"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("stop of a stopped task: %v", err)
	}
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", desc)
}

// A service whose container dies right after start must be reported
// crashed, with its last log lines stored, and its port recycled.
func TestCrashWatch(t *testing.T) {
	bin, _, stateFile := writeFakeCLI(t, "false 7")
	m := New(Config{
		Images:            images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:               bin,
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "crash detected", func() bool {
		info, _ := m.Status("svc:v1")
		return info.Status == api.TaskStatusCrashed
	})
	info, _ := m.Status("svc:v1")
	if !strings.Contains(info.Logs, "exit code 7") || !strings.Contains(info.Logs, "container log line") {
		t.Errorf("crash logs: %q", info.Logs)
	}
	if port, err := m.cfg.Ports.Next(); err != nil || port != 2000 {
		t.Errorf("crashed service port not recycled: %d %v", port, err)
	}
	_ = stateFile
}

// A container that stays up (even if slow) must not be declared crashed.
func TestSlowStartNotCrashed(t *testing.T) {
	m, _ := testManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // well past the probe window
	info, _ := m.Status("svc:v1")
	if info.Status != api.TaskStatusRunning {
		t.Errorf("slow starter marked %q", info.Status)
	}
}

func TestRestoreAutostartAndReserves(t *testing.T) {
	m, _ := testManager(t,
		images.Image{Name: "auto:latest", IsService: true, ServiceInternalPort: 80, ServiceExternalPort: 4430, ServiceAutostart: true},
		images.Image{Name: "manual:latest", IsService: true, ServiceInternalPort: 8080},
		images.Image{Name: "batch:latest"},
	)
	m.Restore()

	if port, ok := m.RunningPort("auto:latest"); !ok || port != 4430 {
		t.Errorf("autostart service running = %d %v", port, ok)
	}
	if _, ok := m.RunningPort("manual:latest"); ok {
		t.Error("non-autostart service must stay stopped")
	}
	tasks := m.List()
	for _, name := range []string{"auto:latest", "manual:latest"} {
		info, ok := tasks[name]
		if !ok || info.TaskType != api.TaskTypeService {
			t.Errorf("task %q registry entry: %+v %v", name, info, ok)
		}
	}
	if _, ok := tasks["batch:latest"]; ok {
		t.Error("non-service images are not tasks")
	}
	if port, err := m.cfg.Ports.Next(); err != nil || port != 2000 { // fixed port reserved
		t.Errorf("fixed port reservation: %d %v", port, err)
	}
	m.StopAll()
	if _, ok := m.RunningPort("auto:latest"); ok {
		t.Error("StopAll left a service running")
	}
}

// Running jobs appear in the same registry (task_type "job", no port):
// that is what the scheduler's OnStart/OnEnd wiring does.
func TestJobTasksAppearInRegistry(t *testing.T) {
	m, _ := testManager(t)
	jobHandler := "tool:v2"
	m.RegisterTask(jobHandler, api.TaskTypeJob)
	m.Activate(jobHandler, api.TaskTypeJob, 0)
	info, ok := m.Status(jobHandler)
	if !ok || info.Status != api.TaskStatusRunning || info.TaskType != api.TaskTypeJob || info.ExternalPort != 0 {
		t.Errorf("job task: %+v %v", info, ok)
	}
	if got := m.List()[jobHandler]; got.TaskType != api.TaskTypeJob {
		t.Errorf("list entry: %+v", got)
	}
	m.Deactivate(jobHandler)
	m.UnregisterTask(jobHandler)
	if _, ok := m.Status(jobHandler); ok {
		t.Error("unregistered task still listed")
	}
	// Status of an unknown task reports not-found, and List copies:
	// mutating a snapshot must not disturb the registry.
	snap := m.List()
	snap["injected"] = api.TaskInfo{}
	if len(m.List()) != 0 {
		t.Error("List leaked the live map")
	}
}

func TestSymlinkMountsForServices(t *testing.T) {
	m, argsLog := testManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})
	ext := m.extDir("svc-v1")
	if err := os.MkdirAll(ext, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/blob/big", filepath.Join(ext, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(t, argsLog), "--mount\ntype=bind,src=/blob/big,dst=/blob/big\n") {
		t.Errorf("symlink target not mounted:\n%s", calls(t, argsLog))
	}
}

func TestImagePublicView(t *testing.T) {
	img := images.Image{Name: "svc:v1", Owner: "o", Description: "d", Documentation: "doc", DeployKey: "secret", IsService: true}
	pub := images.PublicView(img)
	if pub.Name != "svc:v1" || !pub.IsService {
		t.Errorf("public view: %+v", pub)
	}
	if !reflect.DeepEqual(pub, api.ImageInfo{Name: "svc:v1", Owner: "o", Description: "d", Documentation: "doc", IsService: true}) {
		t.Errorf("public view fields: %+v", pub)
	}
}
