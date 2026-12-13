package sched

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/bloom"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// fixture is a tiny in-memory rendezvous: worker records keyed by ID.
type fixture struct {
	t       *testing.T
	core    *Core
	workers map[string]*protocol.WorkerState
	order   []string
	now     time.Time
}

func newFixture(t *testing.T, targets []plan.Target) *fixture {
	p := &plan.Plan{Version: plan.Version, RunID: "r", Arches: []string{"amd64", "arm64"}, Targets: targets}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, core: NewCore(p, Config{WorkerGrace: time.Minute}), workers: map[string]*protocol.WorkerState{},
		now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (f *fixture) register(id, arch, label string, filter *bloom.Filter) {
	f.workers[id] = &protocol.WorkerState{Record: protocol.WorkerRecord{
		WorkerID: id, Architecture: arch, Label: label, Lifecycle: protocol.Waiting, Filter: filter, Revision: 1}}
	f.order = append(f.order, id)
}

func (f *fixture) state() protocol.SessionState {
	var st protocol.SessionState
	for _, id := range f.order {
		w := *f.workers[id]
		w.Record = w.Record.Clone()
		st.Workers = append(st.Workers, w)
	}
	return st
}

// resolveAll answers every pending input resolution with inputs(key).
func (f *fixture) resolveAll(inputs func(key string) []string) {
	for _, i := range f.core.TakeNewlyReady() {
		if f.core.NeedsInputs(i) {
			f.core.MarkResolving(i)
			var in []string
			if inputs != nil {
				in = inputs(f.core.Targets[i].Plan.Key)
			}
			f.core.SetInputs(i, in, nil, f.now)
		}
	}
}

// step runs one scheduling round and applies the writes; it returns
// worker->target key ("" means TERMINATE).
func (f *fixture) step(inputs func(string) []string) map[string]string {
	f.core.Reconcile(f.state())
	f.resolveAll(inputs)
	f.core.CheckGrace(f.now)
	out := map[string]string{}
	for _, a := range f.core.Decide(f.now) {
		w := f.workers[a.WorkerID]
		if w.Record.Revision != a.Expected {
			f.t.Fatalf("stale expected revision")
		}
		rec := a.Record.Clone()
		rec.Filter = w.Record.Filter
		rec.Revision = w.Record.Revision + 1
		w.Record = rec
		f.core.Committed(a, rec.Revision)
		if a.Target < 0 {
			out[a.WorkerID] = ""
		} else {
			out[a.WorkerID] = f.core.Targets[a.Target].Plan.Key
		}
	}
	return out
}

// finish makes worker id report outcome for its current assignment.
func (f *fixture) finish(id string, o protocol.Outcome) {
	w := f.workers[id]
	a := *w.Record.Assignment
	a.Outcome = o
	switch o {
	case protocol.OutcomeSuccess:
		a.Progress = protocol.Progress{Build: protocol.PhaseSuccess, Rebuild: protocol.PhaseSuccess, Publish: protocol.PhaseSuccess}
	case protocol.OutcomeFailed:
		a.Progress.Build = protocol.PhaseFailed
		a.Reason = "build failed"
	default:
		a.Progress.Build = protocol.PhaseError
		a.Reason = "glbx crashed"
	}
	w.Record.Assignment = &a
	w.Record.Lifecycle = protocol.Waiting
	w.Record.Revision++
}

func (f *fixture) run(id string) {
	w := f.workers[id]
	a := *w.Record.Assignment
	a.Progress.Build = protocol.PhaseRunning
	w.Record.Assignment = &a
	w.Record.Lifecycle = protocol.Running
	w.Record.Revision++
}

func tgt(key, arch, label string, deps ...int) plan.Target {
	return plan.Target{Key: key, Name: key, Group: key, Type: "t", Arch: arch, Label: label, Deps: deps}
}

func (f *fixture) state_(key string) State { return f.core.Target(key).State }

func TestLinearChainAndRetirement(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", ""), tgt("b", "amd64", "", 0), tgt("c", "amd64", "", 1)})
	f.register("w1", "amd64", "", nil)
	f.register("w2", "amd64", "", nil)
	got := f.step(nil)
	if got["w1"] != "a" || len(got) != 1 {
		t.Fatalf("round1 %v", got)
	}
	f.run("w1")
	if got := f.step(nil); len(got) != 0 {
		t.Fatalf("w2 must idle while b,c outstanding: %v", got)
	}
	if f.state_("a") != Running {
		t.Fatal("a should be running")
	}
	f.finish("w1", protocol.OutcomeSuccess)
	got = f.step(nil)
	// b is assigned to w1 (first in registration order); c still outstanding
	// keeps w2 alive.
	if got["w1"] != "b" || len(got) != 1 {
		t.Fatalf("round3 %v", got)
	}
	f.finish("w1", protocol.OutcomeSuccess)
	got = f.step(nil)
	if got["w1"] != "c" || got["w2"] != "" || len(got) != 2 {
		t.Fatalf("round4 (c assigned, w2 retired) %v", got)
	}
	f.finish("w1", protocol.OutcomeSuccess)
	got = f.step(nil)
	if v, ok := got["w1"]; !ok || v != "" {
		t.Fatalf("w1 should retire: %v", got)
	}
	if !f.core.Terminal() {
		t.Fatal("not terminal")
	}
	if c := f.core.Counts(); c.Successful != 3 {
		t.Fatalf("counts %+v", c)
	}
}

func TestFailureBlocksTransitively(t *testing.T) {
	f := newFixture(t, []plan.Target{
		tgt("a", "amd64", ""), tgt("b", "amd64", "", 0), tgt("c", "amd64", "", 1), tgt("d", "amd64", ""),
	})
	f.register("w1", "amd64", "", nil)
	f.step(nil)
	f.finish("w1", protocol.OutcomeFailed)
	got := f.step(nil)
	if f.state_("a") != Failed || f.state_("b") != Blocked || f.state_("c") != Blocked {
		t.Fatalf("states %v %v %v", f.state_("a"), f.state_("b"), f.state_("c"))
	}
	if f.core.Target("c").BlockedBy != "b" || f.core.Target("b").BlockedBy != "a" {
		t.Fatalf("blocked by %q %q", f.core.Target("b").BlockedBy, f.core.Target("c").BlockedBy)
	}
	if got["w1"] != "d" {
		t.Fatalf("independent work continues: %v", got)
	}
	if f.core.Target("a").Reason != "build failed" {
		t.Fatal("reason not kept")
	}
	// A stale replay of the same result must not be consumed twice.
	f.core.Reconcile(f.state())
	if f.state_("d") != Assigned {
		t.Fatal("d disturbed")
	}
}

func TestCachedDependenciesAndInfraError(t *testing.T) {
	a := tgt("a", "amd64", "")
	a.Cached = true
	f := newFixture(t, []plan.Target{a, tgt("b", "amd64", "", 0), tgt("c", "amd64", "", 1)})
	f.register("w1", "amd64", "", nil)
	if got := f.step(nil); got["w1"] != "b" {
		t.Fatalf("b ready immediately: %v", got)
	}
	f.finish("w1", protocol.OutcomeError)
	f.step(nil)
	if f.state_("b") != Error || f.state_("c") != Blocked || f.state_("a") != Cached {
		t.Fatal("states")
	}
}

func TestLabelPriorityAffinityLocality(t *testing.T) {
	d := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	filter := bloom.New()
	for _, s := range []string{"x1", "x2", "x3"} {
		dg, _ := bloom.ParseDigest(d(s))
		filter.Add(dg)
	}
	// 0 plain-local (all inputs cached), 1 plain-remote, 2 large-required,
	// 3 prerequisite of a large target (affinity large), 4 = large consumer.
	f := newFixture(t, []plan.Target{
		tgt("plain-local", "amd64", ""),
		tgt("plain-remote", "amd64", ""),
		tgt("kernel", "amd64", "large"),
		tgt("kprereq", "amd64", ""),
		tgt("kmod", "amd64", "large", 3),
	})
	inputs := func(key string) []string {
		if key == "plain-local" {
			return []string{d("x1"), d("x2"), d("x3")}
		}
		return []string{d("y1"), d("y2")}
	}
	if !f.core.Target("kprereq").Affinity["large"] || len(f.core.Target("kernel").Affinity) != 0 {
		t.Fatal("affinity propagation")
	}
	f.register("big", "amd64", "large", filter)
	f.register("small", "amd64", "", filter)
	got := f.step(inputs)
	// Large worker: matching hard label beats everything.
	if got["big"] != "kernel" {
		t.Fatalf("big got %v", got)
	}
	// Default worker: kprereq has affinity "large" (nonempty, not containing
	// ""), so no-affinity targets win; locality picks plain-local.
	if got["small"] != "plain-local" {
		t.Fatalf("small got %v", got)
	}
	f.finish("big", protocol.OutcomeSuccess)
	f.finish("small", protocol.OutcomeSuccess)
	got = f.step(inputs)
	// big: no more matching-label ready targets; affinity prefers kprereq.
	if got["big"] != "kprereq" || got["small"] != "plain-remote" {
		t.Fatalf("round2 %v", got)
	}
}

func TestSpecializedRetirementIgnoresUnlabeledWork(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", ""), tgt("b", "amd64", "", 0)})
	f.register("big", "amd64", "large", nil)
	got := f.step(nil)
	if v, ok := got["big"]; !ok || v != "" {
		t.Fatalf("specialized worker without mandatory work must retire: %v", got)
	}
	// Retired workers no longer count for grace: a and its successor need a
	// default worker within the grace period.
	f.step(nil) // grace starts now (big was live during the first check)
	f.now = f.now.Add(59 * time.Second)
	f.step(nil)
	if f.state_("a") != Pending {
		t.Fatal("grace expired early")
	}
	f.now = f.now.Add(time.Second)
	f.step(nil)
	if f.state_("a") != Error || f.core.Target("a").Reason != ReasonNoWorker || f.state_("b") != Blocked {
		t.Fatalf("grace: %v %q %v", f.state_("a"), f.core.Target("a").Reason, f.state_("b"))
	}
}

func TestArchitectureNeutralAndGraceCleared(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("neutral", "", ""), tgt("arm", "arm64", "")})
	next := func() time.Time { f.core.Reconcile(f.state()); f.resolveAll(nil); return f.core.CheckGrace(f.now) }
	if dl := next(); !dl.Equal(f.now.Add(time.Minute)) {
		t.Fatalf("deadline %v", dl)
	}
	f.now = f.now.Add(30 * time.Second)
	f.register("x86", "amd64", "", nil)
	got := f.step(nil)
	if got["x86"] != "neutral" {
		t.Fatalf("neutral on amd64: %v", got)
	}
	// arm still waits; deadline unchanged (started at t0).
	f.now = f.now.Add(29 * time.Second)
	if dl := next(); dl.IsZero() {
		t.Fatal("arm grace should be pending")
	}
	f.register("arm1", "arm64", "", nil)
	got = f.step(nil)
	if got["arm1"] != "arm" {
		t.Fatalf("arm %v", got)
	}
	f.now = f.now.Add(time.Hour)
	f.step(nil)
	if f.state_("arm") != Assigned {
		t.Fatal("busy compatible worker must not trigger grace")
	}
}

