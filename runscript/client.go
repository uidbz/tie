package runscript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/uidbz/tie/io/compose"
	"github.com/uidbz/tie/io/putlib"
	"github.com/uidbz/tie/runclient"
	"github.com/uidbz/tie/runner/api"
)

// Client is the script global: a runner, an optional store override and an
// optional injected app. It is immutable; with returns a configured copy.
// Copies share the session (steps, filehost cache, failure flag).
type Client struct {
	s       *session
	runner  string
	store   string
	appHash string
	debug   bool
}

// OpaqueType names the handle's script type.
func (*Client) OpaqueType() string { return "Client" }

// newClient builds the script global. Debug starts on when the process runs
// with request dumps on (TIE_DEBUG, which a brand's debug variable maps to),
// so a command-line --debug reaches the jobs a script submits.
func newClient(s *session) *Client {
	return &Client{s: s, runner: s.brand.seedRunner(), debug: os.Getenv("TIE_DEBUG") != ""}
}

var withKeys = []string{"app", "debug", "runner", "store"}

// With returns a copy of the client configured by cfg. Keys: runner (URL or
// bare host), store, debug (bool), app (a path or URL of an app to inject
// into later runs; "" returns to the runner's built-in app).
func (c *Client) With(cfg map[string]any) (*Client, error) {
	n := *c
	keys := make([]string, 0, len(cfg))
	for k := range cfg {
		keys = append(keys, k)
	}
	sort.Strings(keys) // runner and store before app, deterministically
	for _, k := range keys {
		v := cfg[k]
		switch k {
		case "runner":
			s, ok := v.(string)
			if !ok {
				return nil, c.s.fail(errors.New("with: runner must be a string"))
			}
			n.runner = normalizeRunner(s)
		case "store":
			s, ok := v.(string)
			if !ok {
				return nil, c.s.fail(errors.New("with: store must be a string"))
			}
			n.store = s
		case "debug":
			b, ok := v.(bool)
			if !ok {
				return nil, c.s.fail(errors.New("with: debug must be a bool"))
			}
			n.debug = b
		case "app":
			// handled below, once runner and store are final
		default:
			return nil, c.s.fail(fmt.Errorf("with: unknown key %q (known: %s)", k, strings.Join(withKeys, ", ")))
		}
	}
	if v, ok := cfg["app"]; ok {
		p, isStr := v.(string)
		if !isStr {
			return nil, c.s.fail(errors.New("with: app must be a string"))
		}
		if p == "" {
			n.appHash = ""
		} else {
			h, err := n.uploadApp(p)
			if err != nil {
				return nil, c.s.fail(err)
			}
			n.appHash = h
		}
	}
	return &n, nil
}

// Args are the command-line arguments after the script name.
func (c *Client) Args() []string {
	if c.s.args == nil {
		return []string{}
	}
	return append([]string(nil), c.s.args...)
}

// Headless reports whether the process has no GUI (progress is printed as
// plain lines).
func (c *Client) Headless() bool { return c.s.headless }

// Runner is the runner jobs are submitted to.
func (c *Client) Runner() string { return c.runner }

func (c *Client) filehost() (host, store string, err error) {
	return c.s.filehost(c.runner, c.store)
}

// uploadApp uploads the app that later jobs inject. A URL is downloaded to a
// temp dir first.
func (c *Client) uploadApp(appPath string) (string, error) {
	host, store, err := c.filehost()
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(appPath, "http://") || strings.HasPrefix(appPath, "https://") {
		dir, cleanup, err := c.fetchAppURL(appPath)
		if err != nil {
			return "", err
		}
		defer cleanup()
		appPath = dir
	}
	fmt.Fprint(c.s.stdout, "Uploading App...")
	status := putlib.Upload(host, appPath, putlib.PutConfig{Store: store})
	if status.ErrorMsg != "" {
		return "", errors.New("upload error: " + status.ErrorMsg)
	}
	fmt.Fprintln(c.s.stdout, " Done!")
	return status.LastItem.Hash, nil
}

