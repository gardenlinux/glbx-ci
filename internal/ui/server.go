// Package ui implements glbx-ci-ui: it serves the embedded viewer, accepts
// scheduler snapshots, serves the latest persisted snapshot per run and
// proxies authorized OCI log blobs.
package ui

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/oci"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
)

// Server is the UI HTTP service.
type Server struct {
	Store     *Store
	Auth      *auth.Authenticator
	Exchanger http.Handler // optional OIDC exchange endpoint
	Static    fs.FS        // embedded web assets (index.html at the root)
	OCI       *oci.Client
	// LogSources lists allowed "registry/repository" prefixes for log
	// references, e.g. "ghcr.io/gardenlinux/glbf-staging/objstore". Log
	// references outside these are refused (no arbitrary fetches).
	LogSources []string
	// MaxSnapshotBytes bounds an uploaded snapshot (decompressed).
	MaxSnapshotBytes int64
	// MaxLogStreams bounds concurrent log proxy streams.
	MaxLogStreams int
	Log           *slog.Logger

	logSem chan struct{}
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.MaxSnapshotBytes <= 0 {
		s.MaxSnapshotBytes = 256 << 20
	}
	if s.MaxLogStreams <= 0 {
		s.MaxLogStreams = 16
	}
	s.logSem = make(chan struct{}, s.MaxLogStreams)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`+"\n")
	})
	if s.Exchanger != nil {
		mux.Handle("POST /v1/auth/exchange", s.Exchanger)
	}
	mux.HandleFunc("GET /api/v1/runs/{run}", s.getRun)
	mux.HandleFunc("PUT /api/v1/runs/{run}/snapshot", s.putSnapshot)
	mux.HandleFunc("GET /api/v1/runs/{run}/logs/{kind}", s.getLog)
	mux.HandleFunc("GET /api/v1/runs/{run}/manifest", s.getManifest)
	if s.Static != nil {
		files := http.FileServerFS(s.Static)
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			// The viewer is a single page; assets change with deployments.
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'")
			files.ServeHTTP(w, r)
		})
	}
	return mux
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(protocol.ErrorResponse{Error: msg, Code: code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc, q, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") && !strings.Contains(strings.ReplaceAll(q, " ", ""), "q=0") {
			return true
		}
	}
	return false
}

func etagMatch(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(t)
		if t == etag || t == "W/"+etag || t == "*" {
			return true
		}
	}
	return false
}

// getRun serves the latest snapshot with conditional-request support.
func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if err := protocol.ValidID("run id", run); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, err.Error())
		return
	}
	e, err := s.Store.Get(run)
	if err != nil {
		s.Log.Error("loading snapshot", "run", run, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load the run")
		return
	}
	if e == nil {
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "no data for this run")
		return
	}
	h := w.Header()
	h.Set("ETag", e.ETag())
	h.Set("Vary", "Accept-Encoding")
	h.Set("Cache-Control", "no-cache")
	h.Set("Last-Modified", e.Modified.UTC().Format(http.TimeFormat))
	if etagMatch(r.Header.Get("If-None-Match"), e.ETag()) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	if acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", fmt.Sprint(len(e.Gzip)))
		_, _ = w.Write(e.Gzip)
		return
	}
	zr, err := gzip.NewReader(bytes.NewReader(e.Gzip))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "corrupt snapshot")
		return
	}
	_, _ = io.Copy(w, zr)
}

// putSnapshot accepts a scheduler snapshot for its own run.
func (s *Server) putSnapshot(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if err := protocol.ValidID("run id", run); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, err.Error())
		return
	}
	p, err := s.Auth.Authenticate(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, err.Error())
		return
	}
	if !p.Allows(auth.RoleScheduler, run) {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "not authorized to write this run")
		return
	}
	var body io.Reader = http.MaxBytesReader(w, r.Body, s.MaxSnapshotBytes)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "bad gzip body")
			return
		}
		body = io.LimitReader(zr, s.MaxSnapshotBytes+1)
	}
	var snap snapshot.Snapshot
	dec := json.NewDecoder(body)
	if err := dec.Decode(&snap); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "invalid snapshot: "+err.Error())
		return
	}
	if snap.RunID != run {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "snapshot run id does not match the URL")
		return
	}
	if err := s.Store.Put(&snap); err != nil {
		if errors.Is(err, ErrStale) {
			writeError(w, http.StatusConflict, "stale", err.Error())
			return
		}
		var ie *InvalidError
		if errors.As(err, &ie) {
			writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, err.Error())
			return
		}
		s.Log.Error("storing snapshot", "run", run, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not store the snapshot")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) allowed(ref *protocol.LogRef) bool {
	full := ref.Registry + "/" + ref.Repository
	for _, src := range s.LogSources {
		src = strings.TrimSuffix(src, "/")
		if full == src || strings.HasPrefix(full, src+"/") {
			return true
		}
	}
	return false
}

// getLog proxies the completed build or rebuild log of a target.
func (s *Server) getLog(w http.ResponseWriter, r *http.Request) {
	run, kind, key := r.PathValue("run"), r.PathValue("kind"), r.URL.Query().Get("target")
	if err := protocol.ValidID("run id", run); err != nil || (kind != "build" && kind != "rebuild") || key == "" {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "expected /api/v1/runs/<run>/logs/{build|rebuild}?target=<key>")
		return
	}
	e, err := s.Store.Get(run)
	if err != nil || e == nil {
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "no data for this run")
		return
	}
	snap, err := e.Snapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "corrupt snapshot")
		return
	}
	ref, err := snap.Log(key, kind)
	if err != nil {
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, err.Error())
		return
	}
	if ref == nil {
		writeError(w, http.StatusNotFound, "no_log", "no "+kind+" log is available for this target")
		return
	}
	if !s.allowed(ref) || oci.ValidRef(ref.Registry, ref.Repository, ref.Digest) != nil {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "log reference is not in an allowed registry")
		return
	}
	etag := `"` + ref.Digest + `"`
	if etagMatch(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	select {
	case s.logSem <- struct{}{}:
		defer func() { <-s.logSem }()
	default:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent log downloads")
		return
	}
	blob, err := s.OCI.OpenBlob(r.Context(), ref.Registry, ref.Repository, ref.Digest)
	if err != nil {
		var oe *oci.Error
		if errors.As(err, &oe) && oe.Status == http.StatusNotFound {
			writeError(w, http.StatusNotFound, "log_gone", "the log blob no longer exists in the registry")
			return
		}
		s.Log.Warn("log fetch failed", "run", run, "target", key, "digest", ref.Digest, "err", err)
		writeError(w, http.StatusBadGateway, "registry", "could not fetch the log from the registry")
		return
	}
	defer blob.Body.Close()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("Vary", "Accept-Encoding")
	h.Set("X-Content-Type-Options", "nosniff")
	start := time.Now()
	var n int64
	if acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		zw, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		n, err = io.Copy(zw, blob.Body)
		if err == nil {
			err = zw.Close()
		}
	} else {
		if blob.Size >= 0 {
			h.Set("Content-Length", fmt.Sprint(blob.Size))
		}
		n, err = io.Copy(w, blob.Body)
	}
	if err != nil {
		s.Log.Warn("log stream interrupted", "run", run, "target", key, "bytes", n, "err", err)
		return
	}
	s.Log.Debug("log served", "run", run, "target", key, "kind", kind, "bytes", n, "took", time.Since(start))
}

// maxManifestSize bounds the output manifest blob read by getManifest.
const maxManifestSize = 4 << 20

// ManifestOutput is one output entry of a glbx output manifest.
type ManifestOutput struct {
	Name string `json:"name"`
	Hash string `json:"hash"`
}

// ManifestResponse is the body of GET /api/v1/runs/{run}/manifest.
type ManifestResponse struct {
	Manifest string           `json:"manifest"`
	Outputs  []ManifestOutput `json:"outputs"`
}

// ParseManifest parses a glbx output manifest blob: one "<hash> <name>" line
// per output.
func ParseManifest(b []byte) ([]ManifestOutput, error) {
	outs := []ManifestOutput{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		h, name, ok := strings.Cut(line, " ")
		if !ok || len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" || name == "" {
			return nil, fmt.Errorf("malformed manifest line %q", truncateString(line, 120))
		}
		outs = append(outs, ManifestOutput{Name: name, Hash: h})
	}
	return outs, nil
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// getManifest fetches and parses the output manifest of a target, so the
// viewer can list the outputs and their hashes.
func (s *Server) getManifest(w http.ResponseWriter, r *http.Request) {
	run, key := r.PathValue("run"), r.URL.Query().Get("target")
	if err := protocol.ValidID("run id", run); err != nil || key == "" {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "expected /api/v1/runs/<run>/manifest?target=<key>")
		return
	}
	e, err := s.Store.Get(run)
	if err != nil || e == nil {
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "no data for this run")
		return
	}
	snap, err := e.Snapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "corrupt snapshot")
		return
	}
	ref, err := snap.ManifestRef(key)
	if err != nil {
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, err.Error())
		return
	}
	if ref == nil {
		writeError(w, http.StatusNotFound, "no_manifest", "no output manifest is recorded for this target")
		return
	}
	if !s.allowed(ref) || oci.ValidRef(ref.Registry, ref.Repository, ref.Digest) != nil {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "manifest reference is not in an allowed registry")
		return
	}
	etag := `"` + ref.Digest + `"`
	if etagMatch(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	select {
	case s.logSem <- struct{}{}:
		defer func() { <-s.logSem }()
	default:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent registry downloads")
		return
	}
	blob, err := s.OCI.OpenBlob(r.Context(), ref.Registry, ref.Repository, ref.Digest)
	if err != nil {
		var oe *oci.Error
		if errors.As(err, &oe) && oe.Status == http.StatusNotFound {
			writeError(w, http.StatusNotFound, "manifest_gone", "the manifest blob no longer exists in the registry")
			return
		}
		s.Log.Warn("manifest fetch failed", "run", run, "target", key, "digest", ref.Digest, "err", err)
		writeError(w, http.StatusBadGateway, "registry", "could not fetch the manifest from the registry")
		return
	}
	defer blob.Body.Close()
	b, err := io.ReadAll(io.LimitReader(blob.Body, maxManifestSize+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "registry", "could not read the manifest from the registry")
		return
	}
	if len(b) > maxManifestSize {
		writeError(w, http.StatusBadGateway, "too_large", "the manifest is too large to display")
		return
	}
	outs, err := ParseManifest(b)
	if err != nil {
		writeError(w, http.StatusBadGateway, "malformed", err.Error())
		return
	}
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, max-age=86400")
	writeJSON(w, http.StatusOK, ManifestResponse{Manifest: strings.TrimPrefix(ref.Digest, "sha256:"), Outputs: outs})
}
