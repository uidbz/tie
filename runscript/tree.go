package runscript

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/uidbz/tie/io/compose"
	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/runclient"
)

// Tree selects part of one or more existing output trees to become a job's
// input. Nothing is downloaded and no file content is re-uploaded: selection
// walks directory manifests only and emits one new manifest, so a hand-off
// costs a few KB however much data it references.
//
// Builders are copy-on-write: each returns a new Tree with deep-cloned
// sources, so a reused prefix never accumulates another branch's selectors
// (base.file(x) and base.file(y) stay independent). A builder that cannot
// apply (a second glob, as() on several files, no source) raises at its
// own line.
type Tree struct {
	c       *Client
	sources []compose.Spec
	cache   *treeCache
}

// OpaqueType names the handle's script type.
func (*Tree) OpaqueType() string { return "Tree" }

// treeCache memoises one tree's composed manifest hash. key is the resolved
// specs it was built from, so remembering a step again yields a new compose
// instead of a stale hash.
type treeCache struct {
	mu   sync.Mutex
	key  string
	hash string
}

func newTree(c *Client, sources []compose.Spec) *Tree {
	return &Tree{c: c, sources: sources, cache: &treeCache{}}
}

func (t *Tree) derive() *Tree {
	out := *t
	out.cache = &treeCache{}
	out.sources = cloneSources(t.sources)
	return &out
}

func cloneSources(specs []compose.Spec) []compose.Spec {
	out := make([]compose.Spec, len(specs))
	for i, s := range specs {
		s.Paths = slices.Clone(s.Paths)
		out[i] = s
	}
	return out
}

// rememberStep and stepHash guard the session's step registry.
func (s *session) rememberStep(name, hash string) {
	s.stepMu.Lock()
	defer s.stepMu.Unlock()
	if s.steps == nil {
		s.steps = make(map[string]string)
	}
	s.steps[name] = hash
}

func (s *session) stepHash(name string) (string, bool) {
	s.stepMu.Lock()
	defer s.stepMu.Unlock()
	h, ok := s.steps[name]
	return h, ok
}

// Tree selects from the tree at hash.
func (c *Client) Tree(hash string) *Tree {
	return newTree(c, []compose.Spec{{Hash: hash}})
}

// From selects from the output a prior step recorded with remember (or seed).
func (c *Client) From(step string) *Tree {
	return newTree(c, []compose.Spec{{FromStep: step}})
}

// Merge combines trees into one input set.
func (c *Client) Merge(trees []any) (*Tree, error) {
	return newTree(c, nil).Merge(trees)
}

// Has reports whether a step's output is recorded, so a script can seed it
// from a previous run's copy only when this script did not produce it.
func (c *Client) Has(step string) bool {
	_, ok := c.s.stepHash(step)
	return ok
}

// Seed records a step's output without running it, from a hash or a local
// directory (which is uploaded). Pointing the steps a script skips at a
// previous run's output makes the rest of the script unchanged.
func (c *Client) Seed(step, hashOrPath string) error {
	if metadata.IsHexHash(hashOrPath) {
		c.s.rememberStep(step, hashOrPath)
		return nil
	}
	host, store, err := c.filehost()
	if err != nil {
		return c.s.fail(fmt.Errorf("seed %q: %w", step, err))
	}
	hash, err := runclient.Upload(host, hashOrPath, store)
	if err != nil {
		return c.s.fail(fmt.Errorf("seed %q: %w", step, err))
	}
	c.s.rememberStep(step, hash)
	return nil
}

// Tree selects from this run's output.
func (r *Run) Tree() *Tree {
	return newTree(r.c, []compose.Spec{{Hash: r.status.OutputHash}})
}

// Remember records this run's output under a step name, for from(name)
// later. It returns the run, so it chains.
func (r *Run) Remember(step string) (*Run, error) {
	if err := r.need("remember"); err != nil {
		return nil, err
	}
	r.c.s.rememberStep(step, r.status.OutputHash)
	return r, nil
}

// From switches the source for the selectors that follow, so one chain can
// draw from several steps.
func (t *Tree) From(step string) *Tree {
	out := t.derive()
	out.sources = append(out.sources, compose.Spec{FromStep: step})
	return out
}

// File selects one path from the current source. The file lands at its base
// name, matching uploadBatch's flattening.
func (t *Tree) File(p string) (*Tree, error) { return t.Files([]string{p}) }

// Files selects several exact paths from the current source.
func (t *Tree) Files(paths []string) (*Tree, error) {
	return t.modify(func(s *compose.Spec) error {
		s.Paths = append(s.Paths, paths...)
		return nil
	})
}

