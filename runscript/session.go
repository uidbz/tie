package runscript

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uidbz/tie/runclient"
)

// session is the state one script run shares across every handle it makes:
// the brand, the arguments, the sticky failure flag, the step registry and
// the filehost cache. One script runs per process, but nothing here is
// package-global, so tests can run scripts side by side.
type session struct {
	brand    Brand
	args     []string
	headless bool
	stdout   io.Writer
	stderr   io.Writer

	failed atomic.Bool

	stepMu sync.Mutex
	steps  map[string]string // step name -> recorded output hash

	fhMu    sync.Mutex
	fhCache map[string]filehostEntry
}

// fail records a sticky failure and returns err, so a step raises with
// return s.fail(err). A script that recovers with try still exits 1.
func (s *session) fail(err error) error {
	if err != nil {
		s.failed.Store(true)
	}
	return err
}

// filehostEntry is one cached /api/filehost reply. The error is cached too:
// within one script a runner that fails the lookup fails consistently.
type filehostEntry struct {
	host  string
	store string
	err   error
	at    time.Time
}

// filehostErrTTL is how long a failed lookup is reused before a retry.
var filehostErrTTL = 30 * time.Second

// filehost returns the runner's filehost URL and upload store, asking the
// runner once per runner URL. override, when set, replaces the store.
func (s *session) filehost(runner, override string) (host, store string, err error) {
	if runner == "" {
		return "", "", errors.New("no runner: set it with with({runner: ...}) or the " + s.runnerHint())
	}
	s.fhMu.Lock()
	e, ok := s.fhCache[runner]
	s.fhMu.Unlock()
	if !ok || (e.err != nil && time.Since(e.at) > filehostErrTTL) {
		e = filehostEntry{at: time.Now()}
		e.host, e.store, e.err = runclient.GetFilehostStore(runner)
		s.fhMu.Lock()
		if s.fhCache == nil {
			s.fhCache = map[string]filehostEntry{}
		}
		s.fhCache[runner] = e
		s.fhMu.Unlock()
	}
	if e.err != nil {
		return "", "", fmt.Errorf("can't get the filehost from the runner: %w", e.err)
	}
	store = e.store
	if override != "" {
		store = override
	}
	return e.host, store, nil
}

func (s *session) runnerHint() string {
	if s.brand.RunnerEnvVar != "" {
		return s.brand.RunnerEnvVar + " environment variable"
	}
	return "runner environment variable"
}