// Upload uploads a file or directory and returns a handle to its hash.
func (c *Client) Upload(path string) (*Upload, error) {
	host, store, err := c.filehost()
	if err != nil {
		return nil, c.s.fail(err)
	}
	h, err := runclient.Upload(host, path, store)
	if err != nil {
		return nil, c.s.fail(fmt.Errorf("upload error: %w", err))
	}
	return &Upload{c: c, hash: h}, nil
}

// NoInput uploads an empty directory, for jobs that take no input.
func (c *Client) NoInput() (*Upload, error) {
	host, store, err := c.filehost()
	if err != nil {
		return nil, c.s.fail(err)
	}
	h, err := compose.UploadEmptyDir(host, store)
	if err != nil {
		return nil, c.s.fail(fmt.Errorf("upload error: %w", err))
	}
	return &Upload{c: c, hash: h}, nil
}

// UploadBatch uploads several paths into one tree, flattened to base names.
func (c *Client) UploadBatch(paths []string) (*Upload, error) { return c.uploadMany(paths, true) }

// UploadFullPath uploads several paths into one tree, keeping directories.
func (c *Client) UploadFullPath(paths []string) (*Upload, error) { return c.uploadMany(paths, false) }

func (c *Client) uploadMany(paths []string, oneLevel bool) (*Upload, error) {
	host, store, err := c.filehost()
	if err != nil {
		return nil, c.s.fail(err)
	}
	h, err := runclient.UploadBatch(host, paths, oneLevel, store)
	if err != nil {
		return nil, c.s.fail(fmt.Errorf("upload error: %w", err))
	}
	return &Upload{c: c, hash: h}, nil
}

// Download fetches the tree at hash into destination.
func (c *Client) Download(hash, destination string) error {
	if hash == "" {
		return c.s.fail(errors.New("download error: no hash given"))
	}
	host, _, err := c.filehost()
	if err != nil {
		return c.s.fail(err)
	}
	if err := runclient.Download(host, hash, destination); err != nil {
		return c.s.fail(fmt.Errorf("download error: %w", err))
	}
	return nil
}

// Run runs image as jobType on the tree at hash.
func (c *Client) Run(ctx context.Context, image, jobType, hash string, settings map[string]any) (*Run, error) {
	return c.run(ctx, image, jobType, hash, settings)
}

// RunCPU runs image as a CPU job.
func (c *Client) RunCPU(ctx context.Context, image, hash string, settings map[string]any) (*Run, error) {
	return c.run(ctx, image, "CPUv1", hash, settings)
}

// RunGPU runs image as a GPU job.
func (c *Client) RunGPU(ctx context.Context, image, hash string, settings map[string]any) (*Run, error) {
	return c.run(ctx, image, "GPUv1", hash, settings)
}

// run submits one job and waits for it. A failed job raises; its text is the
// job's own error message.
func (c *Client) run(ctx context.Context, image, jobType, inputHash string, settings map[string]any) (*Run, error) {
	b, err := json.Marshal(settings)
	if err != nil {
		return nil, c.s.fail(fmt.Errorf("run error: settings: %w", err))
	}
	req := api.JobRequest{
		JobType:   jobType,
		Handler:   image,
		InputHash: inputHash,
		AppHash:   c.appHash,
		Settings:  b,
		Debug:     c.debug,
	}
	status, err := runclient.StartRunCtx(ctx, c.runner, c.s.headless, req)
	if err != nil {
		msg := strings.TrimSpace(status.ErrorMsg)
		if errors.Is(err, runclient.ErrJobFailed) && msg != "" {
			return nil, c.s.fail(fmt.Errorf("run error: %s", msg))
		}
		return nil, c.s.fail(fmt.Errorf("run error: %w", err))
	}
	return &Run{c: c, status: status}, nil
}
