package runclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrLogOffset is what a ranged log fetch returns when the runner no longer
// has the bytes asked for (HTTP 416): the log file was replaced or reaped
// under a follower. The caller resets its offset and reads from the start.
var ErrLogOffset = errors.New("log offset is no longer valid")

// logTimeout bounds one log download rather than one status poll: a complete
// log can be hundreds of megabytes, and a follower on a slow link should get a
// partial read it can resume, not a 30s default.
const logTimeout = 5 * time.Minute

// GetLog streams a job's complete log from a runner into w, starting at byte
// offset from (0 for the whole log), and reports how many bytes it wrote.
//
// The runner keeps the complete log in a file beside its store and only a
// bounded view of it in the job record, so a client that wants everything —
// or the next chunk of a growing log — reads it here. The endpoint honors
// Range, so following a running job costs the new bytes instead of the whole
// log on every poll.
//
// Authorization is the job image's DeployKey, the same one cancel needs: the
// file holds more than the bounded copy /api/status returns. ErrNotFound means
// this runner has no log file for the job (its log stayed small enough for the
// record, it predates log files, or it has been reaped) — the status record
// still carries whatever there is. ErrUnauthorized means the key was missing
// or wrong, and ErrLogOffset that the offset needs resetting.
func GetLog(ctx context.Context, runner, jobID, deployKey string, from int64, w io.Writer) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()

	base, key := normalizeTarget(runner, deployKey)
	u := base + "/api/logs/" + seg(jobID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, fmt.Errorf("GET %s: %w", u, err)
	}
	if from > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	if key != "" {
		req.SetBasicAuth(AuthUser, key)
		debugDump(http.MethodGet, u, AuthUser, key)
	}

	resp, err := shared.Do(req)
	if err != nil {
		return 0, fmt.Errorf("GET %s: %w", u, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return 0, ErrLogOffset
	case resp.StatusCode >= http.StatusBadRequest:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, &HTTPError{Method: http.MethodGet, URL: u, Status: resp.StatusCode, Body: truncateBody(body, 512)}
	}
	n, err := io.Copy(w, resp.Body)
	if err != nil {
		return n, fmt.Errorf("GET %s: reading log: %w", u, err)
	}
	return n, nil
}
