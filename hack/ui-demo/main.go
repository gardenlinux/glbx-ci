// Command ui-demo publishes a synthetic, in-progress snapshot of a real glbx
// graph to a glbx-ci-ui instance, for visual and load checks of the viewer at
// production scale without running any build. It is a development tool, not
// part of the shipped binaries.
//
// The states are made up but consistent with the graph: a target is only
// successful, running or failed once all of its dependencies are satisfied,
// and every dependent of a failure is blocked. Every executed target points
// at the same log blob (--log); --big-log assigns a different blob to the
// targets whose key contains a substring (e.g. linux=sha256:...).
//
//	glbx graph --format=json --arch amd64 > amd64.json   (per arch)
//	go run ./hack/ui-demo --graph amd64=amd64.json --graph arm64=arm64.json \
//	    --ui http://127.0.0.1:18081 --token "$ADMIN" --log 127.0.0.1:5000/repo@sha256:...
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/cliutil"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
	"github.com/gardenlinux/glbx-ci/internal/ui"
)

func parseRef(s string) (*protocol.LogRef, error) {
	at := strings.LastIndex(s, "@")
	slash := strings.Index(s, "/")
	if at < 0 || slash < 0 || slash > at {
		return nil, fmt.Errorf("log ref %q: want registry/repository@sha256:...", s)
	}
	return &protocol.LogRef{Registry: s[:slash], Repository: s[slash+1 : at], Digest: s[at+1:]}, nil
}

