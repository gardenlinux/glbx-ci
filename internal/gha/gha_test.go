package gha

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/rdzv"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
	"github.com/gardenlinux/glbx-ci/internal/sched"
)

func fakeEnv(t *testing.T, extra map[string]string) (Env, string) {
	dir := t.TempDir()
	vals := map[string]string{
		"GITHUB_OUTPUT": filepath.Join(dir, "out"), "GITHUB_STEP_SUMMARY": filepath.Join(dir, "summary"), "GITHUB_ENV": filepath.Join(dir, "env"),
		"GITHUB_REPOSITORY": "gardenlinux/glbf-staging", "GITHUB_RUN_ID": "123", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_RUN_NUMBER": "77",
		"GITHUB_SHA": "abcdef1234567890", "GITHUB_REF_NAME": "main", "GITHUB_EVENT_NAME": "push", "GLBX_REGISTRY": "ghcr.io/gardenlinux/glbf-staging/objstore",
	}
	for k, v := range extra {
		vals[k] = v
	}
	return func(k string) string { return vals[k] }, dir
}

// readOutputs parses a heredoc-style command file.
func readOutputs(t *testing.T, path string) map[string]string {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	lines := strings.Split(string(b), "\n")
	for i := 0; i < len(lines); i++ {
		name, delim, ok := strings.Cut(lines[i], "<<")
		if !ok {
			continue
		}
		var val []string
		for i++; i < len(lines) && lines[i] != delim; i++ {
			val = append(val, lines[i])
		}
		out[name] = strings.Join(val, "\n")
	}
	return out
}