func TestWorkerDiedAndLateResult(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", ""), tgt("b", "amd64", "", 0), tgt("c", "amd64", "")})
	f.register("w1", "amd64", "", nil)
	f.step(nil)
	f.run("w1")
	f.step(nil)
	f.workers["w1"].Expired = true
	f.step(nil)
	ta := f.core.Target("a")
	if ta.State != Error || ta.Reason != ReasonWorkerDied || f.state_("b") != Blocked {
		t.Fatalf("worker died: %v %q", ta.State, ta.Reason)
	}
	// A late success from the dead worker cannot reopen the target.
	f.finish("w1", protocol.OutcomeSuccess)
	f.step(nil)
	if ta.State != Error {
		t.Fatal("late result reopened target")
	}
	// c needs a worker: w1 expired, so grace applies.
	f.now = f.now.Add(2 * time.Minute)
	f.step(nil)
	if f.state_("c") != Error {
		t.Fatal("c should time out")
	}
	if !f.core.Terminal() {
		t.Fatal("terminal")
	}
}

func TestResultCommittedBeforeExpirationIsConsumed(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", "")})
	f.register("w1", "amd64", "", nil)
	f.step(nil)
	f.finish("w1", protocol.OutcomeSuccess)
	f.workers["w1"].Expired = true
	f.step(nil)
	if f.state_("a") != Success {
		t.Fatalf("got %v", f.state_("a"))
	}
}

