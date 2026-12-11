// Command glbx-ci-worker executes assignments of one run: it registers with a
// Bloom filter of its local glbx object store, waits for assignments and runs
// the build → rebuild → publish pipeline through glbx.
//
// Exit status: 0 on normal termination (retired, or the session ended while
// idle), 3 when the session did not exist at registration (a late or invalid
// worker; see --missing-session-ok), 1 on infrastructure failures (expired,
// session lost during an assignment, glbx unusable), 2 on usage errors.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/cliutil"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
	"github.com/gardenlinux/glbx-ci/internal/worker"
)

func main() {
	fs := flag.NewFlagSet("glbx-ci-worker", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-worker --rdzv URL --run ID --arch ARCH [flags]", "Runs one glbx-ci worker. The rendezvous token comes from $GLBX_CI_RDZV_TOKEN (or --rdzv-token-file).")
	rdzvURL := fs.String("rdzv", os.Getenv("GLBX_CI_RDZV_URL"), "rendezvous base URL ($GLBX_CI_RDZV_URL)")
	rdzvTokFile := fs.String("rdzv-token-file", "", "file with the rendezvous run token (default $GLBX_CI_RDZV_TOKEN)")
	run := fs.String("run", os.Getenv("GLBX_CI_RUN_ID"), "run ID ($GLBX_CI_RUN_ID)")
	id := fs.String("id", "", "worker ID (default: generated, unique per process)")
	arch := fs.String("arch", "", "worker architecture (glbx vocabulary, e.g. amd64)")
	label := fs.String("label", "", "worker label (empty: default worker)")
	glbxPath := fs.String("glbx", "glbx", "glbx executable")
	confDir := fs.String("conf-dir", "", "glbx configuration directory")
	stub := fs.String("stub", "", "exec_env_stub path passed to glbx")
	cache := fs.String("cache", os.Getenv("GLBX_CACHE"), "glbx object-store directory ($GLBX_CACHE; default glbx's)")
	workDir := fs.String("work-dir", filepath.Join(os.TempDir(), "glbx-ci-worker"), "scratch directory")
	registry := fs.String("registry", os.Getenv("GLBX_REGISTRY"), "shared object store host/repository, used for log references ($GLBX_REGISTRY)")
	jobURL := fs.String("job-url", "", "provider job log URL shown in the UI while an assignment runs")
	var meta cliutil.Strings
	fs.Var(&meta, "metadata", "extra provider metadata key=value (repeatable)")
	minFree := cliutil.Size(0)
	fs.Var(&minFree, "min-free", "wipe the local object store after an attempt when free disk space falls below this (e.g. 15GiB; 0 disables)")
	heartbeat := fs.Duration("heartbeat", 15*time.Second, "heartbeat interval")
	missingOK := fs.Bool("missing-session-ok", false, "exit 0 instead of 3 when the session does not exist (normal late arrival after the adapter verified the provider attempt)")
	debug := fs.Bool("debug", false, "debug logging")
	fs.Parse(os.Args[1:])
	lg := cliutil.Logger(*debug)
	usage := func(msg string) { lg.Error(msg); os.Exit(2) }
	if *rdzvURL == "" || *run == "" || *arch == "" {
		usage("--rdzv, --run and --arch are required")
	}
	tok, err := cliutil.Secret(*rdzvTokFile, "GLBX_CI_RDZV_TOKEN")
	if err != nil {
		lg.Error("rendezvous token", "err", err)
		os.Exit(1)
	}
	if *id == "" {
		*id = generateID(*arch, *label)
	}
	md := map[string]string{}
	if *jobURL != "" {
		md["job_url"] = *jobURL
	}
	for _, kv := range meta {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			usage("--metadata expects key=value")
		}
		md[k] = v
	}
	logReg, logRepo, _ := strings.Cut(*registry, "/")
	if *registry == "" || logRepo == "" {
		lg.Warn("no shared registry configured: log references cannot be reported")
		logReg, logRepo = "", ""
	}
	cli := &glbx.CLI{Path: *glbxPath, ConfDir: *confDir, Stub: *stub, Cache: *cache, Stdout: os.Stdout, Stderr: os.Stderr}
	ctx, stop := cliutil.SignalContext()
	defer stop()
	if err := cli.CheckInterface(ctx); err != nil {
		lg.Error("glbx", "err", err)
		os.Exit(1)
	}
	cacheDir := *cache
	if cacheDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cacheDir = filepath.Join(home, ".cache", "glbx")
		}
	}
	w := &worker.Worker{
		Client: rdzvclient.New(*rdzvURL, *run, tok), ID: *id, Arch: *arch, Label: *label,
		Exec: cli, WorkDir: *workDir, LogRegistry: logReg, LogRepository: logRepo, Metadata: md,
		CacheDir: cacheDir, MinFree: uint64(minFree), HeartbeatInterval: *heartbeat, Log: lg,
	}
	err = w.Run(ctx)
	switch {
	case err == nil:
	case errors.Is(err, worker.ErrNoSession):
		if *missingOK {
			lg.Info("the run's session no longer exists: the run already completed, nothing to do")
			return
		}
		lg.Error("the run's session does not exist", "run", *run)
		os.Exit(3)
	default:
		lg.Error("worker failed", "err", err, "executed", w.Executed)
		os.Exit(1)
	}
}

var unsafeID = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func generateID(arch, label string) string {
	host, _ := os.Hostname()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	parts := []string{arch}
	if label != "" {
		parts = append(parts, label)
	}
	if host != "" {
		parts = append(parts, host)
	}
	parts = append(parts, hex.EncodeToString(b))
	id := unsafeID.ReplaceAllString(strings.Join(parts, "-"), "-")
	if len(id) > 128 {
		id = id[len(id)-128:]
	}
	return strings.TrimLeft(id, "-._")
}