func TestSetup(t *testing.T) {
	st := rdzv.NewStore(rdzv.DefaultConfig())
	signer, _ := auth.NewSigner("rdzv", auth.RandomKey())
	hs := httptest.NewServer((&rdzv.Server{Store: st, Auth: &auth.Authenticator{Signer: signer, Static: []string{"admin"}}}).Handler())
	defer hs.Close()
	env, dir := fakeEnv(t, nil)
	cfg := filepath.Join(dir, "glbx-ci.json")
	os.WriteFile(cfg, []byte(`{"arches":["amd64","arm64"],"labels":[{"match":"debian-pkg-build:linux:*","label":"large"}],
	 "runners":[{"id":"amd64","arch":"amd64","runs_on":"ubuntu-latest"},{"id":"arm64","arch":"arm64","runs_on":"ubuntu-24.04-arm"},
	 {"id":"amd64-large","arch":"amd64","label":"large","runs_on":"[\"self-hosted\",\"big\"]","max":4},{"id":"arm64-large","arch":"arm64","label":"large","runs_on":"x"}]}`), 0o644)
	graphs := map[string]*glbx.Graph{}
	for _, arch := range []string{"amd64", "arm64"} {
		g := &glbx.Graph{BuiltStatus: map[string]bool{}}
		for _, n := range []string{"a", "b", "c", "linux"} {
			g.Nodes = append(g.Nodes, glbx.Node{Key: "debian-pkg-build:" + n + ":" + arch, ShortName: n, GroupKey: n, Arch: arch})
		}
		g.Edges = []glbx.Edge{{From: "debian-pkg-build:a:" + arch, To: "debian-pkg-build:linux:" + arch}}
		g.BuiltStatus["debian-pkg-build:c:"+arch] = true
		if arch == "arm64" {
			g.BuiltStatus["debian-pkg-build:linux:arm64"] = true
			g.BuiltStatus["debian-pkg-build:a:arm64"] = true
		}
		graphs[arch] = g
	}
	res, err := Setup(context.Background(), SetupOptions{ConfigFile: cfg, PlanFile: filepath.Join(dir, "plan.json"), RdzvURL: hs.URL,
		UIURL: "https://ci.example/", AdminToken: "admin", Env: env, Graphs: graphs, Out: os.Stderr})
	if err != nil {
		t.Fatal(err)
	}
	outs := readOutputs(t, env("GITHUB_OUTPUT"))
	if outs["run-id"] != res.RunID || outs["run-attempt"] != "2" || outs["ui-link"] != "https://ci.example/#"+res.RunID {
		t.Fatalf("outputs %v", outs)
	}
	// amd64: a, b (default; linux is large but a is its prerequisite) -> width 2
	if outs["amd64-count"] != "2" || outs["amd64-matrix"] != "[1,2]" || outs["amd64-runs-on"] != `"ubuntu-latest"` {
		t.Fatalf("amd64 %q %q %q", outs["amd64-count"], outs["amd64-matrix"], outs["amd64-runs-on"])
	}
	// amd64 large: only linux requires it -> 1 (unlabeled work is budgeted to the default type).
	if outs["amd64-large-count"] != "1" || outs["amd64-large-runs-on"] != `["self-hosted","big"]` {
		t.Fatalf("amd64-large %q %q", outs["amd64-large-count"], outs["amd64-large-runs-on"])
	}
	// arm64 large: linux:arm64 is cached -> no mandatory work -> 0.
	if outs["arm64-large-count"] != "0" || outs["arm64-large-matrix"] != "[]" {
		t.Fatalf("arm64-large %q %q", outs["arm64-large-count"], outs["arm64-large-matrix"])
	}
	// The session exists and the plan is complete.
	if _, err := rdzvclient.New(hs.URL, res.RunID, "admin").Session(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res.Plan.Metadata.CommitURL != "https://github.com/gardenlinux/glbf-staging/commit/abcdef1234567890" ||
		res.Plan.Metadata.RunURL != "https://github.com/gardenlinux/glbf-staging/actions/runs/123/attempts/2" {
		t.Fatalf("metadata %+v", res.Plan.Metadata)
	}
	sum, _ := os.ReadFile(env("GITHUB_STEP_SUMMARY"))
	if !strings.Contains(string(sum), "[Full graph and logs](https://ci.example/#"+res.RunID+")") {
		t.Fatalf("summary %s", sum)
	}
}

func TestPullRequestMetadata(t *testing.T) {
	dir := t.TempDir()
	ev := filepath.Join(dir, "event.json")
	os.WriteFile(ev, []byte(`{"pull_request":{"number":42,"html_url":"https://github.com/o/r/pull/42","head":{"ref":"feature","sha":"ffff"}}}`), 0o644)
	env, _ := fakeEnv(t, map[string]string{"GITHUB_EVENT_PATH": ev, "GITHUB_EVENT_NAME": "pull_request", "GITHUB_REPOSITORY": "o/r"})
	m := RunMetadata(env)
	if m.PRNumber != 42 || m.Commit != "ffff" || m.Ref != "feature" || m.RefURL != "" || m.PRURL == "" {
		t.Fatalf("%+v", m)
	}
}

func TestOIDCAndExchange(t *testing.T) {
	var gotAud string
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oidc":
			if r.Header.Get("Authorization") != "Bearer reqtok" {
				w.WriteHeader(401)
				return
			}
			gotAud = r.URL.Query().Get("audience")
			json.NewEncoder(w).Encode(map[string]string{"value": "jwt"})
		case "/v1/auth/exchange":
			var req map[string]string
			json.NewDecoder(r.Body).Decode(&req)
			if req["oidc_token"] != "jwt" || req["role"] != "worker" || req["run_id"] != "run1" {
				w.WriteHeader(403)
				json.NewEncoder(w).Encode(map[string]string{"error": "nope"})
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"token": "gci1.x.y"})
		}
	}))
	defer hs.Close()
	env, _ := fakeEnv(t, map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": hs.URL + "/oidc?api-version=2.0", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "reqtok"})
	ctx := context.Background()
	jwt, err := OIDCToken(ctx, env, nil, "glbx-ci")
	if err != nil || jwt != "jwt" || gotAud != "glbx-ci" {
		t.Fatal(jwt, err, gotAud)
	}
	tok, err := Exchange(ctx, nil, hs.URL, jwt, "run1", "worker")
	if err != nil || tok != "gci1.x.y" {
		t.Fatal(tok, err)
	}
	if _, err := Exchange(ctx, nil, hs.URL, jwt, "run1", "scheduler"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatal(err)
	}
	if err := ExportEnv(env, "GLBX_CI_RDZV_TOKEN", tok); err != nil {
		t.Fatal(err)
	}
	if readOutputs(t, env("GITHUB_ENV"))["GLBX_CI_RDZV_TOKEN"] != tok {
		t.Fatal("env export")
	}
}