func TestUndoAndStaleFetch(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", "")})
	f.register("w1", "amd64", "", nil)
	f.core.Reconcile(f.state())
	f.resolveAll(nil)
	acts := f.core.Decide(f.now)
	if len(acts) != 1 || f.state_("a") != Assigned {
		t.Fatal("assign")
	}
	f.core.Undo(acts[0])
	if f.state_("a") != Pending || f.core.Target("a").Executed {
		t.Fatal("undo")
	}
	// Re-decide, commit, then reconcile a stale (pre-write) fetch: the core
	// must not reassign the worker.
	acts = f.core.Decide(f.now)
	if len(acts) != 1 {
		t.Fatal("re-decide")
	}
	f.core.Committed(acts[0], 2)
	f.core.Reconcile(f.state()) // still revision 1, WAITING
	if again := f.core.Decide(f.now); len(again) != 0 {
		t.Fatalf("stale fetch caused reassignment: %+v", again)
	}
	if f.state_("a") != Assigned {
		t.Fatal("assignment lost on stale fetch")
	}
}

func TestAssignmentLost(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", ""), tgt("b", "amd64", "")})
	f.register("w1", "amd64", "", nil)
	f.step(nil)
	// Worker record moves on without reporting our assignment.
	w := f.workers["w1"]
	w.Record.Assignment = nil
	w.Record.Lifecycle = protocol.Waiting
	w.Record.Revision++
	f.step(nil)
	if f.state_("a") != Error || f.core.Target("a").Reason != ReasonAssignmentLost {
		t.Fatalf("got %v %q", f.state_("a"), f.core.Target("a").Reason)
	}
}

