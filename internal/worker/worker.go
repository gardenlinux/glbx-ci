// Package worker implements the glbx-ci worker: registration with a Bloom
// filter of the local object store, liveness heartbeats, waiting for
// assignments, executing the build → rebuild → publish pipeline through glbx
// and reporting progress and results through whole-record replacements.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/bloom"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
)

// Executor is the glbx surface the worker uses; *glbx.CLI implements it.
type Executor interface {
	Build(ctx context.Context, key, arch, workDir string) (*glbx.BuildResult, error)
	PublishStaged(ctx context.Context, key, arch, aliasFile string) error
	CheckReproducible(ctx context.Context, key, arch, workDir string) (*glbx.ReproNode, error)
	PublishManifest(ctx context.Context, manifest, arch string) error
	PublishBlobs(ctx context.Context, hashes ...string) error
	PublishAliases(ctx context.Context, aliasFile, arch string) error
	ListCache(ctx context.Context) ([]bloom.Digest, error)
}

var _ Executor = (*glbx.CLI)(nil)

// Failure reasons (short, human-readable).
const (
	ReasonBuildFailed      = "build failed"
	ReasonBuildNotStarted  = "build could not start"
	ReasonNotReproducible  = "not reproducible"
	ReasonRebuildFailed    = "rebuild failed"
	ReasonRebuildNotStart  = "rebuild could not start"
	ReasonPublishFailed    = "publish failed"
	ReasonSessionLost      = "session lost"
	ReasonGlbxCrashed      = "glbx crashed"
	ReasonInvalidAssigment = "invalid assignment"
)

// Errors returned by Run.
var (
	// ErrNoSession: the session did not exist at registration. Whether that
	// is a normal late arrival or an invalid rerun is the adapter's policy
	// (OPEN-12); see glbx-ci-gha.
	ErrNoSession = errors.New("session does not exist")
	// ErrExpired: rendezvous declared this worker lost.
	ErrExpired = errors.New("worker expired")
	// ErrSessionLost: the session disappeared during an assignment.
	ErrSessionLost = errors.New("session lost during an assignment")
)

