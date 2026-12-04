package service

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uidbz/tie/runner/images"
)

func TestShouldStopForInactivity(t *testing.T) {
	now := time.Now()
	old := now.Add(-90 * time.Second)

	if shouldStopForInactivity(now, old, 0, 0) {
		t.Error("timeout 0 must disable the sweep")
	}
	if shouldStopForInactivity(now, old, -5, 0) {
		t.Error("negative timeout must disable the sweep")
	}
	if shouldStopForInactivity(now, old, 60, 2) {
		t.Error("open tunnels count as activity")
	}
	// Exactly on the boundary gets one more sweep (strictly past only).
	if shouldStopForInactivity(now, now.Add(-60*time.Second), 60, 0) {
		t.Error("boundary must not reap")
	}
	if !shouldStopForInactivity(now, old, 60, 0) {
		t.Error("idle past window must reap")
	}
}

func idleTestManager(t *testing.T, img images.Image) *Manager {
	t.Helper()
	bin, _, _ := writeFakeCLI(t, "true 0")
	return New(Config{
		Images:            images.New(nil, img),
		Bin:               bin,
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(2000, 2002),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})
}

func TestSweepInactivityStopsIdleService(t *testing.T) {
	m := idleTestManager(t, images.Image{
		Name: "svc:v1", IsService: true, ServiceInternalPort: 8080, ServiceInactivityTimeout: 60,
	})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	// Back-date the clock five minutes behind the sweep's "now".
	backdated := time.Now().Add(-5 * time.Minute)
	m.actMu.Lock()
	m.lastAccess["svc:v1"] = backdated
	m.actMu.Unlock()

	m.sweepInactivity(backdated.Add(90 * time.Second))
	if _, ok := m.RunningPort("svc:v1"); ok {
		t.Fatal("idle service must be stopped by the sweep")
	}

	// A service with no timeout configured is never reaped.
	m2 := idleTestManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})
	if _, err := m2.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	m2.actMu.Lock()
	m2.lastAccess["svc:v1"] = time.Now().Add(-24 * time.Hour)
	m2.actMu.Unlock()
	m2.sweepInactivity(time.Now())
	if _, ok := m2.RunningPort("svc:v1"); !ok {
		t.Error("service without a timeout must never be reaped")
	}
}

func TestSweepLeavesTunnelsAlone(t *testing.T) {
	m := idleTestManager(t, images.Image{
		Name: "svc:v1", IsService: true, ServiceInternalPort: 8080, ServiceInactivityTimeout: 60,
	})
	if _, err := m.StartService("svc:v1"); err != nil {
		t.Fatal(err)
	}
	m.actMu.Lock()
	m.lastAccess["svc:v1"] = time.Now().Add(-5 * time.Minute)
	m.actMu.Unlock()

	m.TunnelOpen("svc:v1")
	m.actMu.Lock() // an open tunnel also re-stamps; back-date again to test ONLY the tunnel rule
	m.lastAccess["svc:v1"] = time.Now().Add(-5 * time.Minute)
	m.actMu.Unlock()

	m.sweepInactivity(time.Now())
	if _, ok := m.RunningPort("svc:v1"); !ok {
		t.Fatal("a service with an open WebSocket tunnel must not be reaped")
	}

	m.TunnelClosed("svc:v1") // closes AND re-stamps the clock
	m.actMu.Lock()
	m.lastAccess["svc:v1"] = time.Now().Add(-5 * time.Minute)
	m.actMu.Unlock()
	m.sweepInactivity(time.Now())
	if _, ok := m.RunningPort("svc:v1"); ok {
		t.Fatal("after the last tunnel closes the idle service must be reaped")
	}
}

