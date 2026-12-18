package runscript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/runclient"
	"github.com/uidbz/tie/runner/api"
)

// Pipeline builds a step graph for the runner to sequence. It is the
// declarative counterpart to runCPU: instead of submitting one job and
// waiting, a script declares every step and hands the whole graph over, after
// which the client may exit; the runner composes each step's input and submits
// it when its predecessors are done.
//
// A step's input is a selector chain that is never resolved client-side:
// from("x") inside a pipeline names a step of this graph, which the runner
// resolves against its own job store. One selector vocabulary serves both
// modes.
type Pipeline struct {
	c     *Client
	name  string
	seeds map[string]string
	steps []api.PipelineStep
}

// OpaqueType names the handle's script type.
func (*Pipeline) OpaqueType() string { return "Pipeline" }

// Pipeline starts a graph. Nothing is submitted until submit or run.
func (c *Client) Pipeline(name string) *Pipeline {
	return &Pipeline{c: c, name: name, seeds: map[string]string{}}
}

// Seed records client-supplied input under a step name, from a tree hash or a
// local directory (which is uploaded). Steps then select from it by name like
// any other predecessor.
func (p *Pipeline) Seed(name, hashOrPath string) (*Pipeline, error) {
	if metadata.IsHexHash(hashOrPath) {
		p.seeds[name] = hashOrPath
		return p, nil
	}
	host, store, err := p.c.filehost()
	if err != nil {
		return nil, p.c.s.fail(err)
	}
	hash, err := runclient.Upload(host, hashOrPath, store)
	if err != nil {
		return nil, p.c.s.fail(fmt.Errorf("seed %q: %w", name, err))
	}
	p.seeds[name] = hash
	return p, nil
}

// StepCPU adds a CPUv1 step.
func (p *Pipeline) StepCPU(name, image string, input any, settings map[string]any) (*Pipeline, error) {
	return p.Step(name, image, "CPUv1", input, settings)
}

// StepGPU adds a GPUv1 step.
func (p *Pipeline) StepGPU(name, image string, input any, settings map[string]any) (*Pipeline, error) {
	return p.Step(name, image, "GPUv1", input, settings)
}

// Step adds a step with an explicit job type. input is a selector chain whose
// from() names refer to other steps of this graph.
func (p *Pipeline) Step(name, image, jobType string, input any, settings map[string]any) (*Pipeline, error) {
	tree, ok := input.(*Tree)
	if !ok {
		return nil, p.c.s.fail(fmt.Errorf("step %q: input is %T, not a selector; use %s.from(step) or .tree(hash)", name, input, p.c.s.brand.globalName()))
	}
	if len(tree.sources) == 0 {
		return nil, p.c.s.fail(fmt.Errorf("step %q: input selects nothing", name))
	}
	body, err := json.Marshal(settings)
	if err != nil {
		return nil, p.c.s.fail(fmt.Errorf("step %q: settings are not JSON-encodable: %w", name, err))
	}
	p.steps = append(p.steps, api.PipelineStep{
		Name:     name,
		Handler:  image,
		JobType:  jobType,
		AppHash:  p.c.appHash,
		Settings: body,
		Inputs:   cloneSources(tree.sources),
	})
	return p, nil
}

func (p *Pipeline) request() api.PipelineRequest {
	return api.PipelineRequest{Name: p.name, Debug: p.c.debug, Seeds: p.seeds, Steps: p.steps}
}

// Submit hands the graph to the runner and returns without waiting. The
// runner owns the run from here, so the script may exit.
func (p *Pipeline) Submit() (*PipelineRun, error) {
	pipeline, err := runclient.SubmitPipeline(p.c.runner, p.request())
	if err != nil {
		return nil, p.c.s.fail(fmt.Errorf("pipeline %q: %w", p.name, err))
	}
	fmt.Fprintf(p.c.s.stdout, "Pipeline %q submitted: %s (%d steps)\n", pipeline.Name, pipeline.PipelineID, len(pipeline.Steps))
	return &PipelineRun{c: p.c, name: p.name, pipeline: pipeline}, nil
}

// Run submits and then waits for the run to finish, reporting each step as it
// changes state. A failed run raises, like wait.
func (p *Pipeline) Run(ctx context.Context) (*PipelineRun, error) {
	run, err := p.Submit()
	if err != nil {
		return nil, err
	}
	return run.Wait(ctx)
}

// PipelineRun is a submitted pipeline. Every accessor reads the snapshot taken
// at submission or by the last wait/refresh/resume, so a script sees a
// consistent view. The handle updates in place, so after a raised wait a
// script that caught the error can still read which step failed from the
// handle it already holds.
type PipelineRun struct {
	c        *Client
	name     string
	pipeline api.Pipeline
}

// OpaqueType names the handle's script type.
func (*PipelineRun) OpaqueType() string { return "PipelineRun" }

// ID is the pipeline id, which a later resume needs.
func (r *PipelineRun) ID() string { return r.pipeline.PipelineID }

