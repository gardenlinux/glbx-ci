// Package e2e holds whole-system tests: a real rendezvous server, the real
// scheduler loop and real worker loops, with glbx replaced by a deterministic
// in-memory fake.
package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/bloom"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/rdzv"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
	"github.com/gardenlinux/glbx-ci/internal/sched"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
	"github.com/gardenlinux/glbx-ci/internal/worker"
)

func hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// registry is the fake shared store: published aliases per key.
type registry struct {
	mu        sync.Mutex
	published map[string]bool
	blobs     map[string]bool
	builds    map[string]int // build count per key
	violation []string
}

// fakeGlbx is one worker's glbx with a private local cache.
type fakeGlbx struct {
	reg   *registry
	plan  *plan.Plan
	byKey map[string]int
	// behaviour per key: "fail", "mismatch", "publish", "crash", "rebuild-error"
	behave map[string]string
	delay  time.Duration

	mu    sync.Mutex
	local map[string]bool
}

func (f *fakeGlbx) Build(ctx context.Context, key, arch, dir string) (*glbx.BuildResult, error) {
	t := f.plan.Targets[f.byKey[key]]
	f.reg.mu.Lock()
	f.reg.builds[key]++
	for _, d := range t.Deps {
		dk := f.plan.Targets[d].Key
		if !f.plan.Targets[d].Cached && !f.reg.published[dk] {
			f.reg.violation = append(f.reg.violation, fmt.Sprintf("%s built before %s was published", key, dk))
		}
	}
	f.reg.mu.Unlock()
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return nil, &glbx.LaunchError{Err: ctx.Err()}
	}
	f.mu.Lock()
	for _, d := range t.Deps {
		f.local[hash("out:"+f.plan.Targets[d].Key)] = true
	}
	f.mu.Unlock()
	switch f.behave[key] {
	case "fail":
		f.mu.Lock()
		f.local[hash("log:"+key)] = true
		f.mu.Unlock()
		return &glbx.BuildResult{Key: key, State: "failed", Log: hash("log:" + key), Error: "dpkg-buildpackage failed"}, &glbx.ExitError{Code: 1}
	case "crash":
		return nil, &glbx.LaunchError{Err: errors.New("killed by signal killed")}
	}
	f.mu.Lock()
	f.local[hash("out:"+key)] = true
	f.local[hash("log:"+key)] = true
	f.mu.Unlock()
	return &glbx.BuildResult{Key: key, State: "success", Manifest: hash("out:" + key), Log: hash("log:" + key)}, nil
}

func (f *fakeGlbx) PublishStaged(ctx context.Context, key, arch, file string) error {
	f.reg.mu.Lock()
	defer f.reg.mu.Unlock()
	f.reg.blobs[hash("out:"+key)] = true
	f.reg.blobs[hash("log:"+key)] = true
	return os.WriteFile(file, []byte(key), 0o644)
}

func (f *fakeGlbx) CheckReproducible(ctx context.Context, key, arch, dir string) (*glbx.ReproNode, error) {
	n := &glbx.ReproNode{Key: key, State: "match", OriginalManifest: hash("out:" + key), ReproducedManifest: hash("out:" + key), Log: hash("rlog:" + key)}
	switch f.behave[key] {
	case "mismatch":
		n.State, n.ReproducedManifest = "mismatch", hash("other:"+key)
		return n, &glbx.ExitError{Code: 1}
	case "rebuild-error":
		n.State, n.Error = "error", "rebuild crashed"
		return n, &glbx.ExitError{Code: 1}
	}
	f.mu.Lock()
	f.local[hash("rlog:"+key)] = true
	f.mu.Unlock()
	return n, nil
}

func (f *fakeGlbx) PublishManifest(ctx context.Context, m, arch string) error { return nil }

func (f *fakeGlbx) PublishBlobs(ctx context.Context, hs ...string) error {
	f.reg.mu.Lock()
	defer f.reg.mu.Unlock()
	for _, h := range hs {
		f.reg.blobs[h] = true
	}
	return nil
}

