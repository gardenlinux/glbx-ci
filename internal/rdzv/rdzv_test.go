package rdzv

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/bloom"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var testSigner *auth.Signer

func setup(t *testing.T) (*Store, *clock, *rdzvclient.Client, func(token string) *rdzvclient.Client) {
	t.Helper()
	cfg := DefaultConfig()
	st := NewStore(cfg)
	ck := &clock{t: time.Unix(1_700_000_000, 0)}
	st.now = ck.now
	signer, _ := auth.NewSigner("rdzv", auth.RandomKey())
	testSigner = signer
	srv := &Server{Store: st, Auth: &auth.Authenticator{Signer: signer, Static: []string{"admin"}}, KeepAlive: time.Second}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	mk := func(token string) *rdzvclient.Client { return rdzvclient.New(hs.URL, "run1", token) }
	return st, ck, mk("admin"), mk
}

func waitingRec(id string) protocol.WorkerRecord {
	return protocol.WorkerRecord{WorkerID: id, Architecture: "amd64", Lifecycle: protocol.Waiting, Filter: bloom.New()}
}

func TestLifecycleOwnership(t *testing.T) {
	_, _, c, _ := setup(t)
	ctx := context.Background()
	if _, err := c.Register(ctx, waitingRec("w1")); !rdzvclient.HasCode(err, protocol.CodeSessionMissing) {
		t.Fatalf("register without session: %v", err)
	}
	if err := c.CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	rev, err := c.Register(ctx, waitingRec("w1"))
	if err != nil || rev != 1 {
		t.Fatal(rev, err)
	}
	if _, err := c.Register(ctx, waitingRec("w1")); !rdzvclient.HasCode(err, protocol.CodeExists) {
		t.Fatalf("duplicate: %v", err)
	}
	// Worker may not write while WAITING.
	rec := waitingRec("w1")
	rec.Lifecycle = protocol.Running
	rec.Assignment = &protocol.Assignment{AssignmentID: "a1", TargetID: "t"}
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: 1, Record: rec}); !rdzvclient.HasCode(err, protocol.CodeConflict) {
		t.Fatalf("worker write while waiting: %v", err)
	}
	// Scheduler assigns.
	as := waitingRec("w1")
	as.Filter = nil
	as.Lifecycle = protocol.Assigned
	as.Assignment = &protocol.Assignment{AssignmentID: "a1", TargetID: "t", Progress: protocol.FreshProgress()}
	rev, err = c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: 1, Record: as})
	if err != nil || rev != 2 {
		t.Fatal(rev, err)
	}
	v, _ := c.Worker(ctx, "w1")
	if v.Record.Filter == nil {
		t.Fatal("scheduler write dropped the filter")
	}
	// Stale revision rejected.
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: 1, Record: as}); !rdzvclient.HasCode(err, protocol.CodeConflict) {
		t.Fatalf("stale: %v", err)
	}
	// Scheduler may not write while ASSIGNED.
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: 2, Record: as}); !rdzvclient.HasCode(err, protocol.CodeConflict) {
		t.Fatalf("scheduler write while assigned: %v", err)
	}
	// Worker runs with wrong assignment id: rejected.
	run := as
	run.Lifecycle = protocol.Running
	run.Assignment = &protocol.Assignment{AssignmentID: "a0", TargetID: "t", Progress: protocol.FreshProgress()}
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: 2, Record: run}); !rdzvclient.HasCode(err, protocol.CodeConflict) {
		t.Fatalf("foreign assignment: %v", err)
	}
	run.Assignment.AssignmentID = "a1"
	run.Assignment.Progress.Build = protocol.PhaseRunning
	if rev, err = c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: 2, Record: run}); err != nil {
		t.Fatal(err)
	}
	// Complete without outcome rejected; with outcome accepted.
	done := run
	done.Lifecycle = protocol.Waiting
	a := *run.Assignment
	done.Assignment = &a
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: rev, Record: done}); err == nil {
		t.Fatal("completion without outcome accepted")
	}
	a.Outcome = protocol.OutcomeSuccess
	if rev, err = c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: rev, Record: done}); err != nil {
		t.Fatal(err)
	}
	// Worker cannot overwrite its retained result while waiting.
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterWorker, ExpectedRevision: rev, Record: done}); !rdzvclient.HasCode(err, protocol.CodeConflict) {
		t.Fatalf("overwrite while waiting: %v", err)
	}
	// Re-using the assignment id is rejected.
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: rev, Record: as}); !rdzvclient.HasCode(err, protocol.CodeConflict) {
		t.Fatalf("reused assignment id: %v", err)
	}
	term := waitingRec("w1")
	term.Lifecycle = protocol.Terminate
	if _, err := c.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: rev, Record: term}); err != nil {
		t.Fatal(err)
	}
}