// Worker is one worker process.
type Worker struct {
	Client *rdzvclient.Client
	ID     string
	Arch   string
	Label  string
	Exec   Executor
	// WorkDir holds per-assignment scratch files.
	WorkDir string
	// LogRegistry/LogRepository locate published log blobs (e.g. "ghcr.io",
	// "gardenlinux/glbf-staging/objstore").
	LogRegistry, LogRepository string
	// Metadata is provider execution metadata (e.g. "job_url").
	Metadata map[string]string

	// CacheDir and MinFree implement the disk-space guard: when free space
	// on CacheDir's filesystem falls below MinFree bytes after an attempt,
	// the local object store is wiped (it is a pure cache; inputs are
	// re-fetched from the shared store on demand). 0 disables the guard.
	CacheDir string
	MinFree  uint64

	HeartbeatInterval time.Duration // default 15 s
	Log               *slog.Logger
	Now               func() time.Time

	mu       sync.Mutex
	revision int64
	filter   *bloom.Filter
	// Count of executed assignments.
	Executed int
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

func (w *Worker) defaults() {
	if w.Log == nil {
		w.Log = slog.Default()
	}
	if w.HeartbeatInterval <= 0 {
		w.HeartbeatInterval = 15 * time.Second
	}
}

// Run registers the worker and serves assignments until it is told to
// terminate (nil), the session ends while idle (nil), or an infrastructure
// failure occurs (error).
func (w *Worker) Run(ctx context.Context) error {
	w.defaults()
	if err := protocol.ValidID("worker id", w.ID); err != nil {
		return err
	}
	if err := os.MkdirAll(w.WorkDir, 0o755); err != nil {
		return err
	}
	f, err := w.buildFilter(ctx)
	if err != nil {
		return fmt.Errorf("initial cache filter: %w", err)
	}
	w.filter = f
	rec := protocol.WorkerRecord{
		WorkerID: w.ID, Architecture: w.Arch, Label: w.Label,
		Lifecycle: protocol.Waiting, Filter: f, Metadata: w.Metadata,
	}
	rev, err := w.register(ctx, rec)
	if err != nil {
		return err
	}
	w.revision = rev
	w.Log.Info("registered", "worker", w.ID, "arch", w.Arch, "label", w.Label, "filter_bits", f.SetBits())

	// Heartbeats run independently of execution and notifications. Their
	// failure modes cancel the run context.
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go w.heartbeat(runCtx, cancel)

	for {
		rec, err := w.waitForInstruction(runCtx)
		if err != nil {
			c := context.Cause(runCtx)
			if errors.Is(err, errDeletedIdle) || errors.Is(c, errSessionGone) {
				w.Log.Info("session ended while waiting; exiting", "executed", w.Executed)
				return nil
			}
			if c != nil && !errors.Is(c, context.Canceled) {
				return c
			}
			return err
		}
		switch rec.Lifecycle {
		case protocol.Terminate:
			w.Log.Info("terminated by scheduler", "executed", w.Executed)
			return nil
		case protocol.Assigned:
			if err := w.execute(runCtx, rec); err != nil {
				c := context.Cause(runCtx)
				if errors.Is(c, errSessionGone) || errors.Is(err, errSessionGone) {
					return ErrSessionLost
				}
				if c != nil && !errors.Is(c, context.Canceled) {
					return c
				}
				return err
			}
		}
	}
}

func (w *Worker) register(ctx context.Context, rec protocol.WorkerRecord) (int64, error) {
	for attempt := 0; ; attempt++ {
		rev, err := w.Client.Register(ctx, rec)
		switch {
		case err == nil:
			return rev, nil
		case rdzvclient.HasCode(err, protocol.CodeSessionMissing):
			return 0, ErrNoSession
		case rdzvclient.HasCode(err, protocol.CodeExists):
			// A retried registration that already landed.
			v, gerr := w.Client.Worker(ctx, rec.WorkerID)
			if gerr != nil {
				return 0, gerr
			}
			if v.Record.Architecture != rec.Architecture || v.Record.Label != rec.Label {
				return 0, fmt.Errorf("worker ID %s is already registered with a different class", rec.WorkerID)
			}
			if v.Expired {
				return 0, ErrExpired
			}
			return v.Record.Revision, nil
		case rdzvclient.IsTransient(err) && ctx.Err() == nil:
			w.Log.Warn("registration failed, retrying", "err", err)
			if !sleep(ctx, backoff(attempt)) {
				return 0, ctx.Err()
			}
		default:
			return 0, err
		}
	}
}

func (w *Worker) heartbeat(ctx context.Context, cancel context.CancelCauseFunc) {
	t := time.NewTicker(w.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := w.Client.WorkerHeartbeat(ctx, w.ID)
		switch {
		case err == nil:
		case rdzvclient.HasCode(err, protocol.CodeExpired):
			w.Log.Error("rendezvous declared this worker expired")
			cancel(ErrExpired)
			return
		case rdzvclient.HasCode(err, protocol.CodeSessionMissing):
			cancel(errSessionGone)
			return
		case ctx.Err() == nil:
			w.Log.Warn("heartbeat failed", "err", err)
		}
	}
}

var (
	errDeletedIdle = errors.New("session deleted while idle")
	errSessionGone = errors.New("session gone")
)

// waitForInstruction subscribes, fetches and waits until the record is
// ASSIGNED or TERMINATE.
func (w *Worker) waitForInstruction(ctx context.Context) (protocol.WorkerRecord, error) {
	for attempt := 0; ; {
		if errors.Is(context.Cause(ctx), errSessionGone) {
			return protocol.WorkerRecord{}, errDeletedIdle
		}
		sub, err := w.Client.SubscribeWorker(ctx, w.ID)
		if err != nil {
			if errors.Is(err, rdzvclient.ErrDeleted) || rdzvclient.HasCode(err, protocol.CodeSessionMissing) {
				return protocol.WorkerRecord{}, errDeletedIdle
			}
			if rdzvclient.HasCode(err, protocol.CodeExpired) {
				return protocol.WorkerRecord{}, ErrExpired
			}
			if ctx.Err() != nil {
				return protocol.WorkerRecord{}, ctx.Err()
			}
			w.Log.Warn("subscription failed, retrying", "err", err)
			if !sleep(ctx, backoff(attempt)) {
				return protocol.WorkerRecord{}, ctx.Err()
			}
			attempt++
			continue
		}
		attempt = 0
		rec, err := w.waitOn(ctx, sub)
		sub.Close()
		if err == errResubscribe {
			continue
		}
		return rec, err
	}
}

var errResubscribe = errors.New("resubscribe")

func (w *Worker) waitOn(ctx context.Context, sub *rdzvclient.Subscription) (protocol.WorkerRecord, error) {
	for {
		v, err := w.Client.Worker(ctx, w.ID)
		switch {
		case err == nil:
			if v.Expired {
				return protocol.WorkerRecord{}, ErrExpired
			}
			w.revision = v.Record.Revision
			switch v.Record.Lifecycle {
			case protocol.Assigned, protocol.Terminate:
				return v.Record, nil
			}
		case rdzvclient.HasCode(err, protocol.CodeSessionMissing):
			return protocol.WorkerRecord{}, errDeletedIdle
		case rdzvclient.HasCode(err, protocol.CodeExpired):
			return protocol.WorkerRecord{}, ErrExpired
		case ctx.Err() != nil:
			return protocol.WorkerRecord{}, ctx.Err()
		default:
			w.Log.Warn("fetching own record failed", "err", err)
			if !sleep(ctx, time.Second) {
				return protocol.WorkerRecord{}, ctx.Err()
			}
			continue
		}
		select {
		case <-sub.Changes:
		case <-sub.Done:
			if errors.Is(sub.Err(), rdzvclient.ErrDeleted) {
				return protocol.WorkerRecord{}, errDeletedIdle
			}
			return protocol.WorkerRecord{}, errResubscribe
		case <-ctx.Done():
			return protocol.WorkerRecord{}, ctx.Err()
		}
	}
}

// replace writes the complete record, retrying ambiguous failures without
// ever applying an update twice: the worker exclusively owns the record while
// ASSIGNED/RUNNING, so a conflict after a retried write is resolved by
// reading the record back and comparing.
func (w *Worker) replace(ctx context.Context, rec protocol.WorkerRecord) error {
	req := protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: w.revision, Record: rec}
	retried := false
	for attempt := 0; ; attempt++ {
		rev, err := w.Client.Replace(ctx, w.ID, req)
		switch {
		case err == nil:
			w.revision = rev
			return nil
		case rdzvclient.HasCode(err, protocol.CodeSessionMissing):
			return ErrSessionLost
		case rdzvclient.HasCode(err, protocol.CodeExpired):
			return ErrExpired
		case rdzvclient.HasCode(err, protocol.CodeConflict) && retried:
			v, gerr := w.Client.Worker(ctx, w.ID)
			if gerr == nil && sameWrite(v.Record, rec) {
				w.revision = v.Record.Revision
				return nil
			}
			return fmt.Errorf("record replaced unexpectedly: %w", err)
		case rdzvclient.IsTransient(err) && ctx.Err() == nil:
			retried = true
			w.Log.Warn("record update failed, retrying", "err", err)
			if !sleep(ctx, backoff(attempt)) {
				return ctx.Err()
			}
		default:
			return err
		}
	}
}

