package sched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
)

// ResolveFunc resolves the exact input blob digests (hex) of a target.
// ResolveFunc resolves the input blob digests (hex) of a target. The set may
// be partial: unresolved describes what could not be resolved (for logging);
// err means no answer at all. Either way the target is scheduled, with
// locality ranked on whatever was resolved.
type ResolveFunc func(ctx context.Context, arch, key string) (blobs, unresolved []string, err error)

// PublishFunc delivers one snapshot to the UI.
type PublishFunc func(ctx context.Context, s *snapshot.Snapshot) error

// Loop runs the main scheduling loop of one run.
type Loop struct {
	Core    *Core
	Client  *rdzvclient.Client
	Resolve ResolveFunc
	// Publish is optional; without it no UI snapshots are produced.
	Publish PublishFunc
	// Graph computes the presentation graph (layout); it runs once in the
	// background. Defaults to snapshot.BuildGraph.
	Graph func() *snapshot.Graph
	Log   *slog.Logger

	HeartbeatInterval time.Duration // default 15 s
	// SafetyFetch bounds the time between complete fetches even without
	// notifications (default 30 s).
	SafetyFetch time.Duration
	// SnapshotInterval is the minimum time between snapshot preparations
	// (default 1 s).
	SnapshotInterval time.Duration
	// FinalSnapshotTimeout bounds the final snapshot delivery (default 60 s).
	FinalSnapshotTimeout time.Duration
	// ResolveWorkers is the number of concurrent resolutions per
	// architecture (default 1; glbx resolvers are serialized anyway).
	ResolveWorkers int

	Now func() time.Time

	warnings []string
	wmu      sync.Mutex
}

// Outcome is what Run returns.
type Outcome struct {
	Result Result
	// Aborted is set when the run could not complete normally (session lost,
	// cancellation); the result then contains infrastructure errors.
	Aborted error
}

type resolution struct {
	idx        int
	blobs      []string
	unresolved []string
	err        error
}

func (l *Loop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Loop) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	l.Log.Warn(msg)
	l.wmu.Lock()
	l.warnings = append(l.warnings, msg)
	l.wmu.Unlock()
}

func (l *Loop) defaults() {
	if l.Log == nil {
		l.Log = slog.Default()
	}
	if l.HeartbeatInterval <= 0 {
		l.HeartbeatInterval = 15 * time.Second
	}
	if l.SafetyFetch <= 0 {
		l.SafetyFetch = 30 * time.Second
	}
	if l.SnapshotInterval <= 0 {
		l.SnapshotInterval = time.Second
	}
	if l.FinalSnapshotTimeout <= 0 {
		l.FinalSnapshotTimeout = 60 * time.Second
	}
	if l.ResolveWorkers <= 0 {
		l.ResolveWorkers = 1
	}
	if l.Graph == nil {
		p := l.Core.Plan
		l.Graph = func() *snapshot.Graph { return snapshot.BuildGraph(p) }
	}
}

var errSessionLost = errors.New(ReasonSessionLost)

