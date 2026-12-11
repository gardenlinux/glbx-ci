// Command glbx-ci-ui is the frontend service: it serves the embedded viewer,
// accepts scheduler snapshots, persists the latest snapshot per run and
// proxies log blobs from allowed registries.
//
//	glbx-ci-ui [serve] [flags]    run the service
//	glbx-ci-ui gc [flags]         delete stored runs (administrative GC)
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/cliutil"
	"github.com/gardenlinux/glbx-ci/internal/oci"
	"github.com/gardenlinux/glbx-ci/internal/ui"
	"github.com/gardenlinux/glbx-ci/web"
)

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "gc":
		err = gc(args)
	case "version":
		fmt.Println(cliutil.Version)
	default:
		err = fmt.Errorf("unknown command %q (serve, gc, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "glbx-ci-ui:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-ui serve [flags]", "Runs the glbx-ci frontend service.")
	listen := fs.String("listen", ":8081", "listen address")
	tlsCert := fs.String("tls-cert", "", "TLS certificate file")
	tlsKey := fs.String("tls-key", "", "TLS key file")
	dataDir := fs.String("data-dir", "/var/lib/glbx-ci-ui", "directory holding one snapshot file per run")
	var sources cliutil.Strings
	fs.Var(&sources, "log-source", "allowed log location \"registry/repository-prefix\" (repeatable), e.g. ghcr.io/gardenlinux/glbf-staging/objstore")
	regUser := fs.String("registry-user", "", "registry user for log fetches (default anonymous)")
	regPassFile := fs.String("registry-password-file", "", "file with the registry password/token (or $GLBX_CI_REGISTRY_PASSWORD)")
	var insecureRegs cliutil.Strings
	fs.Var(&insecureRegs, "registry-insecure", "registry host reached over plain HTTP (repeatable; testing)")
	maxSnap := cliutil.Size(256 << 20)
	fs.Var(&maxSnap, "max-snapshot-size", "maximum decompressed snapshot size")
	maxLogs := fs.Int("max-log-streams", 16, "maximum concurrent log downloads")
	debug := fs.Bool("debug", false, "debug logging")
	authOpts := auth.ServiceOptions{Service: "ui"}
	authOpts.Register(fs)
	fs.Lookup("signing-key-file").Usage = "file holding the token signing key (created if missing; default <data-dir>/signing.key)"
	fs.Parse(args)
	lg := cliutil.Logger(*debug)
	if authOpts.KeyFile == "" {
		// Run tokens must survive restarts of this long-lived service.
		authOpts.KeyFile = *dataDir + "/signing.key"
	}
	store, err := ui.NewStore(*dataDir, 64)
	if err != nil {
		return err
	}
	store.CleanTemp()
	a, ex, err := authOpts.Build()
	if err != nil {
		return err
	}
	if a.Insecure {
		lg.Warn("authentication is DISABLED (--insecure)")
	}
	client := &oci.Client{HTTP: &http.Client{Timeout: 0}, Insecure: map[string]bool{}, Credentials: map[string]oci.Credentials{}}
	for _, h := range insecureRegs {
		client.Insecure[h] = true
	}
	if *regUser != "" {
		pass, err := cliutil.Secret(*regPassFile, "GLBX_CI_REGISTRY_PASSWORD")
		if err != nil {
			return err
		}
		for _, src := range sources {
			host, _, _ := strings.Cut(src, "/")
			client.Credentials[host] = oci.Credentials{Username: *regUser, Password: pass}
		}
	}
	if len(sources) == 0 {
		lg.Warn("no --log-source configured: log downloads are refused")
	}
	srv := &ui.Server{Store: store, Auth: a, Exchanger: ex, Static: web.Static(), OCI: client, LogSources: sources,
		MaxSnapshotBytes: int64(maxSnap), MaxLogStreams: *maxLogs, Log: lg}
	ctx, stop := cliutil.SignalContext()
	defer stop()
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	if err := cliutil.Serve(ctx, hs, *tlsCert, *tlsKey, lg); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func gc(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-ui gc [flags] [run-id...]", "Deletes stored runs: the given run IDs, or every run last updated before --older-than.")
	dataDir := fs.String("data-dir", "/var/lib/glbx-ci-ui", "data directory")
	olderThan := fs.Duration("older-than", 0, "delete runs last updated longer ago than this (e.g. 2160h)")
	dryRun := fs.Bool("dry-run", false, "only list what would be deleted")
	fs.Parse(args)
	store, err := ui.NewStore(*dataDir, 1)
	if err != nil {
		return err
	}
	var victims []string
	if fs.NArg() > 0 {
		victims = fs.Args()
	} else {
		if *olderThan <= 0 {
			return fmt.Errorf("give run IDs or --older-than")
		}
		runs, err := store.List()
		if err != nil {
			return err
		}
		cutoff := time.Now().Add(-*olderThan)
		for _, r := range runs {
			if r.Modified.Before(cutoff) {
				victims = append(victims, r.RunID)
			}
		}
	}
	for _, id := range victims {
		if *dryRun {
			fmt.Println("would delete", id)
			continue
		}
		if err := store.Delete(id); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		fmt.Println("deleted", id)
	}
	return nil
}
