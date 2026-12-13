package glbx

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// BuildResult is the `glbx build --result` outcome.
type BuildResult struct {
	Key      string `json:"key"`
	Identity string `json:"identity"`
	State    string `json:"state"` // success | cached | failed
	Manifest string `json:"manifest"`
	Log      string `json:"log"`
	Error    string `json:"error"`
}

// Build builds exactly one target with recursion inhibited. The returned
// result is nil if glbx produced none; err is a *LaunchError or *ExitError.
// An ordinary build failure yields a result with State "failed" and an
// *ExitError.
func (c *CLI) Build(ctx context.Context, key, arch, workDir string) (*BuildResult, error) {
	resPath := filepath.Join(workDir, "build-result.json")
	_ = os.Remove(resPath)
	args := c.common([]string{"build", "--target", key, "--no-recurse", "--stream", "--arch", arch, "--result", resPath}, true, true)
	runErr := c.runStreamed(ctx, args...)
	var res BuildResult
	b, err := os.ReadFile(resPath)
	if err != nil {
		return nil, runErr
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, fmt.Errorf("parse %s: %w", resPath, err)
	}
	return &res, runErr
}

// ReproNode is one entry of the reproducibility report.
type ReproNode struct {
	Key                string `json:"key"`
	State              string `json:"state"` // match | mismatch | error
	OriginalManifest   string `json:"original_manifest"`
	ReproducedManifest string `json:"reproduced_manifest"`
	Log                string `json:"log"`
	Error              string `json:"error"`
}

// CheckReproducible rebuilds an already-built target and compares the output
// (`glbx build --check-reproducible`). It returns the target's report entry, or
// nil when no report was written (setup failure).
func (c *CLI) CheckReproducible(ctx context.Context, key, arch, workDir string) (*ReproNode, error) {
	rep := filepath.Join(workDir, "reprod-report.json")
	_ = os.Remove(rep)
	args := c.common([]string{"build", "--check-reproducible", "--target", key, "--report", rep, "--stream", "--arch", arch}, true, true)
	runErr := c.runStreamed(ctx, args...)
	b, err := os.ReadFile(rep)
	if err != nil {
		return nil, runErr
	}
	var report struct {
		Nodes []ReproNode `json:"nodes"`
	}
	if err := json.Unmarshal(b, &report); err != nil {
		return nil, fmt.Errorf("parse %s: %w", rep, err)
	}
	for i := range report.Nodes {
		if report.Nodes[i].Key == key {
			return &report.Nodes[i], runErr
		}
	}
	return nil, fmt.Errorf("reproducibility report has no entry for %s", key)
}

// PublishTarget publishes a built target's blobs, map alias, log and SBOM.
func (c *CLI) PublishTarget(ctx context.Context, key, arch string) error {
	return c.runStreamed(ctx, c.common([]string{"publish", "--target", key, "--arch", arch}, true, true)...)
}

// PublishStaged uploads a built target's blobs (outputs, log, SBOM) but
// withholds its map aliases, writing them to aliasFile instead
// (`glbx publish --target K --aliases-to F`), like the former build job.
func (c *CLI) PublishStaged(ctx context.Context, key, arch, aliasFile string) error {
	return c.runStreamed(ctx, c.common([]string{"publish", "--target", key, "--arch", arch, "--aliases-to", aliasFile}, true, true)...)
}

// PublishAliases sets previously withheld map aliases on the registry
// (`glbx publish --aliases-from F`), like the former publish job.
func (c *CLI) PublishAliases(ctx context.Context, aliasFile, arch string) error {
	return c.runStreamed(ctx, c.common([]string{"publish", "--aliases-from", aliasFile, "--arch", arch}, true, true)...)
}

// PublishManifest publishes a manifest blob and every blob it references,
// without any alias.
func (c *CLI) PublishManifest(ctx context.Context, manifest, arch string) error {
	return c.runStreamed(ctx, c.common([]string{"publish", "--manifest", manifest, "--arch", arch}, true, true)...)
}

// PublishBlobs publishes individual local blobs (e.g. logs) without aliases.
func (c *CLI) PublishBlobs(ctx context.Context, hashes ...string) error {
	if len(hashes) == 0 {
		return nil
	}
	args := []string{"publish"}
	for _, h := range hashes {
		args = append(args, "--blob", h)
	}
	return c.runStreamed(ctx, c.common(args, true, false)...)
}

