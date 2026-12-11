package rdzv

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// Server is the HTTP front of a Store.
type Server struct {
	Store     *Store
	Auth      *auth.Authenticator
	Exchanger http.Handler // optional OIDC exchange endpoint
	// KeepAlive is the SSE comment interval.
	KeepAlive time.Duration
	Logger    *log.Logger
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "stats": s.Store.Stats()})
	})
	if s.Exchanger != nil {
		mux.Handle("POST /v1/auth/exchange", s.Exchanger)
	}
	mux.HandleFunc("POST /v1/sessions", s.createSession)
	mux.HandleFunc("GET /v1/sessions/{run}", s.getSession)
	mux.HandleFunc("DELETE /v1/sessions/{run}", s.deleteSession)
	mux.HandleFunc("POST /v1/sessions/{run}/scheduler/heartbeat", s.schedulerHeartbeat)
	mux.HandleFunc("GET /v1/sessions/{run}/events", s.sessionEvents)
	mux.HandleFunc("POST /v1/sessions/{run}/workers", s.register)
	mux.HandleFunc("GET /v1/sessions/{run}/workers/{id}", s.getWorker)
	mux.HandleFunc("PUT /v1/sessions/{run}/workers/{id}", s.replace)
	mux.HandleFunc("POST /v1/sessions/{run}/workers/{id}/heartbeat", s.workerHeartbeat)
	mux.HandleFunc("GET /v1/sessions/{run}/workers/{id}/events", s.workerEvents)
	return mux
}

func (s *Server) logf(format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Printf(format, args...)
	}
}

// authorize authenticates r and checks it may act in one of roles for run.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, run string, roles ...auth.Role) bool {
	p, err := s.Auth.Authenticate(r)
	if err != nil {
		auth.WriteError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, err.Error())
		return false
	}
	for _, role := range roles {
		if p.Allows(role, run) {
			return true
		}
	}
	auth.WriteError(w, http.StatusForbidden, protocol.CodeForbidden, fmt.Sprintf("not permitted for run %s", run))
	return false
}

func writeStoreError(w http.ResponseWriter, err error) {
	var se *Error
	if errors.As(err, &se) {
		auth.WriteError(w, se.Status, se.Code, se.Msg)
		return
	}
	auth.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(dst); err != nil {
		auth.WriteError(w, http.StatusBadRequest, protocol.CodeBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	var out io.Writer = w
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer gz.Close()
		out = gz
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(out).Encode(v)
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateSessionRequest
	if !decode(w, r, &req) {
		return
	}
	if !s.authorize(w, r, req.RunID, auth.RoleSetup) {
		return
	}
	if err := s.Store.CreateSession(req); err != nil {
		writeStoreError(w, err)
		return
	}
	s.logf("session %s created", req.RunID)
	writeJSON(w, r, http.StatusCreated, map[string]string{"run_id": req.RunID})
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleScheduler) {
		return
	}
	st, err := s.Store.Session(run)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, r, http.StatusOK, st)
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleScheduler) {
		return
	}
	if err := s.Store.DeleteSession(run); err != nil {
		writeStoreError(w, err)
		return
	}
	s.logf("session %s deleted", run)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) schedulerHeartbeat(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleScheduler) {
		return
	}
	if err := s.Store.SchedulerHeartbeat(run); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleWorker) {
		return
	}
	var rec protocol.WorkerRecord
	if !decode(w, r, &rec) {
		return
	}
	rev, err := s.Store.Register(run, rec)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.logf("session %s: worker %s registered (%s/%q)", run, rec.WorkerID, rec.Architecture, rec.Label)
	writeJSON(w, r, http.StatusCreated, protocol.ReplaceResponse{Revision: rev})
}

func (s *Server) getWorker(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleWorker, auth.RoleScheduler) {
		return
	}
	v, err := s.Store.Worker(run, r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, r, http.StatusOK, v)
}

func (s *Server) replace(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	var req protocol.ReplaceRequest
	if !decode(w, r, &req) {
		return
	}
	role := auth.RoleWorker
	if req.Writer == protocol.WriterScheduler {
		role = auth.RoleScheduler
	}
	if !s.authorize(w, r, run, role) {
		return
	}
	rev, err := s.Store.Replace(run, r.PathValue("id"), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, r, http.StatusOK, protocol.ReplaceResponse{Revision: rev})
}

func (s *Server) workerHeartbeat(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleWorker) {
		return
	}
	if err := s.Store.WorkerHeartbeat(run, r.PathValue("id")); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) sessionEvents(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleScheduler) {
		return
	}
	sub, cancel, err := s.Store.SubscribeSession(run)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	defer cancel()
	s.stream(w, r, sub)
}

func (s *Server) workerEvents(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if !s.authorize(w, r, run, auth.RoleWorker) {
		return
	}
	sub, cancel, err := s.Store.SubscribeWorker(run, r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	defer cancel()
	s.stream(w, r, sub)
}

// stream serves one SSE subscription. The subscriber is already registered
// when the ready event is written, so a change racing the client's initial
// fetch is never lost: it stays pending in the subscriber's slot.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, sub *subscriber) {
	fl, ok := w.(http.Flusher)
	if !ok {
		auth.WriteError(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}
	// The server-wide write timeout must not cut a long-lived stream.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(event string) bool {
		_, err := fmt.Fprintf(w, "event: %s\ndata: {}\n\n", event)
		if err == nil {
			fl.Flush()
		}
		return err == nil
	}
	if !send(protocol.EventReady) {
		return
	}
	ka := s.KeepAlive
	if ka <= 0 {
		ka = 15 * time.Second
	}
	tick := time.NewTicker(ka)
	defer tick.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.done:
			send(protocol.EventDeleted)
			return
		case <-sub.ch:
			if !send(protocol.EventChange) {
				return
			}
		case <-tick.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// RunSweeper applies liveness expiry until ctx ends.
func (s *Store) RunSweeper(ctx context.Context) {
	iv := s.cfg.SweepInterval
	if iv <= 0 {
		iv = time.Second
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep()
		}
	}
}