func sameWrite(have, want protocol.WorkerRecord) bool {
	if have.Lifecycle != want.Lifecycle || (have.Assignment == nil) != (want.Assignment == nil) {
		return false
	}
	if have.Assignment == nil {
		return true
	}
	a, b := have.Assignment, want.Assignment
	return a.AssignmentID == b.AssignmentID && a.Progress == b.Progress && a.Outcome == b.Outcome
}

func (w *Worker) buildFilter(ctx context.Context) (*bloom.Filter, error) {
	ds, err := w.Exec.ListCache(ctx)
	if err != nil {
		return nil, err
	}
	return bloom.FromDigests(ds), nil
}

// attempt tracks one assignment's record as it is reported.
type attempt struct {
	w   *Worker
	rec protocol.WorkerRecord
	a   *protocol.Assignment
}

func (at *attempt) update(ctx context.Context) error {
	r := at.rec.Clone()
	a := *at.a
	r.Assignment = &a
	r.Filter = nil // keep the last reported filter while running
	return at.w.replace(ctx, r)
}

func (at *attempt) stamp(p **time.Time) {
	t := at.w.now()
	*p = &t
}

func (w *Worker) logRef(hash string) *protocol.LogRef {
	if hash == "" || w.LogRegistry == "" {
		return nil
	}
	return &protocol.LogRef{Registry: w.LogRegistry, Repository: w.LogRepository, Digest: "sha256:" + strings.TrimPrefix(hash, "sha256:")}
}

