// Package sched implements the glbx-ci scheduler: graph execution state,
// readiness, transitive label affinity, worker-centric target selection,
// retirement, liveness/grace accounting and failure propagation. Core is pure
// and deterministic given its inputs; Loop (loop.go) connects it to rendezvous,
// glbx and the UI.
package sched

import (
	"fmt"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/bloom"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// State is the scheduler-owned logical target state.
type State int

const (
	Cached State = iota
	Pending
	Assigned
	Running
	Success
	Failed
	Blocked
	Error
)

var stateNames = [...]string{"CACHED", "PENDING", "ASSIGNED", "RUNNING", "SUCCESS", "FAILED", "BLOCKED", "ERROR"}

func (s State) String() string { return stateNames[s] }

// Terminal reports whether the state is final.
func (s State) Terminal() bool {
	return s == Cached || s == Success || s == Failed || s == Blocked || s == Error
}

// Satisfied reports whether dependents may consume the target.
func (s State) Satisfied() bool { return s == Cached || s == Success }

// Infrastructure-error reasons (short, human-readable; no taxonomy).
const (
	ReasonWorkerDied     = "worker died"
	ReasonNoWorker       = "no available worker"
	ReasonNoRunnerType   = "no runner type configured"
	ReasonSessionLost    = "session lost"
	ReasonCancelled      = "run cancelled"
	ReasonAssignmentLost = "assignment lost"
	ReasonInputs         = "inputs unresolvable"
)

// Input resolution retries. Resolving a ready target's inputs can fail
// transiently: a dependency's map entry published moments ago may not be
// visible on the registry yet. Such a target waits and is retried with
// backoff (first after Config.InputRetryBase, doubling up to 6 times that)
// until Config.InputRetryTimeout has passed since its first failure; only
// then it becomes an infrastructure error.
const (
	// DefaultInputRetryBase is the default Config.InputRetryBase.
	DefaultInputRetryBase = 10 * time.Second
	// DefaultInputRetryTimeout is the default Config.InputRetryTimeout.
	DefaultInputRetryTimeout = 5 * time.Minute
)

type inputsState int

const (
	inputsNone inputsState = iota
	inputsPending
	inputsWaiting // resolution failed; retried at inputsRetryAt
	inputsDone
)

// Target is the scheduler's view of one plan target.
type Target struct {
	Index int
	Plan  *plan.Target
	State State

	rdeps       []int
	unsatisfied int
	// Affinity holds the propagated labels.
	Affinity map[string]bool

	inputs      []bloom.Digest
	inputsState inputsState
	// Input resolution retry state (see DefaultInputRetryBase).
	inputsFailures  int
	inputsFirstFail time.Time
	inputsRetryAt   time.Time
	graceStart      time.Time

	// Execution attribution of the (single) attempt.
	Worker       string
	WorkerArch   string
	WorkerLabel  string
	AssignmentID string
	Progress     protocol.Progress
	Executed     bool // an assignment was dispatched
	Reason       string
	Detail       string
	BlockedBy    string
	Logs         protocol.Logs
	Manifest     string
	JobURL       string
	Timing       protocol.Timing

	committedRev int64
}

// Ready reports whether the target can be scheduled now (inputs aside).
func (t *Target) Ready() bool { return t.State == Pending && t.unsatisfied == 0 }

// Config holds scheduling policy parameters.
type Config struct {
	// WorkerGrace is the no-compatible-worker provisioning grace period.
	WorkerGrace time.Duration
	// InputRetryTimeout bounds how long a ready target whose inputs cannot
	// be resolved keeps being retried before it becomes an infrastructure
	// error (default DefaultInputRetryTimeout).
	InputRetryTimeout time.Duration
	// InputRetryBase is the first retry delay (default
	// DefaultInputRetryBase); it doubles per failure up to 6x.
	InputRetryBase time.Duration
}

// Core is the scheduling state machine.
type Core struct {
	cfg     Config
	Plan    *plan.Plan
	Targets []*Target
	byKey   map[string]int

	// assignments maps every assignment ID we issued to its target.
	assignments map[string]int
	// consumed holds assignment IDs whose terminal result was applied.
	consumed map[string]bool
	// workers is the last reconciled view of each worker, keyed by ID.
	workers map[string]*workerView
	// order is the worker iteration order (registration order).
	order []string
	seq   int

	// Changed is set whenever anything visible changes (for UI snapshots).
	Changed bool
	// newlyReady collects targets that became ready since the last call to
	// TakeNewlyReady.
	newlyReady []int
}

type workerView struct {
	state protocol.WorkerState
	// retired: we wrote TERMINATE.
	retired bool
}

func (w *workerView) live() bool {
	return !w.state.Expired && !w.retired && w.state.Record.Lifecycle != protocol.Terminate
}

// NewCore initializes the graph, affinities and initial states.
func NewCore(p *plan.Plan, cfg Config) *Core {
	c := &Core{
		cfg:         cfg,
		Plan:        p,
		byKey:       make(map[string]int, len(p.Targets)),
		assignments: make(map[string]int),
		consumed:    make(map[string]bool),
		workers:     make(map[string]*workerView),
	}
	c.Targets = make([]*Target, len(p.Targets))
	for i := range p.Targets {
		pt := &p.Targets[i]
		t := &Target{Index: i, Plan: pt, State: Pending, Affinity: map[string]bool{}, Progress: protocol.FreshProgress()}
		if pt.Cached {
			t.State = Cached
		}
		c.Targets[i] = t
		c.byKey[pt.Key] = i
	}
	for i, pt := range p.Targets {
		for _, d := range pt.Deps {
			c.Targets[d].rdeps = append(c.Targets[d].rdeps, i)
			if !c.Targets[d].State.Satisfied() {
				c.Targets[i].unsatisfied++
			}
		}
	}
	c.computeAffinity()
	// Targets no runner type can execute fail up front.
	for _, t := range c.Targets {
		if t.State == Pending && t.Plan.Unschedulable {
			c.fail(t, Error, ReasonNoRunnerType, "")
		}
	}
	for _, t := range c.Targets {
		if t.Ready() {
			c.newlyReady = append(c.newlyReady, t.Index)
		}
	}
	c.Changed = true
	return c
}

// computeAffinity propagates each outstanding target's hard label to its
// transitive residual prerequisites, once.
func (c *Core) computeAffinity() {
	order, err := plan.TopoOrder(c.Plan.Targets)
	if err != nil {
		return
	}
	// Reverse topological order: dependents before dependencies, so labels
	// flow from a target to its prerequisites.
	for k := len(order) - 1; k >= 0; k-- {
		t := c.Targets[order[k]]
		if t.State == Cached {
			continue
		}
		var labels []string
		if t.Plan.Label != "" {
			labels = append(labels, t.Plan.Label)
		}
		for l := range t.Affinity {
			labels = append(labels, l)
		}
		for _, d := range t.Plan.Deps {
			dt := c.Targets[d]
			if dt.State == Cached {
				continue
			}
			for _, l := range labels {
				dt.Affinity[l] = true
			}
		}
	}
}

// Target returns the target with key, or nil.
func (c *Core) Target(key string) *Target {
	if i, ok := c.byKey[key]; ok {
		return c.Targets[i]
	}
	return nil
}

// TakeNewlyReady returns and clears the targets that became ready.
func (c *Core) TakeNewlyReady() []int {
	r := c.newlyReady
	c.newlyReady = nil
	return r
}

// NeedsInputs reports whether target i is ready and awaiting resolution.
func (c *Core) NeedsInputs(i int) bool {
	t := c.Targets[i]
	return t.Ready() && t.inputsState == inputsNone
}

// MarkResolving records that resolution of target i was started.
func (c *Core) MarkResolving(i int) { c.Targets[i].inputsState = inputsPending }

// SetInputs records the result of resolving target i's exact input set at
// time now. A failed resolution puts the target on the wait list: it stays
// Pending (it still counts as outstanding work, so the run cannot complete
// and compatible workers are not retired) and is resolved again from
// DueInputRetries. Only when resolution keeps failing for InputRetryTimeout
// does the target become an infrastructure error. It reports whether the
// target was put on the wait list and when it is retried.
func (c *Core) SetInputs(i int, hexes []string, err error, now time.Time) (retryAt time.Time, waiting bool) {
	t := c.Targets[i]
	if !t.Ready() {
		return time.Time{}, false
	}
	if err == nil {
		ds := make([]bloom.Digest, 0, len(hexes))
		for _, h := range hexes {
			d, perr := bloom.ParseDigest(h)
			if perr != nil {
				err = perr
				break
			}
			ds = append(ds, d)
		}
		if err == nil {
			t.inputs = ds
			t.inputsState = inputsDone
			t.inputsFailures, t.inputsFirstFail, t.inputsRetryAt = 0, time.Time{}, time.Time{}
			return time.Time{}, false
		}
	}
	timeout := c.cfg.InputRetryTimeout
	if timeout <= 0 {
		timeout = DefaultInputRetryTimeout
	}
	if t.inputsFirstFail.IsZero() {
		t.inputsFirstFail = now
	}
	giveUp := t.inputsFirstFail.Add(timeout)
	if !now.Before(giveUp) {
		c.fail(t, Error, ReasonInputs, fmt.Sprintf("still unresolvable after %v (%d attempts): %v", timeout, t.inputsFailures+1, err))
		return time.Time{}, false
	}
	t.inputsFailures++
	base := c.cfg.InputRetryBase
	if base <= 0 {
		base = DefaultInputRetryBase
	}
	backoff := min(base<<min(t.inputsFailures-1, 8), 6*base)
	t.inputsRetryAt = now.Add(backoff)
	if t.inputsRetryAt.After(giveUp) {
		// The last attempt happens exactly at the deadline.
		t.inputsRetryAt = giveUp
	}
	t.inputsState = inputsWaiting
	return t.inputsRetryAt, true
}

// DueInputRetries returns the waiting targets whose retry time has come and
// marks them as resolving again; the caller must resolve them.
func (c *Core) DueInputRetries(now time.Time) []int {
	var due []int
	for _, t := range c.Targets {
		if t.inputsState == inputsWaiting && t.Ready() && !now.Before(t.inputsRetryAt) {
			t.inputsState = inputsPending
			due = append(due, t.Index)
		}
	}
	return due
}

// NextInputRetry returns the earliest retry time of the wait list, or zero.
// The loop wakes up for it independently of any other event, so a waiting
// target is retried even when nothing else is happening (e.g. it is the last
// target of the run).
func (c *Core) NextInputRetry() time.Time {
	var next time.Time
	for _, t := range c.Targets {
		if t.inputsState == inputsWaiting && t.Ready() && (next.IsZero() || t.inputsRetryAt.Before(next)) {
			next = t.inputsRetryAt
		}
	}
	return next
}

// fail makes t terminal with state s and blocks its unsatisfiable dependents.
func (c *Core) fail(t *Target, s State, reason, detail string) {
	t.State = s
	t.Reason = reason
	if detail != "" {
		t.Detail = detail
	}
	c.Changed = true
	c.block(t)
}

func (c *Core) block(t *Target) {
	stack := []*Target{t}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, r := range cur.rdeps {
			rt := c.Targets[r]
			if rt.State != Pending {
				continue
			}
			rt.State = Blocked
			rt.BlockedBy = t.Plan.Key
			if cur != t {
				rt.BlockedBy = cur.Plan.Key
			}
			c.Changed = true
			stack = append(stack, rt)
		}
	}
}

