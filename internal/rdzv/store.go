// Package rdzv implements the glbx-ci rendezvous service: an in-memory store of
// sessions and worker records with atomic whole-record replacement, lifecycle
// ownership checks, liveness tracking and coalesced SSE change notifications.
// It never contains or evaluates the build graph.
package rdzv

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// Config holds the liveness parameters.
type Config struct {
	// WorkerTimeout expires a worker that has not been heard from (heartbeat or
	// write) for this long. Expiration is sticky.
	WorkerTimeout time.Duration
	// SchedulerTimeout deletes a session whose scheduler has started but not
	// heartbeated for this long.
	SchedulerTimeout time.Duration
	// StartupGrace deletes a session whose scheduler never heartbeated within
	// this time after creation.
	StartupGrace time.Duration
	// SweepInterval is the liveness check period.
	SweepInterval time.Duration
	// MaxSessions bounds the number of concurrently active sessions.
	MaxSessions int
}

// DefaultConfig returns production defaults.
func DefaultConfig() Config {
	return Config{
		WorkerTimeout:    2 * time.Minute,
		SchedulerTimeout: 2 * time.Minute,
		StartupGrace:     45 * time.Minute,
		SweepInterval:    time.Second,
		MaxSessions:      256,
	}
}

type subscriber struct {
	ch   chan struct{} // capacity 1: one pending notification, coalesced
	done chan struct{} // closed when the session is deleted
}

func newSubscriber() *subscriber {
	return &subscriber{ch: make(chan struct{}, 1), done: make(chan struct{})}
}

func (s *subscriber) notify() {
	select {
	case s.ch <- struct{}{}:
	default:
	}
}

type worker struct {
	rec        protocol.WorkerRecord
	expired    bool
	lastSeen   time.Time
	registered time.Time
	subs       map[*subscriber]struct{}
}

type session struct {
	runID         string
	created       time.Time
	metadata      map[string]string
	schedulerSeen *time.Time
	workers       map[string]*worker
	schedSubs     map[*subscriber]struct{}
}

// Store is the in-memory session store. All methods are safe for concurrent use.
type Store struct {
	cfg Config
	now func() time.Time

	mu       sync.Mutex
	sessions map[string]*session
	// stats
	deletedAbandoned int
}

// NewStore returns an empty store.
func NewStore(cfg Config) *Store {
	return &Store{cfg: cfg, now: time.Now, sessions: make(map[string]*session)}
}

// Error is a store error carrying an HTTP status and protocol code.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func errf(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Msg: fmt.Sprintf(format, args...)}
}

func errSessionMissing(run string) *Error {
	return errf(http.StatusNotFound, protocol.CodeSessionMissing, "session %s does not exist", run)
}

