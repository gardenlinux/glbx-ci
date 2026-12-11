package gha

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/glbx"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/rdzvclient"
)

// SetupOptions configures the setup job.
type SetupOptions struct {
	ConfigFile string // .github/glbx-ci.json
	PlanFile   string // output
	RdzvURL    string
	UIURL      string
	Audience   string
	// AdminToken, when set, replaces the OIDC exchange (local testing and
	// self-hosted setups with static credentials).
	AdminToken string
	CLI        *glbx.CLI
	Env        Env
	HTTP       *http.Client
	Out        io.Writer // workflow commands / human output
	// Graphs, when non-nil, replaces the glbx graph evaluation (tests).
	Graphs map[string]*glbx.Graph
}

// SetupResult is what setup produced.
type SetupResult struct {
	Plan     *plan.Plan
	RunID    string
	UILink   string
	Warnings []string
}

// LoadConfig reads the substrate-neutral CI configuration.
func LoadConfig(path string) (*plan.Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c plan.Config
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, c.Validate()
}

// RunLink is the stable frontend URL of a run.
func RunLink(uiURL, run string) string {
	if uiURL == "" {
		return ""
	}
	return strings.TrimRight(uiURL, "/") + "/#" + run
}

// Setup evaluates the graph against the shared store, builds the plan,
// authenticates to both services, creates the empty session and exports the
// outputs downstream jobs need.
func Setup(ctx context.Context, o SetupOptions) (*SetupResult, error) {
	env := o.Env
	if env == nil {
		env = Getenv
	}
	out := o.Out
	if out == nil {
		out = os.Stdout
	}
	cfg, err := LoadConfig(o.ConfigFile)
	if err != nil {
		return nil, err
	}
	if o.RdzvURL == "" {
		return nil, fmt.Errorf("no rendezvous URL configured (repository variable GLBX_CI_RDZV_URL)")
	}
	graphs := o.Graphs
	if graphs == nil {
		if err := o.CLI.CheckInterface(ctx); err != nil {
			return nil, err
		}
		graphs = map[string]*glbx.Graph{}
		for _, arch := range cfg.Arches {
			t := time.Now()
			g, err := o.CLI.Graph(ctx, arch, true)
			if err != nil {
				return nil, fmt.Errorf("graph for %s: %w", arch, err)
			}
			built := 0
			for _, b := range g.BuiltStatus {
				if b {
					built++
				}
			}
			fmt.Fprintf(out, "graph %s: %d targets, %d edges, %d already built (%v)\n", arch, len(g.Nodes), len(g.Edges), built, time.Since(t).Round(time.Millisecond))
			graphs[arch] = g
		}
	}
	p, warnings, err := plan.Build(cfg, graphs)
	if err != nil {
		return nil, err
	}
	p.RunID = NewRunID()
	p.CreatedAt = time.Now().UTC()
	p.Metadata = RunMetadata(env)
	if err := p.Validate(); err != nil {
		return nil, err
	}

	// Authenticate to both services; this binds the run ID to this provider
	// run, so only jobs of this run attempt can later obtain run tokens.
	setupTok := o.AdminToken
	if setupTok == "" {
		oidc, err := OIDCToken(ctx, env, o.HTTP, o.Audience)
		if err != nil {
			return nil, err
		}
		if setupTok, err = Exchange(ctx, o.HTTP, o.RdzvURL, oidc, p.RunID, "setup"); err != nil {
			return nil, err
		}
		if o.UIURL != "" {
			// The UI only records the binding; setup writes no graph.
			if _, err := Exchange(ctx, o.HTTP, o.UIURL, oidc, p.RunID, "setup"); err != nil {
				warnings = append(warnings, fmt.Sprintf("frontend authentication failed (the run continues without UI): %v", err))
			}
		}
	}
	c := rdzvclient.New(o.RdzvURL, p.RunID, setupTok)
	md := map[string]string{
		"repository": p.Metadata.Repository, "provider_run": p.Metadata.ProviderRunID,
		"provider_attempt": strconv.Itoa(p.Metadata.RunAttempt), "commit": p.Metadata.Commit,
	}
	if err := c.CreateSession(ctx, md); err != nil {
		return nil, fmt.Errorf("creating the session: %w", err)
	}
	if err := p.Save(o.PlanFile); err != nil {
		return nil, err
	}

	res := &SetupResult{Plan: p, RunID: p.RunID, UILink: RunLink(o.UIURL, p.RunID), Warnings: warnings}
	if err := exportSetup(env, o, res); err != nil {
		return nil, err
	}
	for _, w := range warnings {
		Annotate(out, "warning", w)
	}
	return res, nil
}