func TestRoleEnforcement(t *testing.T) {
	_, _, admin, mk := setup(t)
	ctx := context.Background()
	tok := func(run string, role auth.Role) string {
		s, _, _ := testSigner.Mint(run, role, "", time.Hour)
		return s
	}
	if err := mk(tok("run1", auth.RoleWorker)).CreateSession(ctx, nil); !rdzvclient.HasCode(err, protocol.CodeForbidden) {
		t.Fatalf("worker created session: %v", err)
	}
	if err := mk(tok("run1", auth.RoleSetup)).CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	worker := mk(tok("run1", auth.RoleWorker))
	if _, err := worker.Register(ctx, waitingRec("w1")); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Session(ctx); !rdzvclient.HasCode(err, protocol.CodeForbidden) {
		t.Fatalf("worker read session: %v", err)
	}
	if err := worker.DeleteSession(ctx); !rdzvclient.HasCode(err, protocol.CodeForbidden) {
		t.Fatalf("worker deleted session: %v", err)
	}
	as := waitingRec("w1")
	as.Lifecycle = protocol.Terminate
	if _, err := worker.Replace(ctx, "w1", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: 1, Record: as}); !rdzvclient.HasCode(err, protocol.CodeForbidden) {
		t.Fatalf("worker wrote as scheduler: %v", err)
	}
	other := mk(tok("run2", auth.RoleScheduler))
	other.Run = "run1"
	if _, err := other.Session(ctx); !rdzvclient.HasCode(err, protocol.CodeForbidden) {
		t.Fatalf("foreign run token: %v", err)
	}
	if _, err := mk(tok("run1", auth.RoleScheduler)).Session(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := mk("").Session(ctx); !rdzvclient.HasCode(err, protocol.CodeUnauthorized) {
		t.Fatalf("anonymous read: %v", err)
	}
	_ = admin
}

func TestSubscribeBeforeFetchAndCoalescing(t *testing.T) {
	_, _, c, _ := setup(t)
	ctx := context.Background()
	_ = c.CreateSession(ctx, nil)
	sub, err := c.SubscribeSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	// Several changes coalesce into at most one pending signal.
	for i := 0; i < 5; i++ {
		if _, err := c.Register(ctx, waitingRec("w"+string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-sub.Changes:
	case <-time.After(5 * time.Second):
		t.Fatal("no change event")
	}
	st, _ := c.Session(ctx)
	if len(st.Workers) != 5 {
		t.Fatalf("workers %d", len(st.Workers))
	}
	// Worker subscription wakes on assignment.
	wsub, err := c.SubscribeWorker(ctx, "wa")
	if err != nil {
		t.Fatal(err)
	}
	as := waitingRec("wa")
	as.Lifecycle = protocol.Assigned
	as.Assignment = &protocol.Assignment{AssignmentID: "x", TargetID: "t", Progress: protocol.FreshProgress()}
	if _, err := c.Replace(ctx, "wa", protocol.ReplaceRequest{Writer: protocol.WriterScheduler, ExpectedRevision: 1, Record: as}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wsub.Changes:
	case <-time.After(5 * time.Second):
		t.Fatal("worker not woken")
	}
	// Deletion wakes everyone with a deleted error.
	if err := c.DeleteSession(ctx); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*rdzvclient.Subscription{sub, wsub} {
		select {
		case <-s.Done:
			if s.Err() != rdzvclient.ErrDeleted {
				t.Fatalf("err %v", s.Err())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("not woken by deletion")
		}
	}
}

func TestLivenessExpiry(t *testing.T) {
	st, ck, c, _ := setup(t)
	ctx := context.Background()
	_ = c.CreateSession(ctx, nil)
	_ = c.SchedulerHeartbeat(ctx)
	_, _ = c.Register(ctx, waitingRec("w1"))
	_, _ = c.Register(ctx, waitingRec("w2"))
	sub, _ := c.SubscribeSession(ctx)
	defer sub.Close()
	ck.add(90 * time.Second)
	_ = c.WorkerHeartbeat(ctx, "w2")
	_ = c.SchedulerHeartbeat(ctx)
	ck.add(60 * time.Second)
	st.Sweep()
	select {
	case <-sub.Changes:
	case <-time.After(5 * time.Second):
		t.Fatal("expiry did not notify")
	}
	s, _ := c.Session(ctx)
	exp := map[string]bool{}
	for _, w := range s.Workers {
		exp[w.Record.WorkerID] = w.Expired
	}
	if !exp["w1"] || exp["w2"] {
		t.Fatalf("expiry %v", exp)
	}
	if err := c.WorkerHeartbeat(ctx, "w1"); !rdzvclient.HasCode(err, protocol.CodeExpired) {
		t.Fatalf("late heartbeat: %v", err)
	}
	// Scheduler silence deletes the session.
	ck.add(3 * time.Minute)
	st.Sweep()
	if _, err := c.Session(ctx); !rdzvclient.HasCode(err, protocol.CodeSessionMissing) {
		t.Fatalf("abandoned session survived: %v", err)
	}
}

func TestStartupGrace(t *testing.T) {
	st, ck, c, _ := setup(t)
	ctx := context.Background()
	_ = c.CreateSession(ctx, nil)
	ck.add(44 * time.Minute)
	st.Sweep()
	if _, err := c.Session(ctx); err != nil {
		t.Fatal("deleted too early")
	}
	ck.add(2 * time.Minute)
	st.Sweep()
	if _, err := c.Session(ctx); err == nil {
		t.Fatal("scheduler never started but session kept")
	}
}