// Glob selects the entries of one directory matching a pattern (not
// recursive, subdirectories skipped). A pattern may carry a directory
// prefix, such as "retrieval/*.tsv".
func (t *Tree) Glob(pattern string) (*Tree, error) {
	return t.modify(func(s *compose.Spec) error {
		if s.Glob != "" {
			return fmt.Errorf("glob(%q): source already has glob %q; start a new from()", pattern, s.Glob)
		}
		s.Glob = pattern
		return nil
	})
}

// As renames the selected file. It applies to the most recent selector, which
// must name exactly one file; renaming keeps two flattened files with one
// base name apart.
func (t *Tree) As(name string) (*Tree, error) {
	return t.modify(func(s *compose.Spec) error {
		if s.Glob != "" {
			return fmt.Errorf("as(%q): cannot rename a glob match", name)
		}
		if len(s.Paths) != 1 {
			return fmt.Errorf("as(%q): renames exactly one file, but %d are selected", name, len(s.Paths))
		}
		s.As = name
		return nil
	})
}

// Optional marks every selector so far as tolerant of absence: a missing path
// yields nothing instead of an error.
func (t *Tree) Optional() (*Tree, error) {
	if len(t.sources) == 0 {
		return nil, t.c.s.fail(errors.New("optional(): nothing selected yet"))
	}
	out := t.derive()
	for i := range out.sources {
		out.sources[i].Optional = true
	}
	return out, nil
}

// Merge folds other trees' selections into this one.
func (t *Tree) Merge(trees []any) (*Tree, error) {
	out := t.derive()
	for i, raw := range trees {
		other, ok := raw.(*Tree)
		if !ok {
			return nil, t.c.s.fail(fmt.Errorf("merge: element %d is %T, not a tree", i, raw))
		}
		out.sources = append(out.sources, cloneSources(other.sources)...)
	}
	return out, nil
}

// modify applies fn to the current (last) source, which must exist.
func (t *Tree) modify(fn func(*compose.Spec) error) (*Tree, error) {
	if len(t.sources) == 0 {
		return nil, t.c.s.fail(errors.New("select: no source; start with " + t.c.s.brand.globalName() + ".from(step) or .tree(hash)"))
	}
	out := t.derive()
	if err := fn(&out.sources[len(out.sources)-1]); err != nil {
		return nil, t.c.s.fail(err)
	}
	return out, nil
}

func (t *Tree) resolvedSpecs() ([]compose.Spec, error) {
	specs, err := compose.ResolveSteps(t.sources, t.c.s.stepHash)
	var unresolved *compose.UnresolvedStepError
	if errors.As(err, &unresolved) {
		g := t.c.s.brand.globalName()
		return nil, fmt.Errorf("%w; run it with .remember(%q) first, or use %s.seed(%q, hashOrPath)",
			err, unresolved.Step, g, unresolved.Step)
	}
	return specs, err
}

// resolve composes and uploads the input manifest and returns its hash. Only
// directory manifests are fetched and one manifest is written.
func (t *Tree) resolve() (string, error) {
	specs, err := t.resolvedSpecs()
	if err != nil {
		return "", t.c.s.fail(err)
	}
	c := t.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	key := fmt.Sprintf("%+v", specs)
	if c.hash != "" && c.key == key {
		return c.hash, nil
	}
	host, store, err := t.c.filehost()
	if err != nil {
		return "", t.c.s.fail(err)
	}
	hash, err := compose.Build(host, store, specs)
	if err != nil {
		return "", t.c.s.fail(err)
	}
	c.key, c.hash = key, hash
	return hash, nil
}

// Hash composes and uploads the input manifest and returns its hash.
func (t *Tree) Hash() (string, error) { return t.resolve() }

// Run runs image as jobType on the composed tree.
func (t *Tree) Run(ctx context.Context, image, jobType string, settings map[string]any) (*Run, error) {
	return t.run(ctx, image, jobType, settings)
}

// RunCPU runs image as a CPU job on the composed tree.
func (t *Tree) RunCPU(ctx context.Context, image string, settings map[string]any) (*Run, error) {
	return t.run(ctx, image, "CPUv1", settings)
}

// RunGPU runs image as a GPU job on the composed tree.
func (t *Tree) RunGPU(ctx context.Context, image string, settings map[string]any) (*Run, error) {
	return t.run(ctx, image, "GPUv1", settings)
}

func (t *Tree) run(ctx context.Context, image, jobType string, settings map[string]any) (*Run, error) {
	hash, err := t.resolve()
	if err != nil {
		return nil, err
	}
	return t.c.run(ctx, image, jobType, hash, settings)
}

// Download materialises the composed tree locally. Selection itself never
// downloads; this is for when the files are wanted.
func (t *Tree) Download(destination string) error {
	hash, err := t.resolve()
	if err != nil {
		return err
	}
	return t.c.Download(hash, destination)
}
