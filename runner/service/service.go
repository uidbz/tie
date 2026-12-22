// Package service manages long-running containers: webservices (reached
// through the reverse proxy on a dynamic host port) and raw-TCP services
// (reached directly on a stable reserved host port). It owns the task
// registry — the live view of services and running jobs that the status
// endpoints report — and the host-port pool.
//
// A started service is watched for boot crashes: "container created" is
// not "service up", and an app that dies immediately used to be
// reported as running until someone checked by hand. The watcher probes
// the container after start; if it exited, the last log lines are stored
// on the task and the port goes back to the pool. Containers are not
// started with --rm precisely so those logs survive.
package service

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/uidbz/tie/runner/api"
	"github.com/uidbz/tie/runner/executor"
	"github.com/uidbz/tie/runner/images"
)

// Config wires the manager.
type Config struct {
	// Images is the deployed-image registry: services start from image
	// entries (internal port, fixed port, autostart).
	Images *images.Registry
	// Bin is the container CLI ("docker"). Configurable so deployments
	// can point at a wrapper and tests can fake it.
	Bin string
	// Registry prefixes the image reference ("" means name as-is).
	Registry string
	// ExtDir is the host-side scratch base for service containers
	// (default "/tie"), bind-mounted at /ext like job containers.
	ExtDir string
	// Ports is the dynamic port pool; nil uses 2000-65535.
	Ports *PortPool
	// ReadinessDelay/Interval/Timeout bound the post-start crash watch
	// (defaults 3s / 1s / 10s). Only a container that EXITED inside the
	// window is declared crashed — slow starters are left alone.
	ReadinessDelay    time.Duration
	ReadinessInterval time.Duration
	ReadinessTimeout  time.Duration
	// LogsTail is how many log lines status attaches (default 200).
	LogsTail int
	// InactivityInterval is the idle sweep cadence for
	// ServiceInactivityTimeout (default 30s).
	InactivityInterval time.Duration
	// HealMinInterval bounds how often the proxy-failure self-heal may
	// restart the same service (default 30s).
	HealMinInterval time.Duration
}

// Manager is the task registry plus the service runtime.
type Manager struct {
	cfg Config

	mu      sync.Mutex
	tasks   map[string]*api.TaskInfo // every registered task (services and running jobs)
	running map[string]int           // task name -> published host port

	// lastHeal rate-limits the proxy-failure self-heal per service.
	lastHeal map[string]time.Time

	// Activity tracking (see activity.go): last-access clock and live
	// WebSocket tunnel counts per service.
	actMu      sync.Mutex
	lastAccess map[string]time.Time
	tunnels    map[string]int

	// startMu/startCalls guard one in-flight start-on-access per service.
	startMu    sync.Mutex
	startCalls map[string]*serviceStartCall

	// done closes on StopAll, ending the inactivity watcher.
	done      chan struct{}
	doneClose sync.Once
}

// New builds a manager and applies the pool defaults.
func New(cfg Config) *Manager {
	if cfg.Bin == "" {
		cfg.Bin = "docker"
	}
	if cfg.ExtDir == "" {
		cfg.ExtDir = "/tie"
	}
	if cfg.Ports == nil {
		cfg.Ports = NewPortPool(2000, 65535)
	}
	if cfg.ReadinessDelay == 0 {
		cfg.ReadinessDelay = 3 * time.Second
	}
	if cfg.ReadinessInterval == 0 {
		cfg.ReadinessInterval = 1 * time.Second
	}
	if cfg.ReadinessTimeout == 0 {
		cfg.ReadinessTimeout = 10 * time.Second
	}
	if cfg.LogsTail == 0 {
		cfg.LogsTail = 200
	}
	if cfg.InactivityInterval == 0 {
		cfg.InactivityInterval = 30 * time.Second
	}
	if cfg.HealMinInterval == 0 {
		cfg.HealMinInterval = 30 * time.Second
	}
	m := &Manager{
		cfg:        cfg,
		tasks:      map[string]*api.TaskInfo{},
		running:    map[string]int{},
		lastHeal:   map[string]time.Time{},
		lastAccess: map[string]time.Time{},
		tunnels:    map[string]int{},
		startCalls: map[string]*serviceStartCall{},
		done:       make(chan struct{}),
	}
	go m.watchInactivity()
	return m
}