func runsOnJSON(s string) string {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "[") || strings.HasPrefix(t, "{") {
		var v any
		if json.Unmarshal([]byte(t), &v) == nil {
			b, _ := json.Marshal(v)
			return string(b)
		}
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func exportSetup(env Env, o SetupOptions, r *SetupResult) error {
	p := r.Plan
	outputs := [][2]string{
		{"run-id", p.RunID},
		{"run-attempt", strconv.Itoa(p.Metadata.RunAttempt)},
		{"rdzv-url", o.RdzvURL},
		{"ui-url", o.UIURL},
		{"ui-link", r.UILink},
	}
	n := p.Count()
	outputs = append(outputs, [2]string{"residual", strconv.Itoa(n.Residual)})
	for _, rt := range p.RunnerTypes {
		idx := make([]int, rt.Matrix)
		for i := range idx {
			idx[i] = i + 1
		}
		mb, _ := json.Marshal(idx)
		outputs = append(outputs,
			[2]string{rt.ID + "-count", strconv.Itoa(rt.Matrix)},
			[2]string{rt.ID + "-matrix", string(mb)},
			[2]string{rt.ID + "-runs-on", runsOnJSON(rt.RunsOn)},
			[2]string{rt.ID + "-arch", rt.Arch},
			[2]string{rt.ID + "-label", rt.Label},
		)
	}
	if env("GITHUB_OUTPUT") != "" {
		for _, kv := range outputs {
			if err := SetOutput(env, kv[0], kv[1]); err != nil {
				return err
			}
		}
	}
	if env("GITHUB_STEP_SUMMARY") != "" {
		if err := AppendSummary(env, SetupSummary(r)); err != nil {
			return err
		}
	}
	return nil
}

// SetupSummary renders the setup step summary.
func SetupSummary(r *SetupResult) string {
	p := r.Plan
	n := p.Count()
	var b strings.Builder
	b.WriteString("## glbx-ci build\n\n")
	if r.UILink != "" {
		fmt.Fprintf(&b, "[Full graph and logs](%s)\n\n", r.UILink)
	}
	fmt.Fprintf(&b, "Run `%s`: %d targets, %d cached, %d to build.\n\n", p.RunID, n.Targets, n.Cached, n.Residual)
	b.WriteString("| Runner type | Architecture | Label | Max. parallelism | Workers |\n| --- | --- | --- | ---: | ---: |\n")
	rts := append([]plan.RunnerType(nil), p.RunnerTypes...)
	sort.SliceStable(rts, func(i, j int) bool { return rts[i].ID < rts[j].ID })
	for _, rt := range rts {
		label := rt.Label
		if label == "" {
			label = "—"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %d | %d |\n", mdEscape(rt.ID), mdEscape(rt.Arch), mdEscape(label), rt.Capacity, rt.Matrix)
	}
	if len(r.Warnings) > 0 {
		b.WriteString("\n**Warnings**\n\n")
		for i, w := range r.Warnings {
			if i == 50 {
				fmt.Fprintf(&b, "- … %d more\n", len(r.Warnings)-50)
				break
			}
			fmt.Fprintf(&b, "- %s\n", mdEscape(w))
		}
	}
	b.WriteString("\n")
	return b.String()
}

func mdEscape(s string) string {
	return strings.NewReplacer("|", `\|`, "\n", " ", "<", "&lt;", ">", "&gt;").Replace(s)
}
