// Package cliutil holds small helpers shared by the glbx-ci commands.
package cliutil

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Version is the glbx-ci version (set with -ldflags "-X ...cliutil.Version=").
var Version = "0.0.0-dev"

// Logger returns a text logger on stderr; debug enables debug records.
func Logger(debug bool) *slog.Logger {
	lvl := slog.LevelInfo
	if debug {
		lvl = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

// SignalContext is cancelled on SIGINT/SIGTERM.
func SignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// Secret resolves a secret from a file flag or an environment variable
// (secrets are never passed as plain command-line values).
func Secret(file, env string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(os.Getenv(env)), nil
}

// EnvDefault returns $name or def.
func EnvDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// Size is a flag.Value for byte sizes like "10GiB", "500M" or "1024".
type Size uint64

func (s *Size) String() string { return strconv.FormatUint(uint64(*s), 10) }

// Set parses a size with an optional K/M/G/T (decimal) or Ki/Mi/Gi/Ti
// (binary) suffix, optionally followed by "B".
func (s *Size) Set(v string) error {
	v = strings.TrimSuffix(strings.TrimSpace(v), "B")
	mult := uint64(1)
	for _, u := range []struct {
		suf string
		m   uint64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}} {
		if strings.HasSuffix(v, u.suf) {
			v, mult = strings.TrimSuffix(v, u.suf), u.m
			break
		}
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || n < 0 {
		return fmt.Errorf("invalid size %q", v)
	}
	*s = Size(n * float64(mult))
	return nil
}

// Strings is a repeatable string flag.
type Strings []string

func (s *Strings) String() string     { return strings.Join(*s, ",") }
func (s *Strings) Set(v string) error { *s = append(*s, v); return nil }

// Serve runs srv until ctx is cancelled, then shuts down gracefully.
func Serve(ctx context.Context, srv *http.Server, cert, key string, log *slog.Logger) error {
	errc := make(chan error, 1)
	go func() {
		var err error
		if cert != "" {
			err = srv.ListenAndServeTLS(cert, key)
		} else {
			err = srv.ListenAndServe()
		}
		errc <- err
	}()
	log.Info("listening", "addr", srv.Addr, "tls", cert != "")
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(sctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return srv.Close()
	}
	return err
}

// Usage installs a usage function with a one-line description.
func Usage(fs *flag.FlagSet, synopsis, description string) {
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: %s\n\n%s\n\nflags:\n", synopsis, description)
		fs.PrintDefaults()
	}
}