func (m *Manager) extDir(name string) string { return m.cfg.ExtDir + "/" + name }

// imageRef resolves the image reference for a deployed name. The sentinel
// registry "local" (single-host operation, no remote push) keeps the bare
// name, matching what the deployer built.
func (m *Manager) imageRef(name string) string {
	if m.cfg.Registry == "" || m.cfg.Registry == "local" {
		return name
	}
	return strings.TrimSuffix(m.cfg.Registry, "/") + "/" + name
}

// RegisterTask adds a task to the registry (services at deploy time,
// jobs while they run). Re-registering an existing name keeps its state.
func (m *Manager) RegisterTask(name, taskType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.tasks[name]; !exists {
		m.tasks[name] = &api.TaskInfo{Name: name, Status: api.TaskStatusStopped, TaskType: taskType}
	}
}

// UnregisterTask removes a task (image deleted).
func (m *Manager) UnregisterTask(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tasks, name)
	m.clearActivity(name)
	delete(m.running, name)
}

// StartJob and FinishJob are the scheduler's task-registry bookkeeping.
// A job's Handler may name an image that also runs as a WEBSERVICE (the
// image name is both), so the job callbacks must never touch a registry
// entry that belongs to a service: on 2026-12-22 job bookkeeping sharing
// a live service's key silently removed its running registration and
// took the proxy down (silent: Deactivate/UnregisterTask logged nothing).
// The guard keys off the TaskType already recorded under the name.
func (m *Manager) StartJob(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, ok := m.tasks[name]; ok && info.TaskType == api.TaskTypeService {
		slog.Warn("Job handler name collides with a registered service; job not mirrored into the task registry",
			"handler", name)
		return
	}
	if _, exists := m.tasks[name]; !exists {
		m.tasks[name] = &api.TaskInfo{Name: name, Status: api.TaskStatusStopped, TaskType: api.TaskTypeJob}
	}
	m.running[name] = 0
	m.tasks[name].Status = api.TaskStatusRunning
	m.tasks[name].TaskType = api.TaskTypeJob
}

func (m *Manager) FinishJob(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, ok := m.tasks[name]; ok && info.TaskType != api.TaskTypeJob {
		return // belongs to a service: an ended job must not wipe it
	}
	m.deactivateLocked(name)
	delete(m.tasks, name)
	m.clearActivity(name)
}

// Activate marks a task running on a published port (0 for jobs, which
// publish nothing).
func (m *Manager) Activate(name, taskType string, externalPort int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running[name] = externalPort
	if _, exists := m.tasks[name]; !exists {
		m.tasks[name] = &api.TaskInfo{Name: name}
	}
	m.tasks[name].Status = api.TaskStatusRunning
	m.tasks[name].TaskType = taskType
	m.tasks[name].ExternalPort = externalPort
}

// Deactivate marks a task stopped and forgets its port.
func (m *Manager) Deactivate(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deactivateLocked(name)
}

func (m *Manager) deactivateLocked(name string) {
	delete(m.running, name)
	if info, ok := m.tasks[name]; ok {
		info.Status = api.TaskStatusStopped
		info.ExternalPort = 0
	}
}

// RunningPort returns the published host port of a running service (the
// reverse proxy routes to it).
func (m *Manager) RunningPort(service string) (int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	port, exists := m.running[service]
	return port, exists
}