// execute runs one assignment to its terminal report.
func (w *Worker) execute(ctx context.Context, assigned protocol.WorkerRecord) error {
	w.Executed++
	a := *assigned.Assignment
	a.Progress = protocol.FreshProgress()
	a.Outcome, a.Reason, a.Detail, a.Manifest = "", "", "", ""
	a.Logs = protocol.Logs{}
	at := &attempt{w: w, rec: assigned.Clone(), a: &a}
	at.rec.Lifecycle = protocol.Running
	at.rec.Metadata = w.Metadata
	key := a.TargetID
	log := w.Log.With("target", key, "assignment", a.AssignmentID)
	log.Info("assignment received")
	at.stamp(&a.Timing.StartedAt)

	dir := filepath.Join(w.WorkDir, a.AssignmentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return w.finish(ctx, at, protocol.OutcomeError, "worker scratch directory", err.Error())
	}
	defer os.RemoveAll(dir)

	if key == "" {
		return w.finish(ctx, at, protocol.OutcomeError, ReasonInvalidAssigment, "assignment has no target")
	}

	// Phase 1: build, then upload blobs (outputs, log, SBOM) with the map
	// alias withheld until the rebuild verified reproducibility.
	a.Progress.Build = protocol.PhaseRunning
	at.stamp(&a.Timing.BuildStarted)
	if err := at.update(ctx); err != nil {
		return err
	}
	res, err := w.Exec.Build(ctx, key, w.Arch, dir)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if res != nil && res.Log != "" {
		a.Logs.Build = w.logRef(res.Log)
	}
	switch {
	case res != nil && res.State == "failed":
		a.Progress.Build = protocol.PhaseFailed
		w.publishLogs(ctx, log, res.Log, &a.Logs.Build)
		return w.finish(ctx, at, protocol.OutcomeFailed, ReasonBuildFailed, nonEmpty(res.Error, errString(err)))
	case res == nil || err != nil:
		// glbx produced no result (it could not set up the build) or
		// exited abnormally despite a result: infrastructure.
		a.Progress.Build = protocol.PhaseError
		a.Logs.Build = nil
		reason := ReasonBuildNotStarted
		var le *glbx.LaunchError
		if errors.As(err, &le) {
			reason = ReasonGlbxCrashed
		}
		return w.finish(ctx, at, protocol.OutcomeError, reason, errString(err))
	}
	aliases := filepath.Join(dir, "aliases.json")
	if err := w.Exec.PublishStaged(ctx, key, w.Arch, aliases); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		a.Progress.Build = protocol.PhaseError
		a.Logs.Build = nil // the upload did not complete
		return w.finish(ctx, at, protocol.OutcomeError, ReasonPublishFailed, "uploading build outputs: "+err.Error())
	}
	a.Progress.Build = protocol.PhaseSuccess
	a.Manifest = res.Manifest

	// Phase 2: rebuild and verify reproducibility (same worker: the built
	// output and its alias are in the local store).
	a.Progress.Rebuild = protocol.PhaseRunning
	at.stamp(&a.Timing.RebuildStarted)
	if err := at.update(ctx); err != nil {
		return err
	}
	node, err := w.Exec.CheckReproducible(ctx, key, w.Arch, dir)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if node != nil && node.Log != "" {
		a.Logs.Rebuild = w.logRef(node.Log)
	}
	switch {
	case node == nil:
		a.Progress.Rebuild = protocol.PhaseError
		return w.finish(ctx, at, protocol.OutcomeError, ReasonRebuildNotStart, errString(err))
	case node.State == "mismatch":
		a.Progress.Rebuild = protocol.PhaseFailed
		// Publish the rebuilt manifest for inspection, never an alias: the
		// target stays unbuilt and is rechecked by the next run.
		if node.ReproducedManifest != "" {
			if perr := w.Exec.PublishManifest(ctx, node.ReproducedManifest, w.Arch); perr != nil {
				log.Warn("publishing the non-reproducible rebuild failed", "err", perr)
			}
		}
		w.publishLogs(ctx, log, node.Log, &a.Logs.Rebuild)
		detail := fmt.Sprintf("original manifest %s, rebuilt manifest %s", node.OriginalManifest, node.ReproducedManifest)
		return w.finish(ctx, at, protocol.OutcomeFailed, ReasonNotReproducible, detail)
	case node.State != "match":
		a.Progress.Rebuild = protocol.PhaseFailed
		w.publishLogs(ctx, log, node.Log, &a.Logs.Rebuild)
		return w.finish(ctx, at, protocol.OutcomeFailed, ReasonRebuildFailed, nonEmpty(node.Error, errString(err)))
	case err != nil:
		// A match with a non-zero exit is contradictory: infrastructure.
		a.Progress.Rebuild = protocol.PhaseError
		return w.finish(ctx, at, protocol.OutcomeError, ReasonGlbxCrashed, errString(err))
	}
	a.Progress.Rebuild = protocol.PhaseSuccess

	// Phase 3: publish the rebuild log and the withheld map aliases.
	a.Progress.Publish = protocol.PhaseRunning
	at.stamp(&a.Timing.PublishStarted)
	if err := at.update(ctx); err != nil {
		return err
	}
	if node.Log != "" {
		if err := w.Exec.PublishBlobs(ctx, node.Log); err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			a.Logs.Rebuild = nil
			a.Progress.Publish = protocol.PhaseError
			return w.finish(ctx, at, protocol.OutcomeError, ReasonPublishFailed, "uploading rebuild log: "+err.Error())
		}
	}
	if err := w.Exec.PublishAliases(ctx, aliases, w.Arch); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		a.Progress.Publish = protocol.PhaseError
		return w.finish(ctx, at, protocol.OutcomeError, ReasonPublishFailed, err.Error())
	}
	a.Progress.Publish = protocol.PhaseSuccess
	return w.finish(ctx, at, protocol.OutcomeSuccess, "", "")
}

