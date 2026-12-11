// Command glbx-ci-rdzv is the rendezvous service: an in-memory store of active
// run sessions and worker records with change notifications. It never sees the
// build graph. Restarting it loses all active sessions by design.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/cliutil"
	"github.com/gardenlinux/glbx-ci/internal/rdzv"
)

func main() {
	fs := flag.NewFlagSet("glbx-ci-rdzv", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-rdzv [flags]", "Runs the glbx-ci rendezvous service.")
	listen := fs.String("listen", ":8080", "listen address")
	tlsCert := fs.String("tls-cert", "", "TLS certificate file (default: plain HTTP behind a TLS proxy)")
	tlsKey := fs.String("tls-key", "", "TLS key file")
	cfg := rdzv.DefaultConfig()
	fs.DurationVar(&cfg.WorkerTimeout, "worker-timeout", cfg.WorkerTimeout, "expire a worker not heard from for this long")
	fs.DurationVar(&cfg.SchedulerTimeout, "scheduler-timeout", cfg.SchedulerTimeout, "delete a session whose scheduler stopped heartbeating for this long")
	fs.DurationVar(&cfg.StartupGrace, "startup-grace", cfg.StartupGrace, "delete a session whose scheduler never started within this time")
	fs.IntVar(&cfg.MaxSessions, "max-sessions", cfg.MaxSessions, "maximum concurrently active sessions")
	keepAlive := fs.Duration("sse-keepalive", 20*time.Second, "SSE keepalive interval")
	debug := fs.Bool("debug", false, "debug logging")
	version := fs.Bool("version", false, "print the version and exit")
	authOpts := auth.ServiceOptions{Service: "rdzv"}
	authOpts.Register(fs)
	fs.Parse(os.Args[1:])
	if *version {
		fmt.Println(cliutil.Version)
		return
	}
	lg := cliutil.Logger(*debug)
	a, ex, err := authOpts.Build()
	if err != nil {
		lg.Error("auth configuration", "err", err)
		os.Exit(2)
	}
	if a.Insecure {
		lg.Warn("authentication is DISABLED (--insecure)")
	}
	store := rdzv.NewStore(cfg)
	srv := &rdzv.Server{Store: store, Auth: a, Exchanger: ex, KeepAlive: *keepAlive}
	if *debug {
		srv.Logger = log.New(os.Stderr, "rdzv: ", log.LstdFlags)
	}
	ctx, stop := cliutil.SignalContext()
	defer stop()
	sweepCtx, cancelSweep := context.WithCancel(context.Background())
	defer cancelSweep()
	go store.RunSweeper(sweepCtx)
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	if err := cliutil.Serve(ctx, hs, *tlsCert, *tlsKey, lg); err != nil && err != http.ErrServerClosed {
		lg.Error("server", "err", err)
		os.Exit(1)
	}
}