// CreateSession creates a new empty session.
func (s *Store) CreateSession(req protocol.CreateSessionRequest) error {
	if err := protocol.ValidID("run id", req.RunID); err != nil {
		return errf(http.StatusBadRequest, protocol.CodeBadRequest, "%v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[req.RunID]; ok {
		return errf(http.StatusConflict, protocol.CodeExists, "session %s already exists", req.RunID)
	}
	if s.cfg.MaxSessions > 0 && len(s.sessions) >= s.cfg.MaxSessions {
		return errf(http.StatusServiceUnavailable, protocol.CodeConflict, "too many active sessions")
	}
	s.sessions[req.RunID] = &session{
		runID:     req.RunID,
		created:   s.now(),
		metadata:  req.Metadata,
		workers:   make(map[string]*worker),
		schedSubs: make(map[*subscriber]struct{}),
	}
	return nil
}

// DeleteSession removes a session and wakes every subscriber.
func (s *Store) DeleteSession(run string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[run]
	if !ok {
		return errSessionMissing(run)
	}
	s.deleteLocked(sess)
	return nil
}

func (s *Store) deleteLocked(sess *session) {
	delete(s.sessions, sess.runID)
	for sub := range sess.schedSubs {
		close(sub.done)
	}
	for _, w := range sess.workers {
		for sub := range w.subs {
			close(sub.done)
		}
	}
	sess.schedSubs = nil
	for _, w := range sess.workers {
		w.subs = nil
	}
}

// Session returns the complete state of a session.
func (s *Store) Session(run string) (protocol.SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[run]
	if !ok {
		return protocol.SessionState{}, errSessionMissing(run)
	}
	st := protocol.SessionState{RunID: run, CreatedAt: sess.created, ServerTime: s.now()}
	if sess.schedulerSeen != nil {
		t := *sess.schedulerSeen
		st.SchedulerSeen = &t
	}
	st.Workers = make([]protocol.WorkerState, 0, len(sess.workers))
	for _, w := range sess.workers {
		st.Workers = append(st.Workers, protocol.WorkerState{
			Record: w.rec.Clone(), Expired: w.expired, LastSeen: w.lastSeen, Registered: w.registered,
		})
	}
	// Stable order: registration time, then id.
	sort.Slice(st.Workers, func(i, j int) bool {
		a, b := st.Workers[i], st.Workers[j]
		if !a.Registered.Equal(b.Registered) {
			return a.Registered.Before(b.Registered)
		}
		return a.Record.WorkerID < b.Record.WorkerID
	})
	return st, nil
}

// Register adds a worker's initial WAITING record.
func (s *Store) Register(run string, rec protocol.WorkerRecord) (int64, error) {
	if err := protocol.ValidID("worker id", rec.WorkerID); err != nil {
		return 0, errf(http.StatusBadRequest, protocol.CodeBadRequest, "%v", err)
	}
	if rec.Lifecycle != protocol.Waiting || rec.Assignment != nil {
		return 0, errf(http.StatusBadRequest, protocol.CodeBadRequest, "a worker registers as WAITING without an assignment")
	}
	if rec.Filter == nil {
		return 0, errf(http.StatusBadRequest, protocol.CodeBadRequest, "registration requires the initial cache filter")
	}
	if rec.Architecture == "" {
		return 0, errf(http.StatusBadRequest, protocol.CodeBadRequest, "registration requires an architecture")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[run]
	if !ok {
		return 0, errSessionMissing(run)
	}
	if _, ok := sess.workers[rec.WorkerID]; ok {
		return 0, errf(http.StatusConflict, protocol.CodeExists, "worker %s is already registered", rec.WorkerID)
	}
	now := s.now()
	rec.Revision = 1
	sess.workers[rec.WorkerID] = &worker{rec: rec.Clone(), lastSeen: now, registered: now, subs: make(map[*subscriber]struct{})}
	notifyAll(sess.schedSubs)
	return 1, nil
}

// Worker returns one worker's record and expiration flag.
func (s *Store) Worker(run, id string) (protocol.WorkerView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.workerLocked(run, id)
	if err != nil {
		return protocol.WorkerView{}, err
	}
	return protocol.WorkerView{Record: w.rec.Clone(), Expired: w.expired}, nil
}

func (s *Store) workerLocked(run, id string) (*worker, *Error) {
	sess, ok := s.sessions[run]
	if !ok {
		return nil, errSessionMissing(run)
	}
	w, ok := sess.workers[id]
	if !ok {
		return nil, errf(http.StatusNotFound, protocol.CodeNotFound, "worker %s is not registered", id)
	}
	return w, nil
}

// Replace atomically replaces one worker record subject to the lifecycle
// ownership rules.
func (s *Store) Replace(run, id string, req protocol.ReplaceRequest) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[run]
	if !ok {
		return 0, errSessionMissing(run)
	}
	w, ok := sess.workers[id]
	if !ok {
		return 0, errf(http.StatusNotFound, protocol.CodeNotFound, "worker %s is not registered", id)
	}
	if w.expired {
		return 0, errf(http.StatusGone, protocol.CodeExpired, "worker %s has expired", id)
	}
	cur := w.rec
	if req.ExpectedRevision != cur.Revision {
		return 0, errf(http.StatusConflict, protocol.CodeConflict, "stale revision %d (current %d)", req.ExpectedRevision, cur.Revision)
	}
	next := req.Record.Clone()
	if next.WorkerID != cur.WorkerID || next.Architecture != cur.Architecture || next.Label != cur.Label {
		return 0, errf(http.StatusBadRequest, protocol.CodeBadRequest, "worker identity, architecture and label are immutable")
	}
	if err := validateTransition(req.Writer, cur, next); err != nil {
		return 0, err
	}
	switch req.Writer {
	case protocol.WriterScheduler:
		// The scheduler never owns the filter or provider metadata.
		next.Filter = cur.Filter
		next.Metadata = cur.Metadata
	case protocol.WriterWorker:
		if next.Filter == nil {
			next.Filter = cur.Filter
		}
		if next.Metadata == nil {
			next.Metadata = cur.Metadata
		}
		w.lastSeen = s.now()
	}
	next.Revision = cur.Revision + 1
	w.rec = next
	if req.Writer == protocol.WriterScheduler {
		notifyAll(w.subs)
	} else {
		notifyAll(sess.schedSubs)
	}
	return next.Revision, nil
}

func validateTransition(writer protocol.Writer, cur, next protocol.WorkerRecord) *Error {
	conflict := func(format string, args ...any) *Error {
		return errf(http.StatusConflict, protocol.CodeConflict, format, args...)
	}
	switch writer {
	case protocol.WriterScheduler:
		if cur.Lifecycle != protocol.Waiting {
			return conflict("scheduler may only write a WAITING worker (worker is %s)", cur.Lifecycle)
		}
		switch next.Lifecycle {
		case protocol.Assigned:
			a := next.Assignment
			if a == nil || a.AssignmentID == "" || a.TargetID == "" {
				return errf(http.StatusBadRequest, protocol.CodeBadRequest, "ASSIGNED requires an assignment with id and target")
			}
			if err := protocol.ValidID("assignment id", a.AssignmentID); err != nil {
				return errf(http.StatusBadRequest, protocol.CodeBadRequest, "%v", err)
			}
			if cur.Assignment != nil && cur.Assignment.AssignmentID == a.AssignmentID {
				return conflict("assignment %s was already used", a.AssignmentID)
			}
			if a.Progress != protocol.FreshProgress() || a.Outcome != "" {
				return errf(http.StatusBadRequest, protocol.CodeBadRequest, "a new assignment starts with fresh progress and no outcome")
			}
		case protocol.Terminate:
		default:
			return conflict("scheduler may set ASSIGNED or TERMINATE, not %s", next.Lifecycle)
		}
	case protocol.WriterWorker:
		if cur.Lifecycle != protocol.Assigned && cur.Lifecycle != protocol.Running {
			return conflict("worker may not write while %s", cur.Lifecycle)
		}
		if next.Assignment == nil || cur.Assignment == nil ||
			next.Assignment.AssignmentID != cur.Assignment.AssignmentID ||
			next.Assignment.TargetID != cur.Assignment.TargetID {
			return conflict("assignment identity mismatch")
		}
		switch next.Lifecycle {
		case protocol.Running:
			if next.Assignment.Outcome != "" {
				return errf(http.StatusBadRequest, protocol.CodeBadRequest, "RUNNING record must not carry an outcome")
			}
		case protocol.Waiting:
			if next.Assignment.Outcome == "" {
				return errf(http.StatusBadRequest, protocol.CodeBadRequest, "completing an attempt requires an outcome")
			}
		default:
			return conflict("worker may set RUNNING or WAITING, not %s", next.Lifecycle)
		}
	default:
		return errf(http.StatusBadRequest, protocol.CodeBadRequest, "unknown writer %q", writer)
	}
	return nil
}

// WorkerHeartbeat refreshes a worker's liveness timestamp.
func (s *Store) WorkerHeartbeat(run, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.workerLocked(run, id)
	if err != nil {
		return err
	}
	if w.expired {
		return errf(http.StatusGone, protocol.CodeExpired, "worker %s has expired", id)
	}
	w.lastSeen = s.now()
	return nil
}

// SchedulerHeartbeat refreshes the scheduler liveness timestamp.
func (s *Store) SchedulerHeartbeat(run string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[run]
	if !ok {
		return errSessionMissing(run)
	}
	t := s.now()
	sess.schedulerSeen = &t
	return nil
}

// SubscribeSession registers a session-scope subscriber.
func (s *Store) SubscribeSession(run string) (*subscriber, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[run]
	if !ok {
		return nil, nil, errSessionMissing(run)
	}
	sub := newSubscriber()
	sess.schedSubs[sub] = struct{}{}
	return sub, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if sess.schedSubs != nil {
			delete(sess.schedSubs, sub)
		}
	}, nil
}