// AllocatePersistentPort assigns a stable host port to a raw-TCP service:
// draw from the pool and reserve it forever, so the port survives
// restarts and is never handed to another service (the deploy that owns
// it stores it on the image entry).
func (m *Manager) AllocatePersistentPort() (int, error) {
	port, err := m.cfg.Ports.Next()
	if err != nil {
		return 0, err
	}
	m.cfg.Ports.Reserve(port)
	return port, nil
}

// List snapshots the whole registry (GET /api/services).
func (m *Manager) List() map[string]api.TaskInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]api.TaskInfo, len(m.tasks))
	for name, info := range m.tasks {
		out[name] = *info
	}
	return out
}

// Status snapshots one task; while it runs, live container logs are
// attached. Stored crash logs survive container removal.
func (m *Manager) Status(name string) (api.TaskInfo, bool) {
	m.mu.Lock()
	info, exists := m.tasks[name]
	var snapshot api.TaskInfo
	if exists {
		snapshot = *info
	}
	m.mu.Unlock()
	if !exists {
		return api.TaskInfo{}, false
	}
	if snapshot.Status == api.TaskStatusRunning {
		out, err := m.exec("logs", "--tail", fmt.Sprint(m.cfg.LogsTail), executor.ContainerName(name)).CombinedOutput()
		if err == nil {
			snapshot.Logs = string(out)
		} else {
			snapshot.Logs = fmt.Sprintf("Failed to get logs: %v - %s", err, string(out))
		}
	}
	return snapshot, true
}

// StartService starts the container for a deployed service. Fixed-port
// TCP services use their persisted host port; web services get a
// dynamically allocated one.
func (m *Manager) StartService(service string) (string, error) {
	containerName := executor.ContainerName(service)

	if _, exists := m.RunningPort(service); exists {
		return "", fmt.Errorf("service already running")
	}

	img, found := m.cfg.Images.Get(service)
	if !found {
		return "", fmt.Errorf("image not deployed on this runner: %s", service)
	}

	// Self-heal the lost-registration case: the container is live in
	// docker but absent from the running map (the v2.0.x proxy flaps),
	// so a start request re-adopts it instead of rm+restarting a serving
	// container. adoptRunning keeps the published port (pin mismatch:
	// it recreates on the pin and we fall through to the normal run).
	if m.adoptRunning(img) {
		return fmt.Sprintf("Service %s re-adopted (container was live without a registration)", service), nil
	}

	// Sweep stale or zombie corpses before docker run: a failed or
	// stopped start leaves the container name claimed, and dockerd can
	// never stop a zombie PID, so nothing else ever clears it and every
	// later start dies with a name Conflict. rm -f removes corpses; a
	// missing container is the normal case, so errors are ignored.
	if out, err := m.exec("rm", "-f", containerName).CombinedOutput(); err == nil {
		slog.Info("Removed stale service container before start",
			"service", service, "output", strings.TrimSpace(string(out)))
	}

	fixedPort := img.ServiceExternalPort > 0

	var externalPort int
	if fixedPort {
		externalPort = img.ServiceExternalPort
	} else {
		var err error
		externalPort, err = m.cfg.Ports.Next()
		if err != nil {
			return "", err
		}
	}
	for _, p := range img.ServiceExtraPorts {
		if p > 0 {
			// Reserve before the run: the dynamic pool must not hand an
			// extra port to another service while this one wants it.
			m.cfg.Ports.Reserve(p)
		}
	}
	internalPort := fmt.Sprint(img.ServiceInternalPort)

	if err := os.MkdirAll(m.extDir(containerName), 0o755); err != nil {
		return "", fmt.Errorf("can't create source directory to mount")
	}

	args := []string{
		"run",
		"-d",
		"--name", containerName,
	}
	// The sentinel registry "local" means the image was built on this host
	// and lives in the local store: a pull would fail and abort the run.
	if m.cfg.Registry != "local" {
		args = append(args, "--pull", "always")
	}
	args = append(args,
		"--mount", "type=bind,src="+m.extDir(containerName)+",dst=/ext",
	)
	if mounts, err := executor.SymlinkTargets(m.extDir(containerName)); err == nil {
		for _, x := range mounts {
			args = append(args, "--mount", "type=bind,src="+x+",dst="+x)
		}
	}
	if img.ServiceMemoryMB > 0 {
		// Operator RAM cap for this service. --memory-swap equal to
		// --memory disables swap: the cap is a real ceiling, not a
		// soft limit the container escapes through.
		mem := fmt.Sprintf("%dm", img.ServiceMemoryMB)
		args = append(args, "--memory="+mem, "--memory-swap="+mem)
	}
	args = append(args, "-p", fmt.Sprintf("%d:%s", externalPort, internalPort))
	// Extra protocols ride on their own 1:1 mapping: the service picks
	// those container ports (a git forge: SSH on 2222), so the host copies them.
	// They are pins like ServiceExternalPort, so they are reserved rather
	// than taken from the dynamic pool, and never handed back on stop.
	for _, p := range img.ServiceExtraPorts {
		if p > 0 {
			args = append(args, "-p", fmt.Sprintf("%d:%d", p, p))
		}
	}
	args = append(args, m.imageRef(service))

	slog.Info("Starting service container",
		"service", containerName,
		"command", strings.Join(args, " "),
	)

	if output, err := m.exec(args...).CombinedOutput(); err != nil {
		// Return the port to the dynamic pool on failure. Fixed-port TCP
		// services keep their reserved port across restarts, so don't
		// release.
		if !fixedPort {
			m.cfg.Ports.Release(externalPort)
		}
		slog.Error("Failed to start service", "service", service, "error", err, "output", string(output))
		return "", fmt.Errorf("failed to start service: %s", string(output))
	}

	m.Activate(service, api.TaskTypeService, externalPort)
	m.Touch(service)
	go m.watchReadiness(service, containerName, externalPort, fixedPort)
	slog.Info("Service started", "service", service, "external_port", externalPort, "internal_port", internalPort)

	return fmt.Sprintf("Service %s started on port %d", service, externalPort), nil
}

