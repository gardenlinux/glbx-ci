// Package glbx wraps the stable machine-readable glbx CLI interface. glbx-ci
// never imports glbx packages; it runs the glbx executable.
package glbx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"github.com/gardenlinux/glbx-ci/internal/bloom"
)

// InterfaceVersion is the glbx CI interface version this code speaks.
const InterfaceVersion = 1

// CLI describes how to run glbx.
type CLI struct {
	// Path is the glbx executable (default "glbx" on PATH).
	Path string
	// Stub is the exec_env_stub path passed as --stub where relevant ("" lets
	// glbx find its default).
	Stub string
	// ConfDir is the configuration working tree (--conf-dir; "" = cwd search).
	ConfDir string
	// Cache is the object-store directory, passed as $GLBX_CACHE so that every
	// subcommand (including `cache ...`) uses it ("" = glbx default).
	Cache string
	// Env entries are appended to the inherited environment.
	Env []string
	// Stdout/Stderr receive the human-oriented output of long-running
	// commands (build, check, publish). Default: os.Stderr for both, so a
	// command's live output lands in the job log.
	Stdout, Stderr io.Writer
}

func (c *CLI) bin() string {
	if c.Path == "" {
		return "glbx"
	}
	return c.Path
}

func (c *CLI) cmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.bin(), args...)
	cmd.Env = append(os.Environ(), c.Env...)
	if c.Cache != "" {
		cmd.Env = append(cmd.Env, "GLBX_CACHE="+c.Cache)
	}
	if c.ConfDir != "" {
		cmd.Dir = c.ConfDir
	}
	// Kill the whole process group on cancellation: glbx spawns sandboxes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return cmd
}

func (c *CLI) common(args []string, conf, stub bool) []string {
	if conf && c.ConfDir != "" {
		args = append(args, "--conf-dir", c.ConfDir)
	}
	if stub && c.Stub != "" {
		args = append(args, "--stub", c.Stub)
	}
	return args
}

func (c *CLI) out(w io.Writer) io.Writer {
	if w != nil {
		return w
	}
	return os.Stderr
}

// LaunchError means glbx could not be started or was killed by a signal: an
// infrastructure failure, never an ordinary build failure.
type LaunchError struct{ Err error }

func (e *LaunchError) Error() string { return "glbx: " + e.Err.Error() }
func (e *LaunchError) Unwrap() error { return e.Err }

// ExitError means glbx ran and exited non-zero.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("glbx exited %d: %s", e.Code, lastLines(e.Stderr, 5))
	}
	return fmt.Sprintf("glbx exited %d", e.Code)
}

func classify(err error, stderr string) error {
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return &LaunchError{Err: fmt.Errorf("killed by signal %v", ws.Signal())}
		}
		return &ExitError{Code: ee.ExitCode(), Stderr: stderr}
	}
	return &LaunchError{Err: err}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.buf) }

// runCapture runs a command whose stdout is machine-readable.
func (c *CLI) runCapture(ctx context.Context, args ...string) ([]byte, error) {
	cmd := c.cmd(ctx, args...)
	var stdout bytes.Buffer
	stderr := &tailBuffer{max: 16 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(stderr, c.out(c.Stderr))
	err := cmd.Run()
	return stdout.Bytes(), classify(err, stderr.String())
}

// runStreamed runs a command whose output is for humans only.
func (c *CLI) runStreamed(ctx context.Context, args ...string) error {
	cmd := c.cmd(ctx, args...)
	stderr := &tailBuffer{max: 16 << 10}
	cmd.Stdout = c.out(c.Stdout)
	cmd.Stderr = io.MultiWriter(stderr, c.out(c.Stderr))
	return classify(cmd.Run(), stderr.String())
}

// CheckInterface verifies the glbx executable speaks InterfaceVersion.
func (c *CLI) CheckInterface(ctx context.Context) error {
	out, err := c.runCapture(ctx, "ci-interface")
	if err != nil {
		return fmt.Errorf("glbx ci-interface: %w (glbx too old?)", err)
	}
	var v struct {
		Interface int    `json:"interface"`
		Glbx      string `json:"glbx"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return fmt.Errorf("glbx ci-interface: %w", err)
	}
	if v.Interface != InterfaceVersion {
		return fmt.Errorf("glbx speaks CI interface %d, glbx-ci requires %d", v.Interface, InterfaceVersion)
	}
	return nil
}

// Node is one exported graph node.
type Node struct {
	Key       string `json:"key"`
	ShortName string `json:"shortName"`
	GroupKey  string `json:"groupKey"`
	Arch      string `json:"arch"`
}

// Edge is a dependency → dependent edge.
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Graph is the `glbx graph --format=json` export.
type Graph struct {
	Nodes       []Node          `json:"nodes"`
	Edges       []Edge          `json:"edges"`
	BuiltStatus map[string]bool `json:"builtStatus,omitempty"`
}

// Graph exports the graph for arch, optionally probing the registry for
// already-built nodes.
func (c *CLI) Graph(ctx context.Context, arch string, checkBuilt bool) (*Graph, error) {
	args := []string{"graph", "--format=json", "--arch", arch}
	if checkBuilt {
		args = append(args, "--check-built")
	}
	out, err := c.runCapture(ctx, c.common(args, true, true)...)
	if err != nil {
		return nil, err
	}
	var g Graph
	if err := json.Unmarshal(out, &g); err != nil {
		return nil, fmt.Errorf("glbx graph: %w", err)
	}
	if checkBuilt && g.BuiltStatus == nil {
		return nil, fmt.Errorf("glbx graph --check-built returned no builtStatus")
	}
	return &g, nil
}

// ListCache returns the digests of every blob in the local object store
// (`glbx cache blobs list`).
func (c *CLI) ListCache(ctx context.Context) ([]bloom.Digest, error) {
	args := []string{"cache", "blobs", "list"}
	cmd := c.cmd(ctx, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, &LaunchError{Err: err}
	}
	stderr := &tailBuffer{max: 8 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, &LaunchError{Err: err}
	}
	var out []bloom.Digest
	sc := bufio.NewScanner(stdout)
	var perr error
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		d, err := bloom.ParseDigest(line)
		if err != nil {
			perr = err
			continue
		}
		out = append(out, d)
	}
	if err := classify(cmd.Wait(), stderr.String()); err != nil {
		return nil, err
	}
	if perr != nil {
		return nil, fmt.Errorf("glbx cache blobs list: %w", perr)
	}
	return out, nil
}
