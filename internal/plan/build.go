package plan

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/gardenlinux/glbx-ci/internal/glbx"
)

// Config is the substrate-neutral part of the CI configuration.
type Config struct {
	// Arches lists the architectures to build.
	Arches []string `json:"arches"`
	// Labels assigns hard worker labels to targets; the first match wins.
	Labels []LabelRule `json:"labels"`
	// Runners lists the configured runner types.
	Runners []RunnerType `json:"runners"`
	// MatrixLimit caps every runner type (GitHub: 256).
	MatrixLimit int `json:"matrix_limit"`
}

// Validate checks the configuration.
func (c *Config) Validate() error {
	if len(c.Arches) == 0 {
		return fmt.Errorf("config: no arches")
	}
	ids := map[string]bool{}
	classes := map[string]bool{}
	for _, r := range c.Runners {
		if r.ID == "" || ids[r.ID] {
			return fmt.Errorf("config: empty or duplicate runner id %q", r.ID)
		}
		ids[r.ID] = true
		cls := r.Arch + "\x00" + r.Label
		if classes[cls] {
			return fmt.Errorf("config: two runner types for (%s, %q)", r.Arch, r.Label)
		}
		classes[cls] = true
		if r.Arch == "" {
			return fmt.Errorf("config: runner %s has no arch", r.ID)
		}
	}
	for _, l := range c.Labels {
		if l.Match == "" || l.Label == "" {
			return fmt.Errorf("config: label rule needs match and label")
		}
	}
	return nil
}

// Build merges per-arch graph exports into one plan. Targets keep each arch's
// glbx stable topological order, arches in configuration order. Cached state
// comes from each export's builtStatus.
func Build(cfg *Config, graphs map[string]*glbx.Graph) (*Plan, []string, error) {
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	var warnings []string
	p := &Plan{Version: Version, Arches: append([]string(nil), cfg.Arches...)}
	index := map[string]int{}
	for _, arch := range cfg.Arches {
		g, ok := graphs[arch]
		if !ok {
			return nil, nil, fmt.Errorf("no graph for arch %s", arch)
		}
		for _, n := range g.Nodes {
			if _, dup := index[n.Key]; dup {
				return nil, nil, fmt.Errorf("target %s appears in more than one arch graph", n.Key)
			}
			t := Target{Key: n.Key, Name: n.ShortName, Group: n.GroupKey, Arch: n.Arch, Type: keyType(n.Key)}
			if t.Arch == "" {
				t.Arch = arch
			}
			if g.BuiltStatus != nil {
				t.Cached = g.BuiltStatus[n.Key]
			}
			for _, r := range cfg.Labels {
				if r.Matches(n.Key) {
					t.Label = r.Label
					break
				}
			}
			index[n.Key] = len(p.Targets)
			p.Targets = append(p.Targets, t)
		}
	}
	for _, arch := range cfg.Arches {
		for _, e := range graphs[arch].Edges {
			from, ok1 := index[e.From]
			to, ok2 := index[e.To]
			if !ok1 || !ok2 {
				return nil, nil, fmt.Errorf("edge %s -> %s references an unknown node", e.From, e.To)
			}
			p.Targets[to].Deps = append(p.Targets[to].Deps, from)
		}
	}
	for i := range p.Targets {
		d := p.Targets[i].Deps
		sort.Ints(d)
		p.Targets[i].Deps = dedup(d)
	}
	if _, err := TopoOrder(p.Targets); err != nil {
		return nil, nil, err
	}

	// A cached target whose dependency is not cached is inconsistent with
	// glbx identity semantics (an identity folds its dependencies'), unless a
	// dependency's map alias was garbage-collected from the store. Keep the
	// target cached (it is satisfied) but warn.
	for _, t := range p.Targets {
		if !t.Cached {
			continue
		}
		for _, d := range t.Deps {
			if !p.Targets[d].Cached {
				warnings = append(warnings, fmt.Sprintf("%s is cached but its dependency %s is not", t.Key, p.Targets[d].Key))
				break
			}
		}
	}

	// Flag residual targets no runner type can execute.
	for i := range p.Targets {
		t := &p.Targets[i]
		if t.Cached {
			continue
		}
		ok := false
		onlySpecialized := true
		for _, r := range cfg.Runners {
			if Eligible(t, r.Arch, r.Label) {
				ok = true
				if r.Label == "" {
					onlySpecialized = false
				}
			}
		}
		if !ok {
			t.Unschedulable = true
			warnings = append(warnings, fmt.Sprintf("no runner type can build %s (arch %s, label %q)", t.Key, t.Arch, t.Label))
		} else if t.Label == "" && onlySpecialized {
			warnings = append(warnings, fmt.Sprintf("%s can only be built by specialized runners, which retire once their mandatory work is assigned", t.Key))
		}
	}

	limit := cfg.MatrixLimit
	if limit <= 0 {
		limit = 256
	}
	hasDefault := map[string]bool{}
	for _, r := range cfg.Runners {
		if r.Label == "" {
			hasDefault[r.Arch] = true
		}
	}
	for _, r := range cfg.Runners {
		rt := r
		rt.Capacity = Capacity(p.Targets, rt.Arch, rt.Label, rt.Label != "" && !hasDefault[rt.Arch])
		rt.Matrix = Workers(rt.Capacity)
		if rt.Matrix > limit {
			rt.Matrix = limit
		}
		if rt.Max > 0 && rt.Matrix > rt.Max {
			rt.Matrix = rt.Max
		}
		p.RunnerTypes = append(p.RunnerTypes, rt)
	}
	return p, warnings, nil
}

func keyType(key string) string {
	t, _, _ := strings.Cut(key, ":")
	return t
}

func dedup(s []int) []int {
	if len(s) < 2 {
		return s
	}
	out := s[:1]
	for _, v := range s[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}

// Counts summarizes the plan.
type Counts struct {
	Targets  int
	Cached   int
	Residual int
}

// Count returns basic plan statistics.
func (p *Plan) Count() Counts {
	c := Counts{Targets: len(p.Targets)}
	for _, t := range p.Targets {
		if t.Cached {
			c.Cached++
		}
	}
	c.Residual = c.Targets - c.Cached
	return c
}

// Workers is the number of workers provisioned for a runner type of maximum
// structural parallelism p: ceil(sqrt(p)), before the matrix limit and the
// type's max. P(r) is only an upper bound on concurrency; the greedy
// scheduler rarely reaches it for long, and every worker costs a runner
// start (setup, binary download) even if it is retired almost immediately.
// The square root keeps small graphs fully parallel (p <= 1 gives p) while
// growing sublinearly for wide ones.
func Workers(p int) int {
	if p <= 0 {
		return 0
	}
	w := int(math.Sqrt(float64(p)))
	for w*w < p {
		w++
	}
	for w > 1 && (w-1)*(w-1) >= p {
		w--
	}
	return w
}