// StopTask stops a running container and updates the registry.
func (m *Manager) StopTask(task string) (string, error) {
	containerName := executor.ContainerName(task)

	port, exists := m.RunningPort(task)
	if !exists {
		return "", fmt.Errorf("service not running")
	}

	m.Deactivate(task)

	if output, err := m.exec("stop", containerName).CombinedOutput(); err != nil {
		// A zombie container PID can never be stopped (dockerd cannot
		// signal a dead init), so a stop failure must not abort the
		// request: the forced removal below is what actually frees the
		// name and the port.
		slog.Warn("docker stop failed, forcing removal", "task", task, "error", err, "output", string(output))
	}
	if out, rmErr := m.exec("rm", "-f", containerName).CombinedOutput(); rmErr != nil {
		slog.Error("Failed to remove service container", "task", task, "error", rmErr, "output", string(out))
		return "", fmt.Errorf("failed to stop service: %s", string(out))
	}

	// Release the port back to the dynamic pool, unless it is a fixed-port
	// TCP service whose port stays reserved across stop/start cycles.
	img, _ := m.cfg.Images.Get(task)
	if img.ServiceExternalPort == 0 {
		m.cfg.Ports.Release(port)
	}
	m.clearActivity(task)
	slog.Info("Task stopped", "task", task, "port", port)

	return fmt.Sprintf("Service %s stopped and port %d released", task, port), nil
}