// Status is the run's status as of the last refresh.
func (r *PipelineRun) Status() string { return r.pipeline.Status }

// Refresh re-reads the run's state from the runner.
func (r *PipelineRun) Refresh() (*PipelineRun, error) {
	pipeline, err := runclient.GetPipeline(r.c.runner, r.pipeline.PipelineID)
	if err != nil {
		return nil, r.c.s.fail(fmt.Errorf("pipeline %s: %w", r.pipeline.PipelineID, err))
	}
	r.pipeline = pipeline
	return r, nil
}

// Wait blocks until the run reaches a terminal state, printing each step
// transition. A run that failed or was cancelled raises; the handle holds the
// final state.
func (r *PipelineRun) Wait(ctx context.Context) (*PipelineRun, error) {
	pipeline, err := runclient.WaitPipelineCtx(ctx, r.c.runner, r.pipeline.PipelineID, 3*time.Second,
		func(step *api.PipelineStep) {
			w := r.c.s.stdout
			switch step.Status {
			case "running":
				fmt.Fprintf(w, "  %-24s running (%s)\n", step.Name, step.JobID)
			case "done":
				fmt.Fprintf(w, "  %-24s done\n", step.Name)
			case "failed":
				fmt.Fprintf(w, "  %-24s FAILED: %s\n", step.Name, step.ErrorMsg)
			case "skipped":
				fmt.Fprintf(w, "  %-24s skipped: %s\n", step.Name, step.ErrorMsg)
			}
		})
	// Keep the last good snapshot when the wait failed without one, so id()
	// still addresses resume and refresh after a runner outage.
	if pipeline.PipelineID != "" {
		r.pipeline = pipeline
	}
	if err == nil && ctx.Err() != nil {
		// A cancelled watch is benign to runclient; surface it so the
		// cancelled script stops and exits 1. The run goes on on the runner.
		err = fmt.Errorf("watching pipeline %s cancelled: %w", r.pipeline.PipelineID, ctx.Err())
	}
	if err != nil {
		return nil, r.c.s.fail(fmt.Errorf("pipeline %s: %w", r.pipeline.PipelineID, err))
	}
	return r, nil
}

// Failed reports whether the run did not finish successfully.
func (r *PipelineRun) Failed() bool {
	return r.pipeline.Status == "failed" || r.pipeline.Status == "cancelled"
}

// StepStatus is one step's status; "" for an unknown step name.
func (r *PipelineRun) StepStatus(step string) string {
	if s := runclient.Step(&r.pipeline, step); s != nil {
		return s.Status
	}
	return ""
}

// Output is a finished step's output hash, "" if it has none yet.
func (r *PipelineRun) Output(step string) string {
	if s := runclient.Step(&r.pipeline, step); s != nil {
		return s.OutputHash
	}
	return ""
}

// Tree selects from a finished step's output, so post-processing continues
// with the same selectors the graph was written with.
func (r *PipelineRun) Tree(step string) (*Tree, error) {
	hash := r.Output(step)
	if hash == "" {
		return nil, r.c.s.fail(fmt.Errorf("step %q has no output to select from (status %q)", step, r.StepStatus(step)))
	}
	return r.c.Tree(hash), nil
}

// Download materialises a finished step's output locally.
func (r *PipelineRun) Download(step, destination string) error {
	hash := r.Output(step)
	if hash == "" {
		return r.c.s.fail(fmt.Errorf("step %q has no output to download (status %q)", step, r.StepStatus(step)))
	}
	return r.c.Download(hash, destination)
}

// Resume re-runs whatever did not complete, reusing every step that already
// produced output.
func (r *PipelineRun) Resume() (*PipelineRun, error) { return r.resume("") }

// ResumeFrom re-runs the named step and everything downstream of it, even
// steps that succeeded: their input is composed from an output that is about
// to be replaced.
func (r *PipelineRun) ResumeFrom(step string) (*PipelineRun, error) { return r.resume(step) }

// deployKey resolves the key the runner requires to resume: resuming submits
// the steps' jobs, and the runner authorizes that against the entry step's
// image.
func (r *PipelineRun) deployKey() (string, error) {
	image := runclient.EntryHandler(&r.pipeline)
	if r.c.s.brand.DeployKeys == nil {
		return "", fmt.Errorf("resume: no deploy key source, so the key for %s cannot be found", image)
	}
	return r.c.s.brand.DeployKeys(image)
}

func (r *PipelineRun) resume(from string) (*PipelineRun, error) {
	if r.pipeline.PipelineID == "" {
		return nil, r.c.s.fail(errors.New("resume: pipeline was never submitted"))
	}
	key, err := r.deployKey()
	if err != nil {
		return nil, r.c.s.fail(err)
	}
	pipeline, err := runclient.ResumePipeline(r.c.runner, r.pipeline.PipelineID, key, from, nil)
	if err != nil {
		return nil, r.c.s.fail(fmt.Errorf("resume %s: %w", r.pipeline.PipelineID, err))
	}
	r.pipeline = pipeline
	return r, nil
}
