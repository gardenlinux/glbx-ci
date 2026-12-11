package sched

import (
	"strconv"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
)

// uiState maps the scheduler state onto the viewer vocabulary.
func uiState(s State) string {
	switch s {
	case Cached:
		return snapshot.StateCached
	case Success:
		return snapshot.StateSuccess
	case Failed, Error:
		return snapshot.StateFailure
	case Blocked:
		return snapshot.StateBlocked
	case Assigned, Running:
		return snapshot.StateRunning
	}
	return snapshot.StatePending
}

func uiStage(p protocol.PhaseState) string {
	switch p {
	case protocol.PhaseRunning:
		return snapshot.StageRunning
	case protocol.PhaseSuccess:
		return snapshot.StageSuccess
	case protocol.PhaseFailed, protocol.PhaseError:
		return snapshot.StageFailure
	}
	return snapshot.StageNotStarted
}

// Success reports whether the run as a whole succeeded: every target is
// cached or successfully built.
func (c *Core) Success() bool {
	for _, t := range c.Targets {
		if !t.State.Satisfied() {
			return false
		}
	}
	return true
}

// SnapshotCounts computes UI counts.
func (c *Core) SnapshotCounts() snapshot.Counts {
	n := c.Counts()
	return snapshot.Counts{Total: n.Total, Cached: n.Cached, Success: n.Successful, Failed: n.Failed,
		InfraErrors: n.InfraError, Blocked: n.Blocked, Running: n.Running, Pending: n.Pending}
}

// Snapshot builds a complete presentation snapshot. graph is the static
// presentation graph (BuildGraph); revision must increase monotonically.
func (c *Core) Snapshot(graph *snapshot.Graph, revision int64, now time.Time, finished bool) *snapshot.Snapshot {
	s := &snapshot.Snapshot{
		Schema:      snapshot.Schema,
		RunID:       c.Plan.RunID,
		Revision:    revision,
		GeneratedAt: now.UTC(),
		StartedAt:   c.Plan.CreatedAt,
		Finished:    finished,
		Result:      snapshot.ResultRunning,
		Metadata:    c.Plan.Metadata,
		Counts:      c.SnapshotCounts(),
		Graph:       graph,
		States:      make([]string, len(c.Targets)),
		Stages:      make([][3]string, len(c.Targets)),
		Details:     map[string]*snapshot.Detail{},
		Workers:     len(c.order),
	}
	if finished {
		f := now.UTC()
		s.FinishedAt = &f
		s.Result = snapshot.ResultFailure
		if c.Success() {
			s.Result = snapshot.ResultSuccess
		}
	}
	for i, t := range c.Targets {
		s.States[i] = uiState(t.State)
		if t.Executed {
			s.Stages[i] = [3]string{uiStage(t.Progress.Build), uiStage(t.Progress.Rebuild), uiStage(t.Progress.Publish)}
		}
		if !t.Executed && t.State != Error && t.State != Blocked {
			continue
		}
		d := &snapshot.Detail{
			Status:      t.State.String(),
			Infra:       t.State == Error,
			Reason:      t.Reason,
			Message:     t.Detail,
			BlockedBy:   t.BlockedBy,
			Worker:      t.Worker,
			WorkerArch:  t.WorkerArch,
			WorkerLabel: t.WorkerLabel,
			Manifest:    t.Manifest,
			Logs:        t.Logs,
			Timing:      t.Timing,
		}
		if t.State == Assigned || t.State == Running {
			d.JobURL = t.JobURL
		}
		s.Details[strconv.Itoa(i)] = d
	}
	return s
}

// TargetResult is the per-target entry of the complete run result.
type TargetResult struct {
	Key       string        `json:"key"`
	Arch      string        `json:"arch,omitempty"`
	Group     string        `json:"group"`
	Status    string        `json:"status"`
	Reason    string        `json:"reason,omitempty"`
	Message   string        `json:"message,omitempty"`
	BlockedBy string        `json:"blocked_by,omitempty"`
	Worker    string        `json:"worker,omitempty"`
	Manifest  string        `json:"manifest,omitempty"`
	Logs      protocol.Logs `json:"logs"`
}

// Result is the complete run result (a workflow artifact).
type Result struct {
	RunID    string         `json:"run_id"`
	Success  bool           `json:"success"`
	Counts   Counts         `json:"counts"`
	Targets  []TargetResult `json:"targets"`
	Warnings []string       `json:"warnings,omitempty"`
	Finished time.Time      `json:"finished_at"`
}

// CompactResult is the small provider output (aggregate counts and flag).
type CompactResult struct {
	Success bool   `json:"success"`
	Counts  Counts `json:"counts"`
}

// Result assembles the complete result.
func (c *Core) Result(now time.Time, warnings []string) Result {
	r := Result{RunID: c.Plan.RunID, Success: c.Success(), Counts: c.Counts(), Warnings: warnings, Finished: now.UTC()}
	for _, t := range c.Targets {
		r.Targets = append(r.Targets, TargetResult{
			Key: t.Plan.Key, Arch: t.Plan.Arch, Group: t.Plan.Group, Status: t.State.String(),
			Reason: t.Reason, Message: t.Detail, BlockedBy: t.BlockedBy, Worker: t.Worker,
			Manifest: t.Manifest, Logs: t.Logs,
		})
	}
	return r
}