// Restore reserves the fixed ports of deployed TCP services, registers
// every service task, and starts the autostart ones. Run it at startup,
// after the image registry has been loaded. A service container that
// survived a runner restart is adopted instead of recreated (see
// adoptRunning).
func (m *Manager) Restore() {
	for _, img := range m.cfg.Images.List() {
		if img.ServiceExternalPort > 0 {
			m.cfg.Ports.Reserve(img.ServiceExternalPort)
		}
		for _, p := range img.ServiceExtraPorts {
			if p > 0 {
				m.cfg.Ports.Reserve(p)
			}
		}
	}
	for _, img := range m.cfg.Images.List() {
		if !img.IsService {
			continue
		}
		m.RegisterTask(img.Name, api.TaskTypeService)
		if m.adoptRunning(img) {
			continue
		}
		if img.ServiceAutostart {
			if _, err := m.StartService(img.Name); err != nil {
				slog.Error("Autostart failed", "service", img.Name, "error", err)
			}
		}
	}
}

// adoptRunning re-attaches the runner to a service container that
// survived a runner restart: docker run -d containers outlive the
// runner process, so an upgrade (SIGTERM + new binary + start) can keep
// every service serving clients without a blip. Returns true when the
// container was adopted (task state and published host port restored).
//
// Policy:
//   - running, and the published port equals a pinned ServiceExternalPort
//     (or the entry has no pin): adopt; the port is marked reserved so
//     the dynamic pool never hands it out a second time.
//   - running but published on a different port than an operator pin:
//     the pin is a client contract, so recreate on the pinned port.
//   - present but not running: remove the corpse (a stale name would
//     make the next docker run fail) and fall back to autostart.
//   - absent (host reboot etc.): fall back to autostart.
func (m *Manager) adoptRunning(img images.Image) bool {
	containerName := executor.ContainerName(img.Name)
	internal := fmt.Sprint(img.ServiceInternalPort)
	// The internal port is substituted into the template BEFORE docker
	// sees it. A placeholder left inside {{...}} would reach the daemon
	// as an invalid key ("INTERNAL" is not a port map entry) and the
	// inspect would fail — adoption would silently never happen.
	out, err := m.exec("inspect", "-f",
		fmt.Sprintf(`{{if .State.Running}}{{with (index .NetworkSettings.Ports "%s/tcp")}}{{(index . 0).HostPort}}{{end}}{{end}}`, internal),
		containerName).CombinedOutput()
	if err != nil {
		return false // container absent: nothing to adopt
	}
	portStr := strings.TrimSpace(string(out))
	if portStr == "" {
		// present but not running (or unexpected port map): clear it out
		m.exec("rm", "-f", containerName).Run()
		slog.Info("Stale service container removed for autostart", "service", img.Name)
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		slog.Warn("Cannot parse published port, not adopting", "service", img.Name, "inspect_output", portStr)
		return false
	}
	if img.ServiceExternalPort > 0 && port != img.ServiceExternalPort {
		slog.Info("Running container is off its pinned port, recreating",
			"service", img.Name, "actual_port", port, "pinned_port", img.ServiceExternalPort)
		m.exec("stop", containerName).Run()
		m.exec("rm", "-f", containerName).Run()
		return false
	}
	m.cfg.Ports.Reserve(port)
	m.Activate(img.Name, api.TaskTypeService, port)
	m.Touch(img.Name)
	slog.Info("Adopted running service container", "service", img.Name, "external_port", port, "internal_port", internal)
	return true
}

// StopAll stops every running service (graceful shutdown) and ends the
// inactivity watcher.
func (m *Manager) StopAll() {
	m.doneClose.Do(func() { close(m.done) })
	m.mu.Lock()
	names := make([]string, 0, len(m.running))
	for name := range m.running {
		names = append(names, name)
	}
	m.mu.Unlock()
	for _, name := range names {
		if _, err := m.StopTask(name); err != nil {
			slog.Warn("Failed to stop service on shutdown", "service", name, "error", err)
		}
	}
}

func (m *Manager) exec(args ...string) *exec.Cmd {
	return exec.Command(m.cfg.Bin, args...)
}

