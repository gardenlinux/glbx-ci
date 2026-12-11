// Package protocol defines the JSON wire types shared by the rendezvous service,
// the scheduler and the workers.
package protocol

import (
	"fmt"
	"regexp"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/bloom"
)

// Lifecycle is the worker-record ownership state.
type Lifecycle string

const (
	Waiting   Lifecycle = "WAITING"
	Assigned  Lifecycle = "ASSIGNED"
	Running   Lifecycle = "RUNNING"
	Terminate Lifecycle = "TERMINATE"
)

// PhaseState is the state of one execution phase of an assignment.
type PhaseState string

const (
	PhaseNotStarted PhaseState = "NOT_STARTED"
	PhaseRunning    PhaseState = "RUNNING"
	PhaseSuccess    PhaseState = "SUCCESS"
	PhaseFailed     PhaseState = "FAILED"
	PhaseError      PhaseState = "ERROR"
)

// Terminal reports whether the phase has finished.
func (p PhaseState) Terminal() bool {
	return p == PhaseSuccess || p == PhaseFailed || p == PhaseError
}

// Outcome is the terminal result of an assignment.
type Outcome string

const (
	OutcomeSuccess Outcome = "SUCCESS" // built, reproduced, published
	OutcomeFailed  Outcome = "FAILED"  // ordinary build or reproducibility failure
	OutcomeError   Outcome = "ERROR"   // infrastructure error
)

// Progress holds the three phase states of an assignment.
type Progress struct {
	Build   PhaseState `json:"build"`
	Rebuild PhaseState `json:"rebuild"`
	Publish PhaseState `json:"publish"`
}

// FreshProgress is the progress of a new assignment.
func FreshProgress() Progress {
	return Progress{Build: PhaseNotStarted, Rebuild: PhaseNotStarted, Publish: PhaseNotStarted}
}

// LogRef is a direct OCI blob reference to a completed log.
type LogRef struct {
	Registry   string `json:"registry"`   // e.g. ghcr.io
	Repository string `json:"repository"` // e.g. gardenlinux/glbf-staging/objstore
	Digest     string `json:"digest"`     // sha256:<hex>
}

// Logs groups the completed log references of an attempt. A phase that never
// ran or whose log could not be published has no reference.
type Logs struct {
	Build   *LogRef `json:"build,omitempty"`
	Rebuild *LogRef `json:"rebuild,omitempty"`
}

// Timing records the wall-clock times of an attempt (as available).
type Timing struct {
	AssignedAt     *time.Time `json:"assigned_at,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	BuildStarted   *time.Time `json:"build_started,omitempty"`
	RebuildStarted *time.Time `json:"rebuild_started,omitempty"`
	PublishStarted *time.Time `json:"publish_started,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

// Assignment is one attempt to execute one target on one worker.
type Assignment struct {
	AssignmentID string   `json:"assignment_id"`
	TargetID     string   `json:"target_id"`
	Progress     Progress `json:"progress"`
	// Outcome is set only once the attempt is terminal.
	Outcome Outcome `json:"outcome,omitempty"`
	// Reason is a short human-readable failure reason, e.g. "publish failed".
	Reason string `json:"reason,omitempty"`
	// Detail is an optional longer diagnostic (e.g. the glbx error message).
	Detail string `json:"detail,omitempty"`
	// Manifest is the published output manifest digest on success.
	Manifest string `json:"manifest,omitempty"`
	Logs     Logs   `json:"logs"`
	Timing   Timing `json:"timing"`
}

// WorkerRecord is the complete replaceable worker record. Every write replaces
// it as a whole; Revision is assigned by the rendezvous service.
type WorkerRecord struct {
	WorkerID     string        `json:"worker_id"`
	Architecture string        `json:"architecture"`
	Label        string        `json:"label"`
	Lifecycle    Lifecycle     `json:"lifecycle"`
	Assignment   *Assignment   `json:"assignment,omitempty"`
	Filter       *bloom.Filter `json:"filter"`
	// Metadata carries optional provider execution metadata, e.g. "job_url".
	Metadata map[string]string `json:"metadata,omitempty"`
	Revision int64             `json:"revision"`
}

// Clone returns a deep copy of the record (the filter is shared: filters are
// immutable snapshots).
func (r WorkerRecord) Clone() WorkerRecord {
	c := r
	if r.Assignment != nil {
		a := *r.Assignment
		c.Assignment = &a
	}
	if r.Metadata != nil {
		c.Metadata = make(map[string]string, len(r.Metadata))
		for k, v := range r.Metadata {
			c.Metadata[k] = v
		}
	}
	return c
}

// Writer identifies who performs a replacement.
type Writer string

const (
	WriterWorker    Writer = "worker"
	WriterScheduler Writer = "scheduler"
)

// WorkerState is a worker record together with its liveness metadata, which is
// owned by rendezvous and outside the replaceable record.
type WorkerState struct {
	Record WorkerRecord `json:"record"`
	// Expired is sticky: an expired worker is never eligible again.
	Expired bool `json:"expired"`
	// LastSeen is the server-side time of the last heartbeat or write.
	LastSeen time.Time `json:"last_seen"`
	// Registered is the server-side registration time.
	Registered time.Time `json:"registered"`
}

// SessionState is the complete state of a session as fetched by the scheduler.
type SessionState struct {
	RunID         string        `json:"run_id"`
	CreatedAt     time.Time     `json:"created_at"`
	SchedulerSeen *time.Time    `json:"scheduler_seen,omitempty"`
	Workers       []WorkerState `json:"workers"`
	ServerTime    time.Time     `json:"server_time"`
}

// CreateSessionRequest creates an empty session.
type CreateSessionRequest struct {
	RunID    string            `json:"run_id"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ReplaceRequest atomically replaces one worker record.
type ReplaceRequest struct {
	Writer           Writer       `json:"writer"`
	ExpectedRevision int64        `json:"expected_revision"`
	Record           WorkerRecord `json:"record"`
}

// ReplaceResponse reports the new revision.
type ReplaceResponse struct {
	Revision int64 `json:"revision"`
}

// WorkerView is what a worker reads about itself.
type WorkerView struct {
	Record  WorkerRecord `json:"record"`
	Expired bool         `json:"expired"`
}

// ErrorResponse is the JSON body of a non-2xx response.
type ErrorResponse struct {
	Error string `json:"error"`
	// Code is a stable machine-readable error code.
	Code string `json:"code"`
}

// Error codes.
const (
	CodeNotFound       = "not_found"       // session or worker absent
	CodeSessionMissing = "session_missing" // session absent (deleted or never created)
	CodeConflict       = "conflict"        // stale revision or invalid lifecycle transition
	CodeExpired        = "expired"         // worker identity expired (sticky)
	CodeExists         = "exists"          // already registered / created
	CodeBadRequest     = "bad_request"
	CodeUnauthorized   = "unauthorized"
	CodeForbidden      = "forbidden"
)

// SSE event names.
const (
	EventReady   = "ready"   // subscription registered; fetch now
	EventChange  = "change"  // something relevant changed; fetch again
	EventDeleted = "deleted" // session deleted; no further events
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidID checks run, worker and assignment identifiers: 1-128 characters of
// [A-Za-z0-9._-], starting with an alphanumeric.
func ValidID(kind, s string) error {
	if !idPattern.MatchString(s) {
		return fmt.Errorf("invalid %s %q", kind, s)
	}
	return nil
}
