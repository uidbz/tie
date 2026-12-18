package runscript

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/uidbz/tie/io/compose"
	"github.com/uidbz/tie/runclient"
	"github.com/uidbz/tie/runner/api"
)

// Upload is the result of an upload: a tree hash that jobs can take as input.
type Upload struct {
	c    *Client
	hash string
}

// OpaqueType names the handle's script type.
func (*Upload) OpaqueType() string { return "Upload" }

// Hash is the uploaded tree's hash.
func (u *Upload) Hash() string { return u.hash }

// Run runs image as jobType on the uploaded tree.
func (u *Upload) Run(ctx context.Context, image, jobType string, settings map[string]any) (*Run, error) {
	return u.c.run(ctx, image, jobType, u.hash, settings)
}

// RunCPU runs image as a CPU job on the uploaded tree.
func (u *Upload) RunCPU(ctx context.Context, image string, settings map[string]any) (*Run, error) {
	return u.c.run(ctx, image, "CPUv1", u.hash, settings)
}

// RunGPU runs image as a GPU job on the uploaded tree.
func (u *Upload) RunGPU(ctx context.Context, image string, settings map[string]any) (*Run, error) {
	return u.c.run(ctx, image, "GPUv1", u.hash, settings)
}

// Run is a finished job. A job that failed never becomes a Run: the step
// that submitted it raised.
type Run struct {
	c      *Client
	status api.JobStatus
}

// OpaqueType names the handle's script type.
func (*Run) OpaqueType() string { return "Run" }

// Hash is the job's output tree hash (same as OutputHash).
func (r *Run) Hash() string { return r.status.OutputHash }

// OutputHash is the job's output tree hash.
func (r *Run) OutputHash() string { return r.status.OutputHash }

// InputHash is the tree the job ran on.
func (r *Run) InputHash() string { return r.status.InputHash }

// JobID is the runner's id for the job.
func (r *Run) JobID() string { return r.status.JobID }

// Status is the job's final status (done, failed, cancelled).
func (r *Run) Status() string { return r.status.Status }

// Log is the job's log as the runner recorded it.
func (r *Run) Log() string { return r.status.Log }

// Percent is the last reported progress, rounded to one decimal.
func (r *Run) Percent() float64 { return math.Round(float64(r.status.Percent)*10) / 10 }

// AppOutput is the job's log without the runner's image-pull chatter and
// protocol lines. Lines are split on '\n' with no length limit.
func (r *Run) AppOutput() string {
	var b strings.Builder
	for _, txt := range strings.SplitAfter(r.status.Log, "\n") {
		line := strings.TrimRight(txt, "\r\n")
		if line == "" && txt == "" {
			continue
		}
		if isRunnerNoise(line) {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// isRunnerNoise reports the image-pull progress lines and the runner's
// "#!NAME ..." protocol lines, which AppOutput strips.
func isRunnerNoise(txt string) bool {
	if len(txt) > 2 && txt[0] == '#' && txt[1] == '!' && txt[2] >= 'A' && txt[2] <= 'Z' {
		return true
	}
	for _, p := range []string{"Pull complete", "Download complete", "Extracting", "Verifying", "Downloading", "Pulling from"} {
		if strings.HasPrefix(txt, p) {
			return true
		}
		// "<id or tag>: <progress>": the token before the colon has no spaces.
		if i := strings.Index(txt, ": "); i > 0 && !strings.ContainsAny(txt[:i], " \t") && strings.HasPrefix(txt[i+2:], p) {
			return true
		}
	}
	for _, p := range []string{"Digest: sha256:", "Status: Image is up to date"} {
		if strings.HasPrefix(txt, p) {
			return true
		}
	}
	return false
}

func (r *Run) need(what string) error {
	if r.status.OutputHash == "" {
		return r.c.s.fail(fmt.Errorf("%s error: the run produced no output (empty output hash)", what))
	}
	return nil
}

// Download materialises the run's output at destination and returns the run,
// so a script can keep chaining.
func (r *Run) Download(destination string) (*Run, error) {
	if err := r.need("download"); err != nil {
		return nil, err
	}
	host, _, err := r.c.filehost()
	if err != nil {
		return nil, r.c.s.fail(err)
	}
	if err := runclient.Download(host, r.status.OutputHash, destination); err != nil {
		return nil, r.c.s.fail(fmt.Errorf("download error: %w", err))
	}
	return r, nil
}

// Run runs image as jobType on this run's output.
func (r *Run) Run(ctx context.Context, image, jobType string, settings map[string]any) (*Run, error) {
	return r.chain(ctx, image, jobType, settings)
}

// RunCPU runs image as a CPU job on this run's output.
func (r *Run) RunCPU(ctx context.Context, image string, settings map[string]any) (*Run, error) {
	return r.chain(ctx, image, "CPUv1", settings)
}

// RunGPU runs image as a GPU job on this run's output.
func (r *Run) RunGPU(ctx context.Context, image string, settings map[string]any) (*Run, error) {
	return r.chain(ctx, image, "GPUv1", settings)
}

func (r *Run) chain(ctx context.Context, image, jobType string, settings map[string]any) (*Run, error) {
	if r.status.OutputHash == "" {
		return nil, r.c.s.fail(errors.New("run error: the previous job produced no output"))
	}
	return r.c.run(ctx, image, jobType, r.status.OutputHash, settings)
}

// Files lists the entries at the top of the run's output tree as records
// {name, path, size, isDir, hash}.
func (r *Run) Files() ([]any, error) {
	if err := r.need("files"); err != nil {
		return nil, err
	}
	host, _, err := r.c.filehost()
	if err != nil {
		return nil, r.c.s.fail(err)
	}
	items, err := compose.DirTree(host, r.status.OutputHash, "")
	if err != nil {
		return nil, r.c.s.fail(fmt.Errorf("files error: %w", err))
	}
	if len(items) != 1 {
		return nil, r.c.s.fail(fmt.Errorf("files error: output %s yielded %d root items, expected one directory", r.status.OutputHash, len(items)))
	}
	if items[0].MediaType == "file" {
		return nil, r.c.s.fail(fmt.Errorf("files error: output %s is a single file, not a directory tree", r.status.OutputHash))
	}
	return itemRecords(items[0].Children), nil
}

func itemRecords(items []*compose.DirItem) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"name":  it.Name,
			"path":  it.Path,
			"size":  int64(it.Size),
			"isDir": it.MediaType != "file",
			"hash":  it.Hash,
		})
	}
	return out
}