func (f *fakeGlbx) PublishAliases(ctx context.Context, file, arch string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	key := string(b)
	if f.behave[key] == "publish" {
		return &glbx.ExitError{Code: 1, Stderr: "registry said 500"}
	}
	f.reg.mu.Lock()
	f.reg.published[key] = true
	f.reg.mu.Unlock()
	return nil
}

func (f *fakeGlbx) ListCache(ctx context.Context) ([]bloom.Digest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ds []bloom.Digest
	for h := range f.local {
		d, _ := bloom.ParseDigest(h)
		ds = append(ds, d)
	}
	return ds, nil
}

type harness struct {
	t       *testing.T
	srv     *httptest.Server
	store   *rdzv.Store
	plan    *plan.Plan
	reg     *registry
	behave  map[string]string
	signer  *auth.Signer
	snaps   []*snapshot.Snapshot
	snapsMu sync.Mutex
}

func newHarness(t *testing.T, p *plan.Plan) *harness {
	cfg := rdzv.DefaultConfig()
	cfg.WorkerTimeout = 3 * time.Second
	cfg.SweepInterval = 100 * time.Millisecond
	st := rdzv.NewStore(cfg)
	signer, _ := auth.NewSigner("rdzv", auth.RandomKey())
	srv := &rdzv.Server{Store: st, Auth: &auth.Authenticator{Signer: signer, Static: []string{"admin"}}, KeepAlive: 500 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	go st.RunSweeper(ctx)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { cancel(); hs.Close() })
	return &harness{t: t, srv: hs, store: st, plan: p, signer: signer, behave: map[string]string{},
		reg: &registry{published: map[string]bool{}, blobs: map[string]bool{}, builds: map[string]int{}}}
}

func (h *harness) client(role auth.Role) *rdzvclient.Client {
	tok, _, _ := h.signer.Mint(h.plan.RunID, role, "test", time.Hour)
	c := rdzvclient.New(h.srv.URL, h.plan.RunID, tok)
	c.IdleTimeout = 5 * time.Second
	return c
}

func (h *harness) worker(id, arch, label string, delay time.Duration) *worker.Worker {
	byKey := map[string]int{}
	for i, t := range h.plan.Targets {
		byKey[t.Key] = i
	}
	return &worker.Worker{
		Client: h.client(auth.RoleWorker), ID: id, Arch: arch, Label: label,
		Exec:    &fakeGlbx{reg: h.reg, plan: h.plan, byKey: byKey, behave: h.behave, delay: delay, local: map[string]bool{}},
		WorkDir: h.t.TempDir(), LogRegistry: "ghcr.io", LogRepository: "org/repo/objstore",
		Metadata:          map[string]string{"job_url": "https://github.com/org/repo/actions/runs/1/job/" + id},
		HeartbeatInterval: 300 * time.Millisecond,
		Log:               quietLog(),
	}
}