func main() {
	var graphs, bigLogs cliutil.Strings
	flag.Var(&graphs, "graph", "arch=file of a `glbx graph --format=json` export (repeatable)")
	flag.Var(&bigLogs, "big-log", "substring=registry/repo@digest log override (repeatable)")
	uiURL := flag.String("ui", "http://127.0.0.1:18081", "glbx-ci-ui base URL")
	token := flag.String("token", os.Getenv("GLBX_CI_ADMIN_TOKEN"), "UI token (admin)")
	runID := flag.String("run", "", "run ID (default: random)")
	logRef := flag.String("log", "", "registry/repository@digest of the log blob used for executed targets")
	seed := flag.Int64("seed", 1, "random seed")
	cachedFrac := flag.Float64("cached", 0.5, "fraction of targets already cached")
	doneFrac := flag.Float64("done", 0.45, "probability that a ready target has finished")
	runFrac := flag.Float64("running", 0.08, "probability that a ready, unfinished target is running")
	failFrac := flag.Float64("fail", 0.01, "probability that a finished target failed")
	finished := flag.Bool("finished", false, "mark the run finished")
	flag.Parse()

	r := rand.New(rand.NewSource(*seed))
	cfg := &plan.Config{}
	gs := map[string]*glbx.Graph{}
	for _, g := range graphs {
		arch, file, ok := strings.Cut(g, "=")
		if !ok {
			fail(fmt.Errorf("--graph %q: want arch=file", g))
		}
		b, err := os.ReadFile(file)
		fail(err)
		var gr glbx.Graph
		fail(json.Unmarshal(b, &gr))
		gs[arch] = &gr
		cfg.Arches = append(cfg.Arches, arch)
	}
	p, _, err := plan.Build(cfg, gs)
	fail(err)
	if *runID == "" {
		*runID = fmt.Sprintf("demo-%d", time.Now().Unix())
	}
	p.RunID = *runID
	p.Metadata = plan.RunMetadata{Provider: "github-actions", Repository: "gardenlinux/glbf-staging",
		RepositoryURL: "https://github.com/gardenlinux/glbf-staging", Event: "push", Ref: "gl-packages",
		RefURL: "https://github.com/gardenlinux/glbf-staging/tree/gl-packages", Commit: "96c2b4a5",
		CommitURL: "https://github.com/gardenlinux/glbf-staging/commit/96c2b4a5", RunNumber: 4242,
		RunURL: "https://github.com/gardenlinux/glbf-staging/actions/runs/1"}
	t0 := time.Now()
	g := snapshot.BuildGraph(p)
	fmt.Fprintf(os.Stderr, "layout of %d nodes, %d edges: %s\n", len(g.Nodes), len(g.Edges), time.Since(t0).Round(time.Millisecond))

	var defLog *protocol.LogRef
	if *logRef != "" {
		defLog, err = parseRef(*logRef)
		fail(err)
	}
	overrides := map[string]*protocol.LogRef{}
	for _, o := range bigLogs {
		sub, ref, ok := strings.Cut(o, "=")
		if !ok {
			fail(fmt.Errorf("--big-log %q: want substring=ref", o))
		}
		lr, err := parseRef(ref)
		fail(err)
		overrides[sub] = lr
	}
	logFor := func(key string) *protocol.LogRef {
		for sub, lr := range overrides {
			if strings.Contains(key, sub) {
				return lr
			}
		}
		return defLog
	}

	order, err := plan.TopoOrder(p.Targets)
	fail(err)
	n := len(p.Targets)
	// Targets with a log override and all their dependencies are forced to
	// have finished, so that the override is actually viewable.
	forced := make([]bool, n)
	var force func(int)
	force = func(i int) {
		if forced[i] {
			return
		}
		forced[i] = true
		for _, d := range p.Targets[i].Deps {
			force(d)
		}
	}
	for i, t := range p.Targets {
		for sub := range overrides {
			if strings.Contains(t.Key, sub) {
				force(i)
			}
		}
	}
	now := time.Now().UTC()
	start := now.Add(-47 * time.Minute)
	s := &snapshot.Snapshot{Schema: snapshot.Schema, RunID: p.RunID, Revision: time.Now().Unix(), GeneratedAt: now,
		StartedAt: start, Result: snapshot.ResultRunning, Metadata: p.Metadata, Graph: g,
		States: make([]string, n), Stages: make([][3]string, n), Details: map[string]*snapshot.Detail{}, Workers: 40}
	ok := func(i int) bool { st := s.States[i]; return st == snapshot.StateCached || st == snapshot.StateSuccess }
	at := func(d time.Duration) *time.Time { t := start.Add(d); return &t }
	for _, i := range order {
		t := p.Targets[i]
		ready, blockedBy := true, ""
		for _, d := range t.Deps {
			switch s.States[d] {
			case snapshot.StateFailure, snapshot.StateBlocked:
				if blockedBy == "" {
					blockedBy = p.Targets[d].Key
				}
			}
			if !ok(d) {
				ready = false
			}
		}
		allCachedDeps := true
		for _, d := range t.Deps {
			if s.States[d] != snapshot.StateCached {
				allCachedDeps = false
			}
		}
		det := &snapshot.Detail{Worker: fmt.Sprintf("%s-%d", t.Arch, 1+r.Intn(20)), WorkerArch: t.Arch, WorkerLabel: t.Label}
		begin := time.Duration(r.Intn(40)) * time.Minute
		switch {
		case logFor(t.Key) != defLog:
			// executed, finished below
		case blockedBy != "":
			s.States[i] = snapshot.StateBlocked
			s.Details[fmt.Sprint(i)] = &snapshot.Detail{Status: "BLOCKED", BlockedBy: blockedBy}
			continue
		case ready && allCachedDeps && r.Float64() < *cachedFrac:
			s.States[i] = snapshot.StateCached
			continue
		case !ready:
			s.States[i] = snapshot.StatePending
			continue
		}
		x := r.Float64()
		if forced[i] {
			x = -1
		}
		switch {
		case x < *doneFrac:
			det.Timing = protocol.Timing{StartedAt: at(begin), BuildStarted: at(begin), RebuildStarted: at(begin + 3*time.Minute),
				PublishStarted: at(begin + 6*time.Minute), FinishedAt: at(begin + 7*time.Minute)}
			if x >= 0 && r.Float64() < *failFrac {
				s.States[i] = snapshot.StateFailure
				det.Status, det.Reason = "FAILED", "build failed"
				det.Message = "dpkg-buildpackage: error: debian/rules build subprocess returned exit status 2"
				det.Logs.Build = logFor(t.Key)
				s.Stages[i] = [3]string{snapshot.StageFailure, snapshot.StageNotStarted, snapshot.StageNotStarted}
			} else {
				s.States[i] = snapshot.StateSuccess
				det.Status = "SUCCESS"
				det.Manifest = fmt.Sprintf("%016x%016x%016x%016x", r.Uint64(), r.Uint64(), r.Uint64(), r.Uint64())
				det.Logs.Build, det.Logs.Rebuild = logFor(t.Key), logFor(t.Key)
				s.Stages[i] = [3]string{snapshot.StageSuccess, snapshot.StageSuccess, snapshot.StageSuccess}
			}
		case x < *doneFrac+(1-*doneFrac)**runFrac:
			s.States[i] = snapshot.StateRunning
			det.Status = "RUNNING"
			det.JobURL = "https://github.com/gardenlinux/glbf-staging/actions/runs/1/job/2"
			det.Timing = protocol.Timing{StartedAt: at(begin), BuildStarted: at(begin)}
			if r.Intn(2) == 0 {
				det.Logs.Build = logFor(t.Key)
				det.Timing.RebuildStarted = at(begin + 3*time.Minute)
				s.Stages[i] = [3]string{snapshot.StageSuccess, snapshot.StageRunning, snapshot.StageNotStarted}
			} else {
				s.Stages[i] = [3]string{snapshot.StageRunning, snapshot.StageNotStarted, snapshot.StageNotStarted}
			}
		default:
			s.States[i] = snapshot.StatePending
			continue
		}
		s.Details[fmt.Sprint(i)] = det
	}
	for _, st := range s.States {
		s.Counts.Total++
		switch st {
		case snapshot.StateCached:
			s.Counts.Cached++
		case snapshot.StateSuccess:
			s.Counts.Success++
		case snapshot.StateFailure:
			s.Counts.Failed++
		case snapshot.StateBlocked:
			s.Counts.Blocked++
		case snapshot.StateRunning:
			s.Counts.Running++
		case snapshot.StatePending:
			s.Counts.Pending++
		}
	}
	if *finished {
		s.Finished, s.Result = true, snapshot.ResultFailure
		s.FinishedAt = &now
	}
	fail(s.Validate())
	fail(ui.NewClient(*uiURL, *token).PutSnapshot(context.Background(), s))
	fmt.Printf("%s/#%s\n", strings.TrimRight(*uiURL, "/"), p.RunID)
	fmt.Fprintf(os.Stderr, "%+v\n", s.Counts)
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "ui-demo:", err)
		os.Exit(1)
	}
}