func TestJobURL(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/gardenlinux/glbf-staging/actions/runs/123/attempts/2/jobs" || r.Header.Get("Authorization") != "Bearer ghs" {
			w.WriteHeader(404)
			return
		}
		jobs := []map[string]string{{"status": "completed", "runner_name": "GitHub Actions 7", "html_url": "old"}}
		if r.URL.Query().Get("page") == "2" {
			jobs = []map[string]string{{"status": "in_progress", "runner_name": "GitHub Actions 7", "html_url": "https://github.com/x/job/9"}}
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": 150, "jobs": jobs})
	}))
	defer hs.Close()
	env, _ := fakeEnv(t, map[string]string{"GITHUB_API_URL": hs.URL, "RUNNER_NAME": "GitHub Actions 7"})
	u, err := JobURL(context.Background(), env, nil, "ghs")
	if err != nil || u != "https://github.com/x/job/9" {
		t.Fatal(u, err)
	}
}

func TestReport(t *testing.T) {
	ok := &sched.Result{Success: true, Counts: sched.Counts{Total: 3, Cached: 2, Successful: 1},
		Targets: []sched.TargetResult{{Key: "a", Status: "CACHED"}, {Key: "b", Status: "CACHED"}, {Key: "c", Status: "SUCCESS"}}}
	needs := map[string]JobResult{"setup": {"success"}, "scheduler": {"success"}, "workers-amd64": {"success"}, "workers-arm64-large": {"skipped"}}
	workers := map[string]bool{"workers-amd64": true, "workers-arm64-large": true}
	o := Report(ReportInput{Result: ok, Needs: needs, Workers: workers, UILink: "https://ci/#r"})
	if !o.Success || !strings.Contains(o.Markdown, "| 2 | 1 | 0 | 0 | 0 |") || !strings.Contains(o.Markdown, "`c` | Success") || strings.Contains(o.Markdown, "`a`") {
		t.Fatalf("ok report:\n%s", o.Markdown)
	}
	// Missing result is never success.
	if o := Report(ReportInput{Needs: needs, Workers: workers}); o.Success {
		t.Fatal("missing result passed")
	}
	// A crashed worker job fails the check even if all targets succeeded.
	needs2 := map[string]JobResult{"scheduler": {"success"}, "workers-amd64": {"failure"}}
	if o := Report(ReportInput{Result: ok, Needs: needs2, Workers: workers}); o.Success || !strings.Contains(o.Markdown, "worker job workers-amd64: failure") {
		t.Fatalf("worker failure:\n%s", o.Markdown)
	}
	// Build failures, ordering and blocked details.
	bad := &sched.Result{Counts: sched.Counts{Failed: 1, Blocked: 1, Successful: 1},
		Targets: []sched.TargetResult{{Key: "z", Status: "SUCCESS"}, {Key: "y", Status: "BLOCKED", BlockedBy: "x"}, {Key: "x", Status: "FAILED", Reason: "build failed"}}}
	o = Report(ReportInput{Result: bad, Needs: needs, Workers: workers})
	if o.Success {
		t.Fatal("failure passed")
	}
	ix, iy, iz := strings.Index(o.Markdown, "`x`"), strings.Index(o.Markdown, "`y`"), strings.Index(o.Markdown, "`z`")
	if !(ix < iy && iy < iz) || !strings.Contains(o.Markdown, "blocked by `x`") {
		t.Fatalf("order:\n%s", o.Markdown)
	}
}
