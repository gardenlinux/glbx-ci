// Command glbx-ci-gha is the GitHub Actions adapter of glbx-ci:
//
//	glbx-ci-gha setup          evaluate the graph, build the plan, create the session
//	glbx-ci-gha login          obtain a run token for a later job (OIDC exchange)
//	glbx-ci-gha check-attempt  reject partial reruns ("Re-run failed jobs")
//	glbx-ci-gha job-url        find this job's log URL for the UI
//	glbx-ci-gha report         write the step summary and decide the final check
//
// It is provider glue only; the core binaries do not depend on GitHub.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/cliutil"
	"github.com/gardenlinux/glbx-ci/internal/gha"
	"github.com/gardenlinux/glbx-ci/internal/glbx"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: glbx-ci-gha <setup|login|check-attempt|job-url|report|version> [flags]")
		os.Exit(2)
	}
	ctx, stop := cliutil.SignalContext()
	defer stop()
	cmds := map[string]func(context.Context, []string) error{
		"setup": setup, "login": login, "check-attempt": checkAttempt, "job-url": jobURL, "report": report,
		"version": func(context.Context, []string) error { fmt.Println(cliutil.Version); return nil },
	}
	f, ok := cmds[os.Args[1]]
	if !ok {
		fmt.Fprintf(os.Stderr, "glbx-ci-gha: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
	if err := f(ctx, os.Args[2:]); err != nil {
		gha.Annotate(os.Stdout, "error", err.Error())
		os.Exit(1)
	}
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

func setup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-gha setup [flags]", "Runs the setup job: graph/cache evaluation, plan, capacity matrices, run ID, authentication and session creation.")
	config := fs.String("config", ".github/glbx-ci.json", "glbx-ci configuration")
	planFile := fs.String("plan", "plan.json", "plan output file")
	rdzv := fs.String("rdzv", os.Getenv("GLBX_CI_RDZV_URL"), "rendezvous URL ($GLBX_CI_RDZV_URL)")
	ui := fs.String("ui", os.Getenv("GLBX_CI_UI_URL"), "frontend URL ($GLBX_CI_UI_URL)")
	audience := fs.String("audience", auth.DefaultAudience, "OIDC audience")
	glbxPath := fs.String("glbx", "glbx", "glbx executable")
	confDir := fs.String("conf-dir", "", "glbx configuration directory")
	stub := fs.String("stub", "", "exec_env_stub path")
	fs.Parse(args)
	cli := &glbx.CLI{Path: *glbxPath, ConfDir: *confDir, Stub: *stub, Stdout: os.Stderr, Stderr: os.Stderr}
	res, err := gha.Setup(ctx, gha.SetupOptions{
		ConfigFile: *config, PlanFile: *planFile, RdzvURL: *rdzv, UIURL: *ui, Audience: *audience,
		AdminToken: os.Getenv("GLBX_CI_ADMIN_TOKEN"), CLI: cli, HTTP: httpClient, Out: os.Stdout,
	})
	if err != nil {
		return err
	}
	n := res.Plan.Count()
	fmt.Printf("run %s: %d targets, %d cached, %d to build\n", res.RunID, n.Targets, n.Cached, n.Residual)
	for _, rt := range res.Plan.RunnerTypes {
		fmt.Printf("  runner type %-14s arch=%-6s label=%-8q capacity=%-4d workers=%d\n", rt.ID, rt.Arch, rt.Label, rt.Capacity, rt.Matrix)
	}
	if res.UILink != "" {
		fmt.Println("UI:", res.UILink)
	}
	return nil
}

func login(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-gha login --url URL --run ID --role ROLE --env NAME", "Exchanges this job's OIDC identity for a run token and exports it (masked) as $NAME to later steps.")
	url := fs.String("url", "", "service URL")
	run := fs.String("run", "", "run ID")
	role := fs.String("role", "", "role: scheduler or worker")
	envName := fs.String("env", "", "environment variable to export the token as")
	audience := fs.String("audience", auth.DefaultAudience, "OIDC audience")
	optional := fs.Bool("optional", false, "warn instead of failing when the login fails (e.g. the frontend)")
	fs.Parse(args)
	if *url == "" || *run == "" || *role == "" || *envName == "" {
		return fmt.Errorf("login: --url, --run, --role and --env are required")
	}
	tok := os.Getenv("GLBX_CI_ADMIN_TOKEN")
	if tok == "" {
		oidc, err := gha.OIDCToken(ctx, gha.Getenv, httpClient, *audience)
		if err == nil {
			tok, err = gha.Exchange(ctx, httpClient, *url, oidc, *run, *role)
		}
		if err != nil {
			if *optional {
				gha.Annotate(os.Stdout, "warning", "glbx-ci login to "+*url+" failed: "+err.Error())
				return nil
			}
			return err
		}
	}
	gha.Mask(os.Stdout, tok)
	return gha.ExportEnv(gha.Getenv, *envName, tok)
}

func checkAttempt(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check-attempt", flag.ExitOnError)
	expected := fs.String("expected", "", "run attempt recorded by setup")
	fs.Parse(args)
	cur := os.Getenv("GITHUB_RUN_ATTEMPT")
	if *expected == "" || cur == "" {
		return fmt.Errorf("check-attempt: --expected and $GITHUB_RUN_ATTEMPT are required")
	}
	if *expected != cur {
		return fmt.Errorf("this job belongs to run attempt %s, but the glbx-ci run was set up by attempt %s. "+
			"Re-running only failed jobs is not supported: use \"Re-run all jobs\"", cur, *expected)
	}
	return nil
}

func jobURL(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("job-url", flag.ExitOnError)
	output := fs.String("output", "job-url", "step output name")
	fs.Parse(args)
	tok := os.Getenv("GITHUB_TOKEN")
	u, err := gha.JobURL(ctx, gha.Getenv, httpClient, tok)
	if err != nil {
		// Not fatal: the UI then only shows the completion message.
		gha.Annotate(os.Stdout, "warning", "could not determine this job's URL: "+err.Error())
		u = ""
	}
	fmt.Println("job URL:", u)
	if os.Getenv("GITHUB_OUTPUT") == "" {
		return nil
	}
	return gha.SetOutput(gha.Getenv, *output, u)
}

func report(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	cliutil.Usage(fs, "glbx-ci-gha report [flags]", "Writes the step summary and fails unless every target is cached or built and no infrastructure job failed.")
	resultFile := fs.String("result", "result.json", "scheduler result file (may be missing)")
	needs := fs.String("needs", os.Getenv("GLBX_CI_NEEDS"), "JSON of the needs context (toJSON(needs)); default $GLBX_CI_NEEDS")
	workers := fs.String("worker-jobs", "", "comma-separated job IDs of the worker matrices")
	uiLink := fs.String("ui-link", "", "run link in the frontend")
	title := fs.String("title", "Garden Linux build results", "summary heading")
	fs.Parse(args)
	in := gha.ReportInput{Title: *title, UILink: *uiLink, Needs: map[string]gha.JobResult{}, Workers: map[string]bool{}}
	if *needs != "" {
		var raw map[string]struct {
			Result string `json:"result"`
		}
		if err := json.Unmarshal([]byte(*needs), &raw); err != nil {
			return fmt.Errorf("--needs: %w", err)
		}
		for k, v := range raw {
			in.Needs[k] = gha.JobResult{Result: v.Result}
		}
	}
	for _, w := range strings.Split(*workers, ",") {
		if w = strings.TrimSpace(w); w != "" {
			in.Workers[w] = true
		}
	}
	r, err := gha.LoadResult(*resultFile)
	if err != nil {
		gha.Annotate(os.Stdout, "warning", "unreadable result: "+err.Error())
	}
	in.Result = r
	o := gha.Report(in)
	if os.Getenv("GITHUB_STEP_SUMMARY") != "" {
		if err := gha.AppendSummary(gha.Getenv, o.Markdown); err != nil {
			return err
		}
	} else {
		fmt.Print(o.Markdown)
	}
	if !o.Success {
		return fmt.Errorf("build failed: %s", strings.Join(o.Problems, "; "))
	}
	fmt.Println("all targets cached or built successfully")
	return nil
}