// SubscribeWorker registers a subscriber for one worker record.
func (s *Store) SubscribeWorker(run, id string) (*subscriber, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.workerLocked(run, id)
	if err != nil {
		return nil, nil, err
	}
	if w.expired {
		return nil, nil, errf(http.StatusGone, protocol.CodeExpired, "worker %s has expired", id)
	}
	sub := newSubscriber()
	w.subs[sub] = struct{}{}
	return sub, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if w.subs != nil {
			delete(w.subs, sub)
		}
	}, nil
}

// Sweep applies liveness expiry once. It is called periodically by Run.
func (s *Store) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, sess := range s.sessions {
		if sess.schedulerSeen == nil && now.Sub(sess.created) > s.cfg.StartupGrace {
			s.deletedAbandoned++
			s.deleteLocked(sess)
			continue
		}
		if sess.schedulerSeen != nil && now.Sub(*sess.schedulerSeen) > s.cfg.SchedulerTimeout {
			s.deletedAbandoned++
			s.deleteLocked(sess)
			continue
		}
		for _, w := range sess.workers {
			if !w.expired && now.Sub(w.lastSeen) > s.cfg.WorkerTimeout {
				w.expired = true
				notifyAll(sess.schedSubs)
				// Wake the worker's own waiter too: its next read reports expiry.
				notifyAll(w.subs)
			}
		}
	}
}

// Stats is a small operational summary.
type Stats struct {
	Sessions         int `json:"sessions"`
	Workers          int `json:"workers"`
	DeletedAbandoned int `json:"deleted_abandoned"`
}

// Stats reports current counts.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Sessions: len(s.sessions), DeletedAbandoned: s.deletedAbandoned}
	for _, sess := range s.sessions {
		st.Workers += len(sess.workers)
	}
	return st
}

func notifyAll(subs map[*subscriber]struct{}) {
	for sub := range subs {
		sub.notify()
	}
}