// Resolver answers `glbx graph --inputs -` queries through a long-lived glbx
// co-process, so the graph is constructed once per process rather than per
// query. It restarts the co-process after a failure. Safe for concurrent use;
// queries are serialized per Resolver.
type Resolver struct {
	cli  *CLI
	arch string

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Reader
	stderr *tailBuffer
}

// NewResolver returns a resolver for arch; the co-process starts lazily.
func (c *CLI) NewResolver(arch string) *Resolver {
	return &Resolver{cli: c, arch: arch}
}

func (r *Resolver) start() error {
	args := r.cli.common([]string{"graph", "--arch", r.arch, "--inputs", "-"}, true, true)
	// The co-process outlives any single request context.
	cmd := r.cli.cmd(context.Background(), args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return &LaunchError{Err: err}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return &LaunchError{Err: err}
	}
	r.stderr = &tailBuffer{max: 16 << 10}
	cmd.Stderr = r.stderr
	if err := cmd.Start(); err != nil {
		return &LaunchError{Err: err}
	}
	r.cmd, r.stdin, r.out = cmd, stdin, bufio.NewReaderSize(stdout, 1<<20)
	return nil
}

func (r *Resolver) stopLocked() {
	if r.cmd == nil {
		return
	}
	_ = r.stdin.Close()
	_ = r.cmd.Cancel()
	_ = r.cmd.Wait()
	r.cmd = nil
}

// Close stops the co-process.
func (r *Resolver) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
}

// ErrResolve is an in-band resolution failure reported by glbx (e.g. a
// dependency is not built): the request was understood but has no answer.
type ErrResolve struct{ Msg string }

func (e *ErrResolve) Error() string { return e.Msg }

// Inputs returns the input blob digests (hex) of key. The set is best
// effort: unresolved lists the parts glbx could not resolve (e.g. a
// dependency whose map entry is not visible yet), which blobs then omit.
func (r *Resolver) Inputs(ctx context.Context, key string) (blobs, unresolved []string, err error) {
	if strings.ContainsAny(key, "\n\r") {
		return nil, nil, fmt.Errorf("invalid key %q", key)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for attempt := 0; ; attempt++ {
		if r.cmd == nil {
			if err := r.start(); err != nil {
				return nil, nil, err
			}
		}
		blobs, unresolved, err := r.query(ctx, key)
		if err == nil {
			return blobs, unresolved, nil
		}
		var re *ErrResolve
		if errors.As(err, &re) {
			return nil, nil, err
		}
		// Transport failure: the co-process died or misbehaved. Restart once.
		stderr := r.stderr.String()
		r.stopLocked()
		if attempt >= 1 || ctx.Err() != nil {
			return nil, nil, fmt.Errorf("glbx inputs co-process: %w (%s)", err, lastLines(stderr, 3))
		}
	}
}

func (r *Resolver) query(ctx context.Context, key string) ([]string, []string, error) {
	type answer struct {
		Key        string   `json:"key"`
		Blobs      []string `json:"blobs"`
		Unresolved []string `json:"unresolved"`
		Error      string   `json:"error"`
	}
	done := make(chan struct{})
	defer close(done)
	cmd := r.cmd
	go func() {
		select {
		case <-ctx.Done():
			// Unblock the read by killing the co-process; it restarts.
			_ = cmd.Cancel()
		case <-done:
		}
	}()
	if _, err := io.WriteString(r.stdin, key+"\n"); err != nil {
		return nil, nil, err
	}
	line, err := r.out.ReadBytes('\n')
	if err != nil {
		return nil, nil, err
	}
	var a answer
	if err := json.Unmarshal(line, &a); err != nil {
		return nil, nil, fmt.Errorf("bad answer: %w", err)
	}
	if a.Key != key {
		return nil, nil, fmt.Errorf("answer for %q, asked %q", a.Key, key)
	}
	if a.Error != "" {
		return nil, nil, &ErrResolve{Msg: a.Error}
	}
	return a.Blobs, a.Unresolved, nil
}
