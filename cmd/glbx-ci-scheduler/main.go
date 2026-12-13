// Command glbx-ci-scheduler coordinates one run: it consumes the immutable
// build plan, assigns ready targets to workers through rendezvous, tracks
// outcomes, publishes UI snapshots and writes the run result.
//
// Exit status: 0 when the scheduler completed its coordination duties
// (regardless of build failures — see the result), 1 when the run had to be
// aborted (session lost, cancellation) or on a setup error, 2 on usage errors.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/cliutil"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
	"github.com/gardenlinux/glbx-ci/internal/sched"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
	"github.com/gardenlinux/glbx-ci/internal/ui"
)

func main() {
	fs := flag.NewFlagSet("glbx-ci-scheduler", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-scheduler --plan FILE --rdzv URL [flags]", "Schedules one glbx-ci run. Tokens come from $GLBX_CI_RDZV_TOKEN and $GLBX_CI_UI_TOKEN (or the *-token-file flags).")
	planFile := fs.String("plan", "plan.json", "build plan written by setup")
	rdzvURL := fs.String("rdzv", os.Getenv("GLBX_CI_RDZV_URL"), "rendezvous base URL ($GLBX_CI_RDZV_URL)")
	rdzvTokFile := fs.String("rdzv-token-file", "", "file with the rendezvous run token (default $GLBX_CI_RDZV_TOKEN)")
	uiURL := fs.String("ui", os.Getenv("GLBX_CI_UI_URL"), "frontend base URL ($GLBX_CI_UI_URL); empty disables snapshots")
	uiTokFile := fs.String("ui-token-file", "", "file with the frontend run token (default $GLBX_CI_UI_TOKEN)")
	glbxPath := fs.String("glbx", "glbx", "glbx executable")
	confDir := fs.String("conf-dir", "", "glbx configuration directory (default: glbx's search from the working directory)")
	stub := fs.String("stub", "", "exec_env_stub path passed to glbx")
	cache := fs.String("cache", "", "glbx object-store directory ($GLBX_CACHE)")
	grace := fs.Duration("worker-grace", 30*time.Minute, "no-compatible-worker grace period")
	inputRetry := fs.Duration("input-retry-timeout", sched.DefaultInputRetryTimeout, "how long to keep retrying a ready target whose inputs cannot be resolved (e.g. a dependency not yet visible on the registry) before it becomes an infrastructure error")
	heartbeat := fs.Duration("heartbeat", 15*time.Second, "scheduler heartbeat interval")
	resultFile := fs.String("result", "result.json", "complete per-target result output")
	compactFile := fs.String("compact-result", "", "compact result output (aggregate counts and success flag)")
	debug := fs.Bool("debug", false, "debug logging")
	fs.Parse(os.Args[1:])
	lg := cliutil.Logger(*debug)
	fail := func(code int, format string, args ...any) {
		lg.Error(fmt.Sprintf(format, args...))
		os.Exit(code)
	}
	if *rdzvURL == "" {
		fail(2, "--rdzv is required")
	}
	p, err := plan.Load(*planFile)
	if err != nil {
		fail(1, "%v", err)
	}
	rdzvTok, err := cliutil.Secret(*rdzvTokFile, "GLBX_CI_RDZV_TOKEN")
	if err != nil {
		fail(1, "rendezvous token: %v", err)
	}
	cli := &glbx.CLI{Path: *glbxPath, ConfDir: *confDir, Stub: *stub, Cache: *cache}
	ctx, stop := cliutil.SignalContext()
	defer stop()
	if err := cli.CheckInterface(ctx); err != nil {
		fail(1, "%v", err)
	}

	var mu sync.Mutex
	resolvers := map[string]*glbx.Resolver{}
	defer func() {
		for _, r := range resolvers {
			r.Close()
		}
	}()
	resolve := func(ctx context.Context, arch, key string) ([]string, error) {
		mu.Lock()
		r, ok := resolvers[arch]
		if !ok {
			r = cli.NewResolver(arch)
			resolvers[arch] = r
		}
		mu.Unlock()
		return r.Inputs(ctx, key)
	}

	loop := &sched.Loop{
		Core:              sched.NewCore(p, sched.Config{WorkerGrace: *grace, InputRetryTimeout: *inputRetry}),
		Client:            rdzvclient.New(*rdzvURL, p.RunID, rdzvTok),
		Resolve:           resolve,
		HeartbeatInterval: *heartbeat,
		Log:               lg,
	}
	if *uiURL != "" {
		uiTok, err := cliutil.Secret(*uiTokFile, "GLBX_CI_UI_TOKEN")
		if err != nil {
			fail(1, "frontend token: %v", err)
		}
		if uiTok == "" {
			// The frontend is not on the critical path: a failed (optional)
			// login must not fail the build, it only loses the live view.
			lg.Warn("no frontend token: no UI snapshots")
		} else {
			c := ui.NewClient(*uiURL, uiTok)
			loop.Publish = func(ctx context.Context, s *snapshot.Snapshot) error { return c.PutSnapshot(ctx, s) }
		}
	} else {
		lg.Warn("no frontend URL configured: no UI snapshots")
	}
	n := p.Count()
	lg.Info("run starting", "run", p.RunID, "targets", n.Targets, "cached", n.Cached, "to_build", n.Residual)
	out := loop.Run(ctx)

	if err := writeJSON(*resultFile, out.Result); err != nil {
		lg.Error("writing the result", "err", err)
		os.Exit(1)
	}
	if *compactFile != "" {
		if err := writeJSON(*compactFile, sched.CompactResult{Success: out.Result.Success, Counts: out.Result.Counts}); err != nil {
			lg.Error("writing the compact result", "err", err)
			os.Exit(1)
		}
	}
	if out.Aborted != nil {
		lg.Error("run aborted", "err", out.Aborted)
		os.Exit(1)
	}
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