// Run executes the run to completion. ctx cancellation aborts the run
// (unfinished targets become infrastructure errors) but still finalizes.
func (l *Loop) Run(ctx context.Context) Outcome {
	l.defaults()
	c := l.Core
	// Background work uses its own context so that finalization can still
	// use the network after ctx is cancelled.
	bg, stopBG := context.WithCancel(context.Background())
	defer stopBG()

	// Presentation graph (layout) in the background; scheduling never waits.
	graphCh := make(chan *snapshot.Graph, 1)
	if l.Publish != nil {
		go func() {
			t := time.Now()
			g := l.Graph()
			l.Log.Info("presentation graph ready", "nodes", len(g.Nodes), "edges", len(g.Edges), "took", time.Since(t).Round(time.Millisecond))
			graphCh <- g
		}()
	}
	var up *uploader
	if l.Publish != nil {
		up = newUploader(bg, l.Publish, l.Log)
		defer up.close()
	}

	// Heartbeat.
	lost := make(chan struct{})
	var lostOnce sync.Once
	markLost := func() { lostOnce.Do(func() { close(lost) }) }
	go l.heartbeat(bg, markLost)

	// Input resolution workers, one queue per architecture.
	results := make(chan resolution, len(c.Targets))
	queues := map[string]chan int{}
	queue := func(arch string) chan int {
		q, ok := queues[arch]
		if !ok {
			q = make(chan int, len(c.Targets))
			queues[arch] = q
			for i := 0; i < l.ResolveWorkers; i++ {
				go func() {
					for idx := range q {
						t := c.Targets[idx]
						blobs, unresolved, err := l.Resolve(bg, arch, t.Plan.Key)
						select {
						case results <- resolution{idx, blobs, unresolved, err}:
						case <-bg.Done():
							return
						}
					}
				}()
			}
		}
		return q
	}
	defer func() {
		for _, q := range queues {
			close(q)
		}
	}()

	var (
		graph       *snapshot.Graph
		revision    int64
		lastSnap    time.Time
		sub         *rdzvclient.Subscription
		abortReason error
	)
	defer func() {
		if sub != nil {
			sub.Close()
		}
	}()
	subscribe := func() error {
		for attempt := 0; ; attempt++ {
			s, err := l.Client.SubscribeSession(ctx)
			if err == nil {
				sub = s
				return nil
			}
			if errors.Is(err, rdzvclient.ErrDeleted) || rdzvclient.HasCode(err, protocol.CodeSessionMissing) || rdzvclient.HasCode(err, protocol.CodeNotFound) {
				return errSessionLost
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			l.Log.Warn("subscription failed, retrying", "err", err)
			if !sleep(ctx, backoff(attempt)) {
				return ctx.Err()
			}
		}
	}

	needFetch := true
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()

	if err := subscribe(); err != nil {
		abortReason = err
	}
	for abortReason == nil {
		if needFetch {
			st, err := l.fetch(ctx)
			if err != nil {
				abortReason = err
				break
			}
			c.Reconcile(st)
			needFetch = false
		}
		// Drain finished resolutions without blocking.
	drain:
		for {
			select {
			case r := <-results:
				l.setInputs(r)
			default:
				break drain
			}
		}
		for _, i := range c.TakeNewlyReady() {
			if c.NeedsInputs(i) {
				c.MarkResolving(i)
				queue(c.Targets[i].Plan.Arch) <- i
			}
		}
		now := l.now()
		deadline := c.CheckGrace(now)
		for _, a := range c.Decide(now) {
			if err := l.dispatch(ctx, a); err != nil {
				if errors.Is(err, errSessionLost) || ctx.Err() != nil {
					abortReason = err
					break
				}
				needFetch = true
			}
		}
		if abortReason != nil {
			break
		}
		if c.Terminal() {
			break
		}
		if needFetch {
			continue
		}

		// No immediate scheduling work: opportunistic snapshot.
		if graph == nil {
			select {
			case graph = <-graphCh:
				c.Changed = true
			default:
			}
		}
		wait := l.SafetyFetch
		if up != nil && graph != nil && c.Changed {
			if since := time.Since(lastSnap); since >= l.SnapshotInterval && up.idle() {
				revision++
				up.offer(c.Snapshot(graph, revision, l.now(), false))
				c.Changed = false
				lastSnap = time.Now()
			} else if d := l.SnapshotInterval - since; d > 0 && d < wait {
				wait = d
			} else if wait > l.SnapshotInterval {
				wait = l.SnapshotInterval
			}
		}
		if !deadline.IsZero() {
			if d := deadline.Sub(l.now()); d < wait {
				wait = max(d, time.Millisecond)
			}
		}
		timer.Reset(wait)
		var graphWait <-chan *snapshot.Graph
		if graph == nil {
			graphWait = graphCh
		}
		select {
		case <-sub.Changes:
			needFetch = true
		case <-sub.Done:
			err := sub.Err()
			sub.Close()
			sub = nil
			if errors.Is(err, rdzvclient.ErrDeleted) {
				abortReason = errSessionLost
				break
			}
			l.Log.Warn("notification stream ended, resubscribing", "err", err)
			if err := subscribe(); err != nil {
				abortReason = err
				break
			}
			needFetch = true // subscribe-before-fetch
		case r := <-results:
			l.setInputs(r)
		case g := <-graphWait:
			graph = g
			c.Changed = true
		case <-timer.C:
			if deadline.IsZero() || l.now().Before(deadline) {
				needFetch = true // safety fetch
			}
		case <-lost:
			abortReason = errSessionLost
		case <-ctx.Done():
			abortReason = ctx.Err()
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}

	// Finalization.
	var aborted error
	if abortReason != nil {
		reason := ReasonSessionLost
		if !errors.Is(abortReason, errSessionLost) {
			reason = ReasonCancelled
		}
		aborted = fmt.Errorf("%s: %w", reason, abortReason)
		l.Log.Error("run aborted", "reason", reason, "err", abortReason)
		c.AbortUnfinished(reason)
	}
	final := context.Background()
	if l.Publish != nil {
		fctx, cancel := context.WithTimeout(final, l.FinalSnapshotTimeout)
		if graph == nil {
			select {
			case graph = <-graphCh:
			case <-fctx.Done():
			}
		}
		if graph == nil {
			l.warn("UI: presentation graph not ready in time; final snapshot not delivered")
		} else {
			up.close()
			revision++
			if err := l.Publish(fctx, c.Snapshot(graph, revision, l.now(), true)); err != nil {
				l.warn("UI: final snapshot delivery failed: %v", err)
			}
		}
		cancel()
	}
	res := c.Result(l.now(), l.warnings)
	if !errors.Is(abortReason, errSessionLost) {
		l.terminateAndDelete()
	}
	l.Log.Info("run finished", "success", res.Success, "counts", fmt.Sprintf("%+v", res.Counts))
	return Outcome{Result: res, Aborted: aborted}
}

// fetch fetches the complete session, retrying transient failures.
func (l *Loop) fetch(ctx context.Context) (protocol.SessionState, error) {
	for attempt := 0; ; attempt++ {
		st, err := l.Client.Session(ctx)
		if err == nil {
			return st, nil
		}
		if rdzvclient.HasCode(err, protocol.CodeSessionMissing) || rdzvclient.HasCode(err, protocol.CodeNotFound) {
			return st, errSessionLost
		}
		if ctx.Err() != nil {
			return st, ctx.Err()
		}
		l.Log.Warn("session fetch failed, retrying", "err", err)
		if !sleep(ctx, backoff(attempt)) {
			return st, ctx.Err()
		}
	}
}

// dispatch performs one assignment/termination write. An ambiguous write
// (transport failure) is reconciled by reading the worker record back before
// the reservation is released.
func (l *Loop) dispatch(ctx context.Context, a Action) error {
	c := l.Core
	req := protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: a.Expected, Record: a.Record}
	rev, err := l.Client.Replace(ctx, a.WorkerID, req)
	if err == nil {
		c.Committed(a, rev)
		l.logAction(a)
		return nil
	}
	switch {
	case rdzvclient.HasCode(err, protocol.CodeSessionMissing):
		c.Undo(a)
		return errSessionLost
	case rdzvclient.HasCode(err, protocol.CodeConflict), rdzvclient.HasCode(err, protocol.CodeExpired), rdzvclient.HasCode(err, protocol.CodeNotFound):
		// The record changed underneath us (or the worker expired): release
		// and refetch.
		c.Undo(a)
		return err
	case !rdzvclient.IsTransient(err) && ctx.Err() == nil:
		c.Undo(a)
		l.Log.Error("dispatch rejected", "worker", a.WorkerID, "err", err)
		return err
	}
	// Ambiguous (transport failure): the write may or may not have landed,
	// and a delayed request could still land later. Repeat the identical
	// write (same expected revision, same assignment ID) until the outcome
	// is definite: at most one of the attempts can succeed, and a conflict
	// is resolved by reading the record back.
	for attempt := 0; ; attempt++ {
		if !sleep(ctx, backoff(attempt)) {
			c.Undo(a)
			return ctx.Err()
		}
		rev, err = l.Client.Replace(ctx, a.WorkerID, req)
		switch {
		case err == nil:
			c.Committed(a, rev)
			l.logAction(a)
			return nil
		case rdzvclient.HasCode(err, protocol.CodeSessionMissing):
			c.Undo(a)
			return errSessionLost
		case rdzvclient.HasCode(err, protocol.CodeConflict):
			landed, rev, gerr := l.landed(ctx, a)
			if gerr != nil {
				if rdzvclient.IsTransient(gerr) && ctx.Err() == nil {
					continue
				}
				c.Undo(a)
				if rdzvclient.HasCode(gerr, protocol.CodeSessionMissing) {
					return errSessionLost
				}
				return gerr
			}
			if landed {
				c.Committed(a, rev)
				l.logAction(a)
				return errAmbiguousResolved
			}
			c.Undo(a)
			return err
		case rdzvclient.IsTransient(err) && ctx.Err() == nil:
			continue
		default:
			c.Undo(a)
			return err
		}
	}
}

// landed reads the worker record back and reports whether action a is (or
// was) in effect.
func (l *Loop) landed(ctx context.Context, a Action) (bool, int64, error) {
	v, err := l.Client.Worker(ctx, a.WorkerID)
	if err != nil {
		return false, 0, err
	}
	rec := v.Record
	if a.Target < 0 {
		return rec.Lifecycle == protocol.Terminate, rec.Revision, nil
	}
	return rec.Assignment != nil && rec.Assignment.AssignmentID == a.AssignmentID, rec.Revision, nil
}

// errAmbiguousResolved asks for a refetch after an ambiguous write that did
// land (the committed revision may already be outdated).
var errAmbiguousResolved = errors.New("ambiguous write resolved")

func (l *Loop) logAction(a Action) {
	if a.Target < 0 {
		l.Log.Info("retired worker", "worker", a.WorkerID)
		return
	}
	l.Log.Info("assigned", "worker", a.WorkerID, "target", l.Core.Targets[a.Target].Plan.Key, "assignment", a.AssignmentID)
}

func (l *Loop) heartbeat(ctx context.Context, lost func()) {
	t := time.NewTicker(l.HeartbeatInterval)
	defer t.Stop()
	for {
		err := l.Client.SchedulerHeartbeat(ctx)
		if rdzvclient.HasCode(err, protocol.CodeSessionMissing) || rdzvclient.HasCode(err, protocol.CodeNotFound) {
			lost()
			return
		}
		if err != nil && ctx.Err() == nil {
			l.Log.Warn("scheduler heartbeat failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// terminateAndDelete instructs remaining waiting workers to terminate, then
// deletes the session (which also wakes any other waiter).
func (l *Loop) terminateAndDelete() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if st, err := l.Client.Session(ctx); err == nil {
		l.Core.Reconcile(st)
		for _, rec := range l.Core.WaitingWorkers() {
			next := rec.Clone()
			next.Lifecycle = protocol.Terminate
			next.Filter = nil
			_, err := l.Client.Replace(ctx, rec.WorkerID, protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: rec.Revision, Record: next})
			if err != nil {
				l.Log.Debug("terminate worker", "worker", rec.WorkerID, "err", err)
			}
		}
	}
	for attempt := 0; attempt < 5; attempt++ {
		err := l.Client.DeleteSession(ctx)
		if err == nil || rdzvclient.HasCode(err, protocol.CodeSessionMissing) || rdzvclient.HasCode(err, protocol.CodeNotFound) {
			return
		}
		l.Log.Warn("session deletion failed", "err", err)
		if !sleep(ctx, backoff(attempt)) {
			break
		}
	}
	l.warn("rendezvous: session could not be deleted (it expires with the scheduler heartbeat)")
}

func backoff(attempt int) time.Duration {
	d := 250 * time.Millisecond << min(attempt, 6)
	return min(d, 10*time.Second)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// uploader is the single bounded snapshot uploader with at most one pending
// latest snapshot.
type uploader struct {
	publish PublishFunc
	log     *slog.Logger
	ctx     context.Context
	cancel  context.CancelFunc

	mu      sync.Mutex
	pending *snapshot.Snapshot
	busy    bool
	wake    chan struct{}
	done    chan struct{}
	closed  bool
	lastErr string
}

func newUploader(parent context.Context, p PublishFunc, log *slog.Logger) *uploader {
	ctx, cancel := context.WithCancel(parent)
	u := &uploader{publish: p, log: log, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go u.run()
	return u
}

// idle reports whether nothing is pending or in flight.
func (u *uploader) idle() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.busy && u.pending == nil
}

func (u *uploader) offer(s *snapshot.Snapshot) {
	u.mu.Lock()
	u.pending = s
	u.mu.Unlock()
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *uploader) run() {
	defer close(u.done)
	failures := 0
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-u.wake:
		}
		for {
			u.mu.Lock()
			s := u.pending
			u.pending = nil
			u.busy = s != nil
			u.mu.Unlock()
			if s == nil {
				break
			}
			ctx, cancel := context.WithTimeout(u.ctx, 60*time.Second)
			err := u.publish(ctx, s)
			cancel()
			if err != nil && u.ctx.Err() == nil {
				failures++
				if msg := err.Error(); msg != u.lastErr {
					u.log.Warn("UI snapshot upload failed", "revision", s.Revision, "err", err)
					u.lastErr = msg
				}
				// Retry this snapshot unless a newer one arrives meanwhile.
				u.mu.Lock()
				if u.pending == nil {
					u.pending = s
				}
				u.mu.Unlock()
				if !sleep(u.ctx, backoff(failures)) {
					u.mu.Lock()
					u.busy = false
					u.mu.Unlock()
					return
				}
				continue
			}
			if err == nil {
				failures = 0
				u.lastErr = ""
			}
		}
		u.mu.Lock()
		u.busy = false
		u.mu.Unlock()
	}
}

// close stops the uploader (abandoning in-flight intermediate snapshots).
func (u *uploader) close() {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return
	}
	u.closed = true
	u.mu.Unlock()
	u.cancel()
	<-u.done
}

// setInputs records a resolution result; incomplete answers only cost
// locality precision and are logged to the scheduler's own output.
func (l *Loop) setInputs(r resolution) {
	c := l.Core
	key := c.Targets[r.idx].Plan.Key
	switch {
	case r.err != nil:
		l.Log.Warn("input resolution failed; scheduling without locality", "target", key, "err", r.err)
	case len(r.unresolved) > 0:
		l.Log.Warn("input set partially unresolved; ranking locality on the resolved part",
			"target", key, "resolved", len(r.blobs), "unresolved", len(r.unresolved), "first", r.unresolved[0])
	}
	c.SetInputs(r.idx, r.blobs, r.err)
}
