// Package procstats describes the running server process for the admin stats
// endpoints every tie server exposes (filehost, triplestore, tie-smb): its
// build, uptime and Go runtime memory. It is the same block in every reply, so
// a dashboard reads all servers alike.
package procstats

import (
	"runtime"
	"time"

	"github.com/uidbz/tie/version"
)

// started approximates the process start: package initialization runs before
// main.
var started = time.Now()

// Process is the "process" object of an admin stats reply. Fields are only
// ever added.
type Process struct {
	Server        string       `json:"server"`
	Build         version.Info `json:"build"`
	Started       string       `json:"started"`
	UptimeSeconds int64        `json:"uptime_seconds"`
	Goroutines    int          `json:"goroutines"`
	// HeapAllocBytes is live heap; HeapSysBytes what the heap holds from the
	// OS; SysBytes everything the runtime holds from the OS.
	HeapAllocBytes uint64 `json:"heap_alloc_bytes"`
	HeapSysBytes   uint64 `json:"heap_sys_bytes"`
	SysBytes       uint64 `json:"sys_bytes"`
	NumGC          uint32 `json:"num_gc"`
}

// Snapshot reads the current process state. runtime.ReadMemStats stops the
// world briefly (microseconds), which is fine for an endpoint polled every few
// seconds.
func Snapshot(server string) Process {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return Process{
		Server:         server,
		Build:          version.Get(),
		Started:        started.UTC().Format(time.RFC3339),
		UptimeSeconds:  int64(time.Since(started).Seconds()),
		Goroutines:     runtime.NumGoroutine(),
		HeapAllocBytes: m.HeapAlloc,
		HeapSysBytes:   m.HeapSys,
		SysBytes:       m.Sys,
		NumGC:          m.NumGC,
	}
}
