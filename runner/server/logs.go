package server

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/uidbz/tie/runner/dispatch"
	"github.com/uidbz/tie/runner/sec"
)

// jobLogHandler serves one job's complete log.
//
// The job record deliberately keeps only a bounded view of a container's
// output (see runner/joblog): a stored value is indexed byte by byte, so a
// log of any size makes every read of the job, and the collection's whole
// index, pay for it. The bytes themselves go to a file beside the store, and
// this endpoint serves that file. It honors Range, so a client following a
// running job asks for the bytes after what it already printed instead of
// re-reading the log on every poll.
//
// Authorization is the job image's DeployKey, as for cancel: the file holds
// strictly more than the bounded copy that /api/status already returns.
//
// 404 means there is no separate file to read — the job's log stayed small
// enough to live in the record, it predates log files, or it has been reaped.
// The status record still carries whatever there is in all of those cases.
// A job owned by another runner is answered by forwarding, as for status.
func (s *Server) jobLogHandler(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("jobid")
	deployManager := sec.GetBaseURL(r)

	job, ok := s.d.Sched.LiveCopy(jobID)
	if !ok {
		job, ok = s.d.Store.GetJob(jobID)
	}
	if !ok {
		http.Error(w, "no job with ID "+jobID, http.StatusNotFound)
		return
	}
	if job.DeployManager != "" && job.DeployManager != deployManager {
		slog.Info("Forwarding log request to backend", "job_id", jobID, "backend", job.DeployManager)
		dispatch.Forward(nil, job.DeployManager, w, r)
		return
	}

	user, pass, hasAuth := r.BasicAuth()
	if !s.d.Auth.ValidateDeployKey(s.d.Images, job.Handler, user, pass, hasAuth) {
		w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// A running job's log is buffered on its way to the file; a reader wants
	// everything printed so far, so make the file current before serving it.
	s.d.Sched.FlushLog(jobID)

	path, ok := s.d.Store.JobLogFile(jobID)
	if !ok {
		http.Error(w, "no log file for job "+jobID+": the job record holds its log", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		slog.Error("Could not open job log file", "job_id", jobID, "path", path, "error", err)
		http.Error(w, "could not read the log for this job", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "could not read the log for this job", http.StatusInternalServerError)
		return
	}
	// ServeContent gives a follower what it needs: Range requests, ETag and
	// Last-Modified, and a 416 when an offset points past a file that was
	// replaced under it.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	slog.Debug("Serving job log", "job_id", jobID, "path", filepath.Base(path), "bytes", fi.Size())
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), f)
}