func TestWakeOnAccess(t *testing.T) {
	// Two OS-known-free ports make the pool deterministic: the first is
	// pre-bound (so the pool allocates the second), and a fake backend
	// listener starts on the allocated port once the start is underway.
	//
	// The blocked slot is held as a live listener for the whole test:
	// the old probe-:0, Close, re-bind left the port free for a few
	// microseconds, where another test binary's :0 allocation could
	// claim it — the re-bind then flaked with EADDRINUSE under
	// -count/go test ./... (parallel package binaries).
	var blocked net.Listener
	var base int
	for attempt := 0; ; attempt++ {
		if attempt >= 20 {
			t.Fatal("could not claim a free port pair")
		}
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		// Verify the backend slot is free too before committing to the
		// pair (the pool must be able to probe base+1).
		probe, err := net.Listen("tcp", fmt.Sprintf(":%d", p+1))
		if err != nil {
			ln.Close()
			continue
		}
		probe.Close()
		blocked, base = ln, p
		break
	}
	defer blocked.Close()

	bin, argsLog, _ := writeFakeCLI(t, "true 0")

	// The fake CLI never binds the published port, so a stand-in backend
	// listener does. It waits for the docker "run" to land in the fake's
	// call log: the pool has probed base+1 free by then, so the backend
	// never races the pool's own bind probe (binding earlier makes the
	// wake find no port). It is torn down when the test ends — the old
	// unconditional 2s hold leaked live listeners into later -count
	// iterations, where they poisoned the next iteration's pool probe.
	// Appearing after the start still exercises the bounded readiness
	// wait (dial polls at 1ms; the bind lands well inside the 2s).
	backendStop := make(chan struct{})
	backendDone := make(chan net.Listener, 1)
	go func() {
		// The fake CLI logs one argument per line: a line equal to
		// "run" means the docker run (and with it the pool's port
		// probe) has happened.
		for {
			if b, _ := os.ReadFile(argsLog); strings.Contains("\n"+string(b), "\nrun\n") {
				break
			}
			select {
			case <-backendStop:
				backendDone <- nil
				return
			case <-time.After(time.Millisecond):
			}
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", base+1))
		if err != nil {
			backendDone <- nil
			return
		}
		backendDone <- ln
	}()
	defer func() {
		close(backendStop)
		if ln := <-backendDone; ln != nil {
			ln.Close()
		}
	}()

	oldTimeout, oldInterval := startOnAccessReadyTimeout, startOnAccessReadyInterval
	startOnAccessReadyTimeout, startOnAccessReadyInterval = 2*time.Second, time.Millisecond
	defer func() {
		startOnAccessReadyTimeout, startOnAccessReadyInterval = oldTimeout, oldInterval
	}()

	m := New(Config{
		Images: images.New(nil, images.Image{
			Name: "svc:v1", IsService: true, ServiceInternalPort: 8080, ServiceStartOnAccess: true,
		}),
		Bin:               bin,
		Registry:          "registry.example/tie",
		ExtDir:            t.TempDir(),
		Ports:             NewPortPool(base, base+1),
		ReadinessDelay:    5 * time.Millisecond,
		ReadinessInterval: 5 * time.Millisecond,
		ReadinessTimeout:  50 * time.Millisecond,
	})

	port, ok := m.WakeOnAccess("svc:v1")
	if !ok || port != base+1 {
		t.Fatalf("wake = %d %v, want %d true", port, ok, base+1)
	}
	if got := calls(t, argsLog); got == "" {
		t.Error("wake must start the container through StartService")
	}
	if _, running := m.RunningPort("svc:v1"); !running {
		t.Error("service must be running after wake")
	}
}

func TestWakeOnAccessFlagOff(t *testing.T) {
	bin, argsLog, _ := writeFakeCLI(t, "true 0")
	m := New(Config{
		Images: images.New(nil, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080}),
		Bin:    bin,
		ExtDir: t.TempDir(),
		Ports:  NewPortPool(2000, 2002),
	})
	if port, ok := m.WakeOnAccess("svc:v1"); ok || port != 0 {
		t.Errorf("flag off must keep the parked behaviour: %d %v", port, ok)
	}
	if calls(t, argsLog) != "" {
		t.Errorf("flag off must not start anything:\n%s", calls(t, argsLog))
	}
}

func TestRunServiceStartOnceSingleFlight(t *testing.T) {
	m := idleTestManager(t, images.Image{Name: "svc:v1", IsService: true, ServiceInternalPort: 8080})
	var starts int
	var mu sync.Mutex
	var enteredOnce sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})

	worker := func() error {
		return m.runServiceStartOnce("svc:v1", func() error {
			mu.Lock()
			starts++
			mu.Unlock()
			enteredOnce.Do(func() { close(entered) })
			<-release
			return errors.New("boom")
		})
	}

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = worker() }(i)
	}
	<-entered
	time.Sleep(50 * time.Millisecond) // let the stragglers attach to the in-flight call
	close(release)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if starts != 1 {
		t.Fatalf("concurrent wake ran start %d times, want 1", starts)
	}
	for i, err := range errs {
		if err == nil || err.Error() != "boom" {
			t.Errorf("worker %d got %v, want the shared error", i, err)
		}
	}
	// The guard clears after completion so a later request can retry.
	if err := m.runServiceStartOnce("svc:v1", func() error { return nil }); err != nil {
		t.Errorf("retry after completion failed: %v", err)
	}
}