func quietLog() *slog.Logger {
	if os.Getenv("E2E_VERBOSE") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (h *harness) loop() *sched.Loop {
	core := sched.NewCore(h.plan, sched.Config{WorkerGrace: 2 * time.Second})
	return &sched.Loop{
		Core: core, Client: h.client(auth.RoleScheduler),
		Resolve: func(ctx context.Context, arch, key string) ([]string, error) {
			t := h.plan.Targets[indexOf(h.plan, key)]
			var out []string
			for _, d := range t.Deps {
				out = append(out, hash("out:"+h.plan.Targets[d].Key))
			}
			return out, nil
		},
		Publish: func(ctx context.Context, s *snapshot.Snapshot) error {
			if err := s.Validate(); err != nil {
				return err
			}
			h.snapsMu.Lock()
			h.snaps = append(h.snaps, s)
			h.snapsMu.Unlock()
			return nil
		},
		Graph: func() *snapshot.Graph {
			// The real layout is exercised elsewhere; keep the test fast.
			g := &snapshot.Graph{ID: "g", Width: 100, Height: 100}
			for i, t := range h.plan.Targets {
				g.Nodes = append(g.Nodes, snapshot.Node{Key: t.Key, Name: t.Name, Group: t.Group, Type: t.Type, Arch: t.Arch, X: float64(i)})
				for _, d := range t.Deps {
					g.Edges = append(g.Edges, [2]int{d, i})
				}
				g.Order = append(g.Order, i)
			}
			return g
		},
		HeartbeatInterval: 300 * time.Millisecond, SafetyFetch: time.Second, SnapshotInterval: 50 * time.Millisecond,
		Log: quietLog(),
	}
}

func indexOf(p *plan.Plan, key string) int {
	for i, t := range p.Targets {
		if t.Key == key {
			return i
		}
	}
	panic(key)
}

func randomPlan(n int, seed uint64) *plan.Plan {
	rnd := func() uint64 { seed ^= seed << 13; seed ^= seed >> 7; seed ^= seed << 17; return seed }
	p := &plan.Plan{Version: plan.Version, RunID: "run-e2e", Arches: []string{"amd64", "arm64"}, CreatedAt: time.Now()}
	for i := 0; i < n; i++ {
		arch := []string{"amd64", "arm64"}[i%2]
		label := ""
		if rnd()%25 == 0 {
			label = "large"
		}
		var deps []int
		for k := 0; k < int(rnd()%4) && i > 2; k++ {
			d := int(rnd() % uint64(i))
			if p.Targets[d].Arch != arch {
				continue
			}
			dup := false
			for _, x := range deps {
				dup = dup || x == d
			}
			if !dup {
				deps = append(deps, d)
			}
		}
		key := fmt.Sprintf("debian-pkg-build:p%d:%s", i, arch)
		p.Targets = append(p.Targets, plan.Target{Key: key, Name: fmt.Sprintf("p%d", i), Group: fmt.Sprintf("p%d", i/2), Type: "debian-pkg-build",
			Arch: arch, Label: label, Deps: deps, Cached: rnd()%4 == 0})
	}
	return p
}

func TestWholeSystem(t *testing.T) {
	p := randomPlan(600, 7)
	h := newHarness(t, p)
	// Failure injection.
	kinds := []string{"fail", "mismatch", "publish", "crash", "rebuild-error"}
	k := 0
	for i, tg := range p.Targets {
		if !tg.Cached && i%37 == 5 {
			h.behave[tg.Key] = kinds[k%len(kinds)]
			k++
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin := rdzvclient.New(h.srv.URL, p.RunID, "admin")
	if err := admin.CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// Workers arrive before and after the scheduler.
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	start := func(id, arch, label string) {
		w := h.worker(id, arch, label, 2*time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.Run(ctx); err != nil {
				errs <- fmt.Errorf("%s: %w", id, err)
			}
		}()
	}
	for i := 0; i < 6; i++ {
		start(fmt.Sprintf("early-amd64-%d", i), "amd64", "")
	}
	outc := make(chan sched.Outcome, 1)
	go func() { outc <- h.loop().Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 6; i++ {
		start(fmt.Sprintf("arm64-%d", i), "arm64", "")
	}
	start("large-amd64", "amd64", "large")
	start("large-arm64", "arm64", "large")

	out := <-outc
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("worker error: %v", err)
	}
	if out.Aborted != nil {
		t.Fatalf("aborted: %v", out.Aborted)
	}
	r := out.Result
	t.Logf("counts %+v", r.Counts)
	for _, v := range h.reg.violation {
		t.Error(v)
	}
	if r.Counts.Pending != 0 || r.Counts.Running != 0 {
		t.Fatal("unfinished targets")
	}
	byKey := map[string]sched.TargetResult{}
	for _, tr := range r.Targets {
		byKey[tr.Key] = tr
	}
	for i, tg := range p.Targets {
		tr := byKey[tg.Key]
		want := map[string]string{"fail": "FAILED", "mismatch": "FAILED", "rebuild-error": "FAILED", "publish": "ERROR", "crash": "ERROR"}[h.behave[tg.Key]]
		if want != "" && tr.Status != want && tr.Status != "BLOCKED" {
			t.Errorf("%s (%s): status %s, want %s", tg.Key, h.behave[tg.Key], tr.Status, want)
		}
		if tg.Cached && tr.Status != "CACHED" {
			t.Errorf("%s cached but %s", tg.Key, tr.Status)
		}
		if tr.Status == "SUCCESS" {
			if !h.reg.published[tg.Key] {
				t.Errorf("%s success but not published", tg.Key)
			}
			if tr.Logs.Build == nil || tr.Logs.Rebuild == nil || !h.reg.blobs[strings.TrimPrefix(tr.Logs.Build.Digest, "sha256:")] {
				t.Errorf("%s success without published logs", tg.Key)
			}
		}
		if h.reg.builds[tg.Key] > 1 {
			t.Errorf("%s built %d times", tg.Key, h.reg.builds[tg.Key])
		}
		_ = i
	}
	if got := byKey[keyWith(p, h.behave, "mismatch")]; got.Status == "FAILED" && got.Reason != worker.ReasonNotReproducible {
		t.Errorf("mismatch reason %q", got.Reason)
	}
	if got := byKey[keyWith(p, h.behave, "publish")]; got.Status == "ERROR" && got.Reason != worker.ReasonPublishFailed {
		t.Errorf("publish reason %q", got.Reason)
	}
	// The session is gone after completion.
	if _, err := admin.Session(context.Background()); !rdzvclient.HasCode(err, "session_missing") {
		t.Errorf("session still present: %v", err)
	}
	// Snapshots: monotonic, final one finished with matching counts.
	h.snapsMu.Lock()
	defer h.snapsMu.Unlock()
	if len(h.snaps) < 2 {
		t.Fatalf("only %d snapshots", len(h.snaps))
	}
	for i := 1; i < len(h.snaps); i++ {
		if h.snaps[i].Revision <= h.snaps[i-1].Revision {
			t.Fatal("non-monotonic snapshot revisions")
		}
	}
	last := h.snaps[len(h.snaps)-1]
	if !last.Finished || last.Counts.Success != r.Counts.Successful || last.Counts.Failed != r.Counts.Failed {
		t.Fatalf("final snapshot %+v vs %+v", last.Counts, r.Counts)
	}
	for _, d := range last.Details {
		if d.JobURL != "" {
			t.Fatal("job URL retained after completion")
		}
	}
}

func keyWith(p *plan.Plan, behave map[string]string, kind string) string {
	for _, t := range p.Targets {
		if behave[t.Key] == kind {
			return t.Key
		}
	}
	return ""
}

// TestWorkerDies kills a worker mid-build; its target must become "worker
// died", dependents blocked, and the run must still complete.
func TestWorkerDies(t *testing.T) {
	p := &plan.Plan{Version: plan.Version, RunID: "run-die", CreatedAt: time.Now(), Targets: []plan.Target{
		{Key: "a:amd64", Name: "a", Group: "a", Type: "t", Arch: "amd64"},
		{Key: "b:amd64", Name: "b", Group: "b", Type: "t", Arch: "amd64", Deps: []int{0}},
		{Key: "c:amd64", Name: "c", Group: "c", Type: "t", Arch: "amd64"},
	}}
	h := newHarness(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin := rdzvclient.New(h.srv.URL, p.RunID, "admin")
	if err := admin.CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	slowCtx, kill := context.WithCancel(ctx)
	slow := h.worker("slow", "amd64", "", 30*time.Second)
	slowDone := make(chan error, 1)
	go func() { slowDone <- slow.Run(slowCtx) }()
	time.Sleep(200 * time.Millisecond) // slow registers first and gets "a"
	outc := make(chan sched.Outcome, 1)
	go func() { outc <- h.loop().Run(ctx) }()
	time.Sleep(500 * time.Millisecond)
	fast := h.worker("fast", "amd64", "", time.Millisecond)
	fastDone := make(chan error, 1)
	go func() { fastDone <- fast.Run(ctx) }()
	time.Sleep(500 * time.Millisecond)
	kill() // the slow worker vanishes without reporting (heartbeats stop)
	<-slowDone
	out := <-outc
	if err := <-fastDone; err != nil {
		t.Fatalf("fast worker: %v", err)
	}
	st := map[string]sched.TargetResult{}
	for _, tr := range out.Result.Targets {
		st[tr.Key] = tr
	}
	if st["a:amd64"].Status != "ERROR" || st["a:amd64"].Reason != sched.ReasonWorkerDied {
		t.Fatalf("a: %+v", st["a:amd64"])
	}
	if st["b:amd64"].Status != "BLOCKED" || st["c:amd64"].Status != "SUCCESS" {
		t.Fatalf("b/c: %+v %+v", st["b:amd64"], st["c:amd64"])
	}
}

// TestNoWorkerGrace: no arm64 worker ever arrives.
func TestNoWorkerGrace(t *testing.T) {
	p := &plan.Plan{Version: plan.Version, RunID: "run-grace", CreatedAt: time.Now(), Targets: []plan.Target{
		{Key: "a:arm64", Name: "a", Group: "a", Type: "t", Arch: "arm64"},
		{Key: "b:amd64", Name: "b", Group: "b", Type: "t", Arch: "amd64"},
	}}
	h := newHarness(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin := rdzvclient.New(h.srv.URL, p.RunID, "admin")
	if err := admin.CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	w := h.worker("x86", "amd64", "", time.Millisecond)
	wd := make(chan error, 1)
	go func() { wd <- w.Run(ctx) }()
	out := h.loop().Run(ctx)
	if err := <-wd; err != nil {
		t.Fatal(err)
	}
	st := map[string]sched.TargetResult{}
	for _, tr := range out.Result.Targets {
		st[tr.Key] = tr
	}
	if st["a:arm64"].Reason != sched.ReasonNoWorker || st["b:amd64"].Status != "SUCCESS" || out.Result.Success {
		t.Fatalf("%+v", out.Result)
	}
}

// TestLateWorkerAndSessionDeletion: a worker registering after completion
// gets ErrNoSession.
func TestLateWorker(t *testing.T) {
	p := &plan.Plan{Version: plan.Version, RunID: "run-late", CreatedAt: time.Now(), Targets: []plan.Target{
		{Key: "a:amd64", Name: "a", Group: "a", Type: "t", Arch: "amd64", Cached: true},
	}}
	h := newHarness(t, p)
	ctx := context.Background()
	admin := rdzvclient.New(h.srv.URL, p.RunID, "admin")
	if err := admin.CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	out := h.loop().Run(ctx)
	if !out.Result.Success {
		t.Fatal("expected success")
	}
	w := h.worker("late", "amd64", "", 0)
	if err := w.Run(ctx); !errors.Is(err, worker.ErrNoSession) {
		t.Fatalf("got %v", err)
	}
}

// TestCancellation: cancelling the scheduler aborts the run and deletes the
// session; idle workers exit normally.
func TestCancellation(t *testing.T) {
	p := &plan.Plan{Version: plan.Version, RunID: "run-cancel", CreatedAt: time.Now(), Targets: []plan.Target{
		{Key: "a:amd64", Name: "a", Group: "a", Type: "t", Arch: "amd64"},
		{Key: "b:amd64", Name: "b", Group: "b", Type: "t", Arch: "amd64", Deps: []int{0}},
	}}
	h := newHarness(t, p)
	ctx := context.Background()
	admin := rdzvclient.New(h.srv.URL, p.RunID, "admin")
	if err := admin.CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	w := h.worker("w", "amd64", "", time.Hour)
	wd := make(chan error, 1)
	go func() { wd <- w.Run(ctx) }()
	sctx, cancel := context.WithCancel(ctx)
	outc := make(chan sched.Outcome, 1)
	go func() { outc <- h.loop().Run(sctx) }()
	time.Sleep(time.Second)
	cancel()
	out := <-outc
	if out.Aborted == nil {
		t.Fatal("expected abort")
	}
	for _, tr := range out.Result.Targets {
		if tr.Status != "ERROR" || tr.Reason != sched.ReasonCancelled {
			t.Fatalf("%+v", tr)
		}
	}
	select {
	case err := <-wd:
		if !errors.Is(err, worker.ErrSessionLost) {
			t.Fatalf("busy worker should report session loss, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not exit after session deletion")
	}
}

// flakyResolve wraps the harness resolver so that key fails the first n
// times (n < 0: always), counting calls.
func flakyResolve(l *sched.Loop, key string, n int, calls *atomic.Int32) {
	inner := l.Resolve
	l.Resolve = func(ctx context.Context, arch, k string) ([]string, error) {
		if k == key {
			c := calls.Add(1)
			if n < 0 || int(c) <= n {
				return nil, fmt.Errorf("dependency x: map key 3d62 not found")
			}
		}
		return inner(ctx, arch, k)
	}
}

// TestInputRetryLastTarget: the last target of a run cannot be resolved at
// first (its dependency's map entry is not visible yet). It waits on its own
// retry timer, with nothing else happening in the run, and builds once
// resolution succeeds.
func TestInputRetryLastTarget(t *testing.T) {
	p := &plan.Plan{Version: plan.Version, RunID: "run-retry", CreatedAt: time.Now(), Targets: []plan.Target{
		{Key: "a:amd64", Name: "a", Group: "a", Type: "t", Arch: "amd64"},
		{Key: "b:amd64", Name: "b", Group: "b", Type: "t", Arch: "amd64", Deps: []int{0}},
	}}
	h := newHarness(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rdzvclient.New(h.srv.URL, p.RunID, "admin").CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	w := h.worker("w", "amd64", "", 0)
	go w.Run(ctx)
	l := h.loop()
	l.Core = sched.NewCore(p, sched.Config{WorkerGrace: 10 * time.Second, InputRetryBase: 100 * time.Millisecond, InputRetryTimeout: 10 * time.Second})
	var calls atomic.Int32
	flakyResolve(l, "b:amd64", 3, &calls)
	out := l.Run(ctx)
	if !out.Result.Success || calls.Load() != 4 {
		t.Fatalf("success %v after %d resolutions: %+v", out.Result.Success, calls.Load(), out.Result.Counts)
	}
}

// TestInputRetryGivesUp: a target that stays unresolvable becomes an
// infrastructure error after the retry timeout and the run ends.
func TestInputRetryGivesUp(t *testing.T) {
	p := &plan.Plan{Version: plan.Version, RunID: "run-retry-fail", CreatedAt: time.Now(), Targets: []plan.Target{
		{Key: "a:amd64", Name: "a", Group: "a", Type: "t", Arch: "amd64"},
		{Key: "b:amd64", Name: "b", Group: "b", Type: "t", Arch: "amd64", Deps: []int{0}},
		{Key: "c:amd64", Name: "c", Group: "c", Type: "t", Arch: "amd64", Deps: []int{1}},
	}}
	h := newHarness(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rdzvclient.New(h.srv.URL, p.RunID, "admin").CreateSession(ctx, nil); err != nil {
		t.Fatal(err)
	}
	w := h.worker("w", "amd64", "", 0)
	go w.Run(ctx)
	l := h.loop()
	l.Core = sched.NewCore(p, sched.Config{WorkerGrace: 10 * time.Second, InputRetryBase: 100 * time.Millisecond, InputRetryTimeout: time.Second})
	var calls atomic.Int32
	flakyResolve(l, "b:amd64", -1, &calls)
	start := time.Now()
	out := l.Run(ctx)
	st := map[string]sched.TargetResult{}
	for _, tr := range out.Result.Targets {
		st[tr.Key] = tr
	}
	if out.Result.Success || st["b:amd64"].Status != "ERROR" || st["b:amd64"].Reason != sched.ReasonInputs || st["c:amd64"].Status != "BLOCKED" {
		t.Fatalf("%+v", out.Result.Targets)
	}
	if took := time.Since(start); took < time.Second || calls.Load() < 4 {
		t.Fatalf("gave up after %v and %d attempts", took, calls.Load())
	}
}