// A target whose inputs cannot be resolved waits and is retried with
// backoff, independently of other events; a later success schedules it
// normally.
func TestInputsRetrySucceeds(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", ""), tgt("b", "amd64", "", 0)})
	f.register("w1", "amd64", "", nil)
	f.core.Reconcile(f.state())
	start := f.now
	for _, i := range f.core.TakeNewlyReady() {
		f.core.MarkResolving(i)
		if at, waiting := f.core.SetInputs(i, nil, fmt.Errorf("map key not found"), f.now); !waiting || at != start.Add(10*time.Second) {
			t.Fatalf("not waiting: %v %v", at, waiting)
		}
	}
	if out := f.step(nil); len(out) != 0 || f.state_("a") != Pending {
		t.Fatalf("assigned while waiting: %v", out)
	}
	if next := f.core.NextInputRetry(); next != start.Add(10*time.Second) {
		t.Fatalf("next retry %v", next)
	}
	if due := f.core.DueInputRetries(start.Add(9 * time.Second)); len(due) != 0 {
		t.Fatal("retried early")
	}
	f.now = start.Add(10 * time.Second)
	due := f.core.DueInputRetries(f.now)
	if len(due) != 1 || f.core.NextInputRetry() != (time.Time{}) {
		t.Fatalf("due %v", due)
	}
	// Second failure backs off to 20s.
	if at, _ := f.core.SetInputs(due[0], nil, fmt.Errorf("again"), f.now); at != f.now.Add(20*time.Second) {
		t.Fatalf("backoff: %v", at.Sub(f.now))
	}
	f.now = f.now.Add(20 * time.Second)
	due = f.core.DueInputRetries(f.now)
	f.core.SetInputs(due[0], nil, nil, f.now)
	if out := f.step(nil); out["w1"] != "a" {
		t.Fatalf("not assigned after successful retry: %v", out)
	}
}

// Only after the retry timeout the target becomes an infrastructure error,
// with the last attempt exactly at the deadline.
func TestInputsRetryGivesUp(t *testing.T) {
	f := newFixture(t, []plan.Target{tgt("a", "amd64", ""), tgt("b", "amd64", "", 0)})
	f.core.Reconcile(f.state())
	start := f.now
	i := f.core.TakeNewlyReady()[0]
	f.core.MarkResolving(i)
	attempts := 0
	for {
		attempts++
		at, waiting := f.core.SetInputs(i, nil, fmt.Errorf("map key not found"), f.now)
		if !waiting {
			break
		}
		if at.After(start.Add(DefaultInputRetryTimeout)) {
			t.Fatalf("retry beyond the deadline: %v", at.Sub(start))
		}
		f.now = at
		if due := f.core.DueInputRetries(f.now); len(due) != 1 {
			t.Fatalf("due %v", due)
		}
	}
	if f.now != start.Add(DefaultInputRetryTimeout) {
		t.Fatalf("gave up at %v", f.now.Sub(start))
	}
	// 10, 20, 40, 60, 60, 60, then the deadline (300s): 7 retries + first.
	if attempts != 8 {
		t.Fatalf("attempts %d", attempts)
	}
	if f.state_("a") != Error || f.core.Target("a").Reason != ReasonInputs || f.state_("b") != Blocked {
		t.Fatalf("a %v %q b %v", f.state_("a"), f.core.Target("a").Reason, f.state_("b"))
	}
	if !f.core.Terminal() {
		t.Fatal("run not terminal")
	}
}