// publishLogs uploads the log blob of a failed phase (best effort). On
// failure the reference is dropped: a log that could not be published has no
// blob reference.
func (w *Worker) publishLogs(ctx context.Context, log *slog.Logger, hash string, ref **protocol.LogRef) {
	if hash == "" {
		*ref = nil
		return
	}
	if err := w.Exec.PublishBlobs(ctx, hash); err != nil {
		log.Warn("publishing the failure log failed", "err", err)
		*ref = nil
	}
}

// finish reports the terminal result with a refreshed filter and returns
// ownership to the scheduler.
func (w *Worker) finish(ctx context.Context, at *attempt, outcome protocol.Outcome, reason, detail string) error {
	a := at.a
	a.Outcome, a.Reason, a.Detail = outcome, reason, truncate(detail, 4000)
	at.stamp(&a.Timing.FinishedAt)
	log := w.Log.With("target", a.TargetID, "assignment", a.AssignmentID)
	if outcome == protocol.OutcomeSuccess {
		log.Info("assignment succeeded")
	} else {
		log.Warn("assignment finished unsuccessfully", "outcome", outcome, "reason", reason, "detail", truncate(detail, 300))
	}
	w.guardDisk(ctx)
	if f, err := w.buildFilter(ctx); err == nil {
		w.filter = f
	} else if ctx.Err() == nil {
		log.Warn("refreshing the cache filter failed; reporting the previous one", "err", err)
	}
	r := at.rec.Clone()
	r.Lifecycle = protocol.Waiting
	ac := *a
	r.Assignment = &ac
	r.Filter = w.filter
	return w.replace(ctx, r)
}

func (w *Worker) guardDisk(ctx context.Context) {
	if w.MinFree == 0 || w.CacheDir == "" {
		return
	}
	free, err := freeBytes(w.CacheDir)
	if err != nil || free >= w.MinFree {
		return
	}
	w.Log.Warn("low disk space: wiping the local object store", "free", free, "min_free", w.MinFree, "cache", w.CacheDir)
	entries, err := os.ReadDir(w.CacheDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(w.CacheDir, e.Name()))
	}
}

func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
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