// containerState reports whether the container is up, with an exit
// reason when it is not. A failed inspect means the container is gone
// (removed) — treat as exited.
func (m *Manager) containerState(containerName string) (bool, string) {
	out, err := m.exec("inspect", "-f", "{{.State.Running}} {{.State.ExitCode}}", containerName).CombinedOutput()
	if err != nil {
		return false, "container gone: " + strings.TrimSpace(string(out))
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) >= 1 && fields[0] == "true" {
		return true, ""
	}
	exit := "?"
	if len(fields) >= 2 {
		exit = fields[1]
	}
	return false, "exit code " + exit
}

// watchReadiness runs after StartService. Only a container that EXITED
// within the probe window is declared crashed; a container still up but
// slow to accept connections is left alone (no false positives for
// slow-boot apps).
func (m *Manager) watchReadiness(service, containerName string, externalPort int, fixedPort bool) {
	time.Sleep(m.cfg.ReadinessDelay)
	deadline := time.Now().Add(m.cfg.ReadinessTimeout)
	for {
		up, reason := m.containerState(containerName)
		if !up {
			m.markCrashed(service, containerName, externalPort, fixedPort, reason)
			return
		}
		if time.Now().After(deadline) {
			slog.Info("Service still starting after probe window", "service", service)
			return
		}
		time.Sleep(m.cfg.ReadinessInterval)
	}
}

// HandleProxyFailure self-heals the "registered running, container dead"
// state. A service container stopped outside the runner (manual docker
// stop, OOM with the restart policy leaving it Exited) leaves the task
// claiming running, so WakeOnAccess never fires — every proxied request
// gets connection-refused and 502s forever, silently. The proxy error
// path calls this; when the running claim contradicts docker, the
// container is declared crashed and restarted through the normal start
// path. Rate-limited per service so a service that cannot come back
// does not become a restart storm behind a refreshing page.
func (m *Manager) HandleProxyFailure(service string) {
	m.mu.Lock()
	info, ok := m.tasks[service]
	if !ok || info.TaskType != api.TaskTypeService || info.Status != api.TaskStatusRunning {
		m.mu.Unlock()
		return
	}
	extPort := info.ExternalPort
	if last, seen := m.lastHeal[service]; seen && time.Since(last) < m.cfg.HealMinInterval {
		m.mu.Unlock()
		return
	}
	if m.lastHeal == nil {
		m.lastHeal = map[string]time.Time{}
	}
	m.lastHeal[service] = time.Now()
	m.mu.Unlock()

	containerName := executor.ContainerName(service)
	if up, _ := m.containerState(containerName); up {
		return // container is up: the failure is the app inside, not the runtime
	}
	slog.Warn("Service proxied as running but container is down — self-healing", "service", service)

	fixedPort := false
	if img, found := m.cfg.Images.Get(service); found {
		fixedPort = img.ServiceExternalPort > 0
	}
	m.markCrashed(service, containerName, extPort, fixedPort, "proxy could not reach it and the container is not running")
	if _, err := m.StartService(service); err != nil {
		slog.Error("Self-heal restart failed", "service", service, "error", err)
		return
	}
	slog.Info("Self-heal restart issued", "service", service)
}

// markCrashed captures the container's last log lines BEFORE removing it
// (services do not run with --rm), then flips the task state.
func (m *Manager) markCrashed(service, containerName string, externalPort int, fixedPort bool, reason string) {
	logs := ""
	if out, err := m.exec("logs", "--tail", "50", containerName).CombinedOutput(); err == nil {
		logs = string(out)
	} else {
		logs = fmt.Sprintf("failed to fetch logs: %v - %s", err, out)
	}
	m.exec("rm", containerName).Run()

	m.mu.Lock()
	delete(m.running, service)
	if info, ok := m.tasks[service]; ok {
		info.Status = api.TaskStatusCrashed
		info.ExternalPort = 0
		info.Logs = "service exited after start (" + reason + "):\n" + logs
	}
	m.mu.Unlock()

	if !fixedPort {
		m.cfg.Ports.Release(externalPort)
	}
	slog.Error("Service crashed after start", "service", service, "reason", reason)
}