func TestUnschedulable(t *testing.T) {
	a := tgt("a", "riscv64", "")
	a.Unschedulable = true
	f := newFixture(t, []plan.Target{a, tgt("b", "riscv64", "", 0)})
	if f.state_("a") != Error || f.core.Target("a").Reason != ReasonNoRunnerType || f.state_("b") != Blocked {
		t.Fatal("unschedulable")
	}
	if !f.core.Terminal() {
		t.Fatal("terminal")
	}
}

// TestLargeRandomGraph drives a random DAG to completion with many workers
// and checks global invariants.
func TestLargeRandomGraph(t *testing.T) {
	const n = 3000
	var ts []plan.Target
	seed := uint64(42)
	rnd := func() uint64 { seed ^= seed << 13; seed ^= seed >> 7; seed ^= seed << 17; return seed }
	for i := 0; i < n; i++ {
		arch := []string{"amd64", "arm64", ""}[rnd()%3]
		label := ""
		if rnd()%20 == 0 {
			label = "large"
		}
		var deps []int
		for k := 0; k < int(rnd()%4) && i > 0; k++ {
			d := int(rnd() % uint64(i))
			dup := false
			for _, x := range deps {
				dup = dup || x == d
			}
			if !dup {
				deps = append(deps, d)
			}
		}
		tt := tgt(fmt.Sprintf("t%d", i), arch, label, deps...)
		tt.Cached = rnd()%5 == 0
		ts = append(ts, tt)
	}
	f := newFixture(t, ts)
	for i := 0; i < 20; i++ {
		f.register(fmt.Sprintf("a%d", i), "amd64", "", nil)
		f.register(fmt.Sprintf("r%d", i), "arm64", "", nil)
	}
	for i := 0; i < 3; i++ {
		f.register(fmt.Sprintf("la%d", i), "amd64", "large", nil)
		f.register(fmt.Sprintf("lr%d", i), "arm64", "large", nil)
	}
	for round := 0; round < 100000 && !f.core.Terminal(); round++ {
		f.step(nil)
		// Check: at most one active assignment per target.
		active := map[string]string{}
		busy := 0
		for _, id := range f.order {
			w := f.workers[id]
			if w.Record.Lifecycle == protocol.Assigned || w.Record.Lifecycle == protocol.Running {
				busy++
				k := w.Record.Assignment.TargetID
				if o, dup := active[k]; dup {
					t.Fatalf("target %s on %s and %s", k, o, id)
				}
				active[k] = id
				tg := f.core.Target(k)
				if !plan.Eligible(tg.Plan, w.Record.Architecture, w.Record.Label) {
					t.Fatalf("ineligible placement %s on %s", k, id)
				}
			}
		}
		// Finish everything busy; fail ~3%.
		for _, id := range f.order {
			w := f.workers[id]
			if w.Record.Lifecycle == protocol.Assigned {
				o := protocol.OutcomeSuccess
				if rnd()%33 == 0 {
					o = protocol.OutcomeFailed
				}
				f.finish(id, o)
			}
		}
		f.now = f.now.Add(time.Second)
	}
	if !f.core.Terminal() {
		t.Fatalf("did not terminate: %+v", f.core.Counts())
	}
	c := f.core.Counts()
	if c.Cached+c.Successful+c.Failed+c.Blocked+c.InfraError != n {
		t.Fatalf("counts %+v", c)
	}
	// Every blocked target has an unsatisfied dependency.
	for _, tg := range f.core.Targets {
		if tg.State == Blocked {
			ok := false
			for _, d := range tg.Plan.Deps {
				ok = ok || !f.core.Targets[d].State.Satisfied()
			}
			if !ok {
				t.Fatalf("%s blocked without failed dep", tg.Plan.Key)
			}
		}
		if tg.State == Success {
			for _, d := range tg.Plan.Deps {
				if !f.core.Targets[d].State.Satisfied() {
					t.Fatalf("%s built before dep", tg.Plan.Key)
				}
			}
		}
	}
	t.Logf("counts %+v", c)
}