func (c *Core) succeed(t *Target) {
	t.State = Success
	t.Reason = ""
	c.Changed = true
	for _, r := range t.rdeps {
		rt := c.Targets[r]
		rt.unsatisfied--
		if rt.Ready() {
			c.newlyReady = append(c.newlyReady, r)
		}
	}
}

// Reconcile consumes a complete session fetch: worker registrations, progress,
// terminal results and expirations.
func (c *Core) Reconcile(st protocol.SessionState) {
	for _, ws := range st.Workers {
		id := ws.Record.WorkerID
		wv, ok := c.workers[id]
		if !ok {
			wv = &workerView{}
			c.workers[id] = wv
			c.order = append(c.order, id)
			c.Changed = true
		}
		if ws.Record.Revision < wv.state.Record.Revision {
			// A fetch that raced with one of our own writes: keep the newer
			// record we already know, but take the liveness information.
			wv.state.Expired = ws.Expired
			wv.state.LastSeen = ws.LastSeen
			continue
		}
		wv.state = ws
		rec := ws.Record
		if rec.Lifecycle == protocol.Terminate {
			wv.retired = true
		}
		a := rec.Assignment
		if a == nil {
			continue
		}
		ti, ours := c.assignments[a.AssignmentID]
		if !ours {
			continue
		}
		t := c.Targets[ti]
		if t.AssignmentID != a.AssignmentID || t.State.Terminal() {
			continue
		}
		switch {
		case rec.Lifecycle == protocol.Waiting && a.Outcome != "" && !c.consumed[a.AssignmentID]:
			c.consumed[a.AssignmentID] = true
			c.applyProgress(t, rec)
			switch a.Outcome {
			case protocol.OutcomeSuccess:
				c.succeed(t)
			case protocol.OutcomeFailed:
				c.fail(t, Failed, a.Reason, a.Detail)
			default:
				c.fail(t, Error, nonEmpty(a.Reason, "infrastructure error"), a.Detail)
			}
			t.JobURL = "" // only while underway
		case rec.Lifecycle == protocol.Running:
			if t.State != Running {
				t.State = Running
				c.Changed = true
			}
			c.applyProgress(t, rec)
		}
	}
	// Unfinished assignments whose worker expired, or whose worker record
	// moved on past our committed assignment without reporting it, are lost.
	for _, t := range c.Targets {
		if t.State != Assigned && t.State != Running {
			continue
		}
		wv := c.workers[t.Worker]
		if wv == nil || t.committedRev == 0 {
			continue
		}
		rec := wv.state.Record
		switch {
		case wv.state.Expired:
			c.fail(t, Error, ReasonWorkerDied, fmt.Sprintf("worker %s stopped sending heartbeats", t.Worker))
			t.JobURL = ""
		case rec.Revision > t.committedRev && (rec.Assignment == nil || rec.Assignment.AssignmentID != t.AssignmentID):
			c.fail(t, Error, ReasonAssignmentLost, fmt.Sprintf("worker %s no longer holds assignment %s", t.Worker, t.AssignmentID))
			t.JobURL = ""
		}
	}
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (c *Core) applyProgress(t *Target, rec protocol.WorkerRecord) {
	a := rec.Assignment
	if t.Progress != a.Progress {
		t.Progress = a.Progress
		c.Changed = true
	}
	t.Logs = a.Logs
	t.Manifest = a.Manifest
	assigned := t.Timing.AssignedAt
	t.Timing = a.Timing
	if t.Timing.AssignedAt == nil {
		t.Timing.AssignedAt = assigned
	}
	if url := rec.Metadata["job_url"]; url != "" && t.JobURL != url {
		t.JobURL = url
		c.Changed = true
	}
}

// CheckGrace evaluates the no-compatible-worker grace period of every ready,
// unassigned target and fails targets whose period expired. It returns the
// earliest pending deadline (zero if none).
func (c *Core) CheckGrace(now time.Time) time.Time {
	var next time.Time
	for _, t := range c.Targets {
		if !t.Ready() {
			continue
		}
		compatible := false
		for _, id := range c.order {
			wv := c.workers[id]
			if wv.live() && plan.Eligible(t.Plan, wv.state.Record.Architecture, wv.state.Record.Label) {
				compatible = true
				break
			}
		}
		if compatible {
			if !t.graceStart.IsZero() {
				t.graceStart = time.Time{}
			}
			continue
		}
		if t.graceStart.IsZero() {
			t.graceStart = now
		}
		deadline := t.graceStart.Add(c.cfg.WorkerGrace)
		if !now.Before(deadline) {
			c.fail(t, Error, ReasonNoWorker, fmt.Sprintf("no live worker for arch %q label %q arrived within %v", t.Plan.Arch, t.Plan.Label, c.cfg.WorkerGrace))
			continue
		}
		if next.IsZero() || deadline.Before(next) {
			next = deadline
		}
	}
	return next
}

// Action is a dispatch decision for one waiting worker.
type Action struct {
	WorkerID string
	// Target >= 0 assigns that target; Target < 0 terminates the worker.
	Target       int
	AssignmentID string
	// Expected is the worker record revision the write must replace.
	Expected int64
	Record   protocol.WorkerRecord
}

// Idle reports whether a worker record is waiting with nothing left for the
// scheduler to consume.
func (c *Core) idle(wv *workerView) bool {
	rec := wv.state.Record
	if rec.Lifecycle != protocol.Waiting || !wv.live() {
		return false
	}
	if rec.Assignment != nil {
		id := rec.Assignment.AssignmentID
		if _, ours := c.assignments[id]; ours && !c.consumed[id] {
			// A result we have not consumed yet (cannot normally happen:
			// Reconcile consumes before Decide). Do not overwrite it.
			return false
		}
	}
	return true
}

// Decide selects, for every live waiting worker in registration order, either
// its best ready target or termination, reserving targets as it goes. The
// caller must perform the writes and report failures via Undo.
func (c *Core) Decide(now time.Time) []Action {
	// Outstanding unassigned nonterminal work per (arch, label) class, for
	// the retirement policy.
	type class struct{ arch, label string }
	outstanding := map[class]int{}
	var neutral = map[string]int{} // arch-neutral targets by label
	for _, t := range c.Targets {
		if t.State != Pending {
			continue
		}
		if t.Plan.Arch == "" {
			neutral[t.Plan.Label]++
		} else {
			outstanding[class{t.Plan.Arch, t.Plan.Label}]++
		}
	}
	var candidates []*Target
	for _, t := range c.Targets {
		if t.Ready() && t.inputsState == inputsDone {
			candidates = append(candidates, t)
		}
	}
	var actions []Action
	for _, id := range c.order {
		wv := c.workers[id]
		if !c.idle(wv) {
			continue
		}
		rec := wv.state.Record
		if outstanding[class{rec.Architecture, rec.Label}]+neutral[rec.Label] == 0 {
			next := rec.Clone()
			next.Lifecycle = protocol.Terminate
			next.Filter = nil
			wv.retired = true
			c.Changed = true
			actions = append(actions, Action{WorkerID: id, Target: -1, Expected: rec.Revision, Record: next})
			continue
		}
		best := -1
		for k, t := range candidates {
			if t.State != Pending || !plan.Eligible(t.Plan, rec.Architecture, rec.Label) {
				continue
			}
			if best < 0 || better(t, candidates[best], rec, wv.state.Record.Filter) {
				best = k
			}
		}
		if best < 0 {
			continue
		}
		t := candidates[best]
		c.seq++
		aid := fmt.Sprintf("a%d-%d", t.Index, c.seq)
		nowCopy := now
		next := rec.Clone()
		next.Lifecycle = protocol.Assigned
		next.Filter = nil
		next.Assignment = &protocol.Assignment{
			AssignmentID: aid,
			TargetID:     t.Plan.Key,
			Progress:     protocol.FreshProgress(),
			Timing:       protocol.Timing{AssignedAt: &nowCopy},
		}
		// Reserve.
		t.State = Assigned
		t.AssignmentID = aid
		t.Worker = id
		t.WorkerArch = rec.Architecture
		t.WorkerLabel = rec.Label
		t.Executed = true
		t.Progress = protocol.FreshProgress()
		t.Timing = protocol.Timing{AssignedAt: &nowCopy}
		t.JobURL = rec.Metadata["job_url"]
		c.assignments[aid] = t.Index
		c.Changed = true
		cls := class{t.Plan.Arch, t.Plan.Label}
		if t.Plan.Arch == "" {
			neutral[t.Plan.Label]--
		} else {
			outstanding[cls]--
		}
		actions = append(actions, Action{WorkerID: id, Target: t.Index, AssignmentID: aid, Expected: rec.Revision, Record: next})
	}
	return actions
}

// Committed records that an action's write succeeded with the new revision.
func (c *Core) Committed(a Action, revision int64) {
	wv := c.workers[a.WorkerID]
	if wv == nil {
		return
	}
	rec := a.Record.Clone()
	rec.Filter = wv.state.Record.Filter
	rec.Revision = revision
	wv.state.Record = rec
	if a.Target >= 0 {
		if t := c.Targets[a.Target]; t.AssignmentID == a.AssignmentID {
			t.committedRev = revision
		}
	}
}

// Undo releases the reservation of a failed write.
func (c *Core) Undo(a Action) {
	if a.Target < 0 {
		if wv := c.workers[a.WorkerID]; wv != nil {
			wv.retired = false
		}
		return
	}
	t := c.Targets[a.Target]
	if t.AssignmentID != a.AssignmentID || t.State != Assigned {
		return
	}
	delete(c.assignments, a.AssignmentID)
	t.State = Pending
	t.AssignmentID = ""
	t.Worker, t.WorkerArch, t.WorkerLabel, t.JobURL = "", "", "", ""
	t.Executed = false
	t.Timing = protocol.Timing{}
	c.Changed = true
}

// better implements the strictly lexicographic target priority.
func better(cand, inc *Target, w protocol.WorkerRecord, f *bloom.Filter) bool {
	if a, b := labelRank(cand, w), labelRank(inc, w); a != b {
		return a > b
	}
	if a, b := affinityRank(cand, w), affinityRank(inc, w); a != b {
		return a > b
	}
	return f.Missing(cand.inputs) < f.Missing(inc.inputs)
}

func labelRank(t *Target, w protocol.WorkerRecord) int {
	if t.Plan.Label != "" && t.Plan.Label == w.Label {
		return 2
	}
	if t.Plan.Label == "" {
		return 1
	}
	return 0 // mismatch: excluded by eligibility anyway
}

func affinityRank(t *Target, w protocol.WorkerRecord) int {
	if len(t.Affinity) == 0 {
		return 1
	}
	if t.Affinity[w.Label] {
		return 2
	}
	return 0
}

// Terminal reports whether every target is terminal and no assignment is
// outstanding.
func (c *Core) Terminal() bool {
	for _, t := range c.Targets {
		if !t.State.Terminal() {
			return false
		}
	}
	return true
}

// AbortUnfinished makes every nonterminal target an infrastructure error.
func (c *Core) AbortUnfinished(reason string) {
	for _, t := range c.Targets {
		if !t.State.Terminal() {
			t.State = Error
			t.Reason = reason
			t.JobURL = ""
			c.Changed = true
		}
	}
}

// WaitingWorkers returns live waiting worker records (for final termination).
func (c *Core) WaitingWorkers() []protocol.WorkerRecord {
	var out []protocol.WorkerRecord
	for _, id := range c.order {
		wv := c.workers[id]
		if wv.live() && wv.state.Record.Lifecycle == protocol.Waiting {
			out = append(out, wv.state.Record)
		}
	}
	return out
}

// Counts is the aggregate result.
type Counts struct {
	Total      int `json:"total"`
	Cached     int `json:"cached"`
	Successful int `json:"successful"`
	Failed     int `json:"failed"`
	Blocked    int `json:"blocked"`
	InfraError int `json:"infrastructure_errors"`
	Pending    int `json:"pending"`
	Running    int `json:"running"`
}

// Counts computes the aggregate.
func (c *Core) Counts() Counts {
	n := Counts{Total: len(c.Targets)}
	for _, t := range c.Targets {
		switch t.State {
		case Cached:
			n.Cached++
		case Success:
			n.Successful++
		case Failed:
			n.Failed++
		case Blocked:
			n.Blocked++
		case Error:
			n.InfraError++
		case Pending:
			n.Pending++
		case Assigned, Running:
			n.Running++
		}
	}
	return n
}

// Workers returns the known worker IDs in registration order.
func (c *Core) Workers() []string {
	return append([]string(nil), c.order...)
}
