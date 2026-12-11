// Package plan defines the immutable build plan setup hands to the scheduler,
// its construction from glbx graph exports, and the runner-type capacity
// analysis.
package plan

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"time"
)

// Version is the plan file format version.
const Version = 1

// RunMetadata is provider metadata shown in the UI and summaries. It is
// separate from the core run identity.
type RunMetadata struct {
	Provider      string `json:"provider,omitempty"` // e.g. "github-actions"
	Repository    string `json:"repository,omitempty"`
	RepositoryURL string `json:"repository_url,omitempty"`
	Event         string `json:"event,omitempty"` // push, pull_request, workflow_dispatch, ...
	Ref           string `json:"ref,omitempty"`   // branch or tag name
	RefURL        string `json:"ref_url,omitempty"`
	PRNumber      int    `json:"pr_number,omitempty"`
	PRURL         string `json:"pr_url,omitempty"`
	Commit        string `json:"commit,omitempty"`
	CommitURL     string `json:"commit_url,omitempty"`
	RunNumber     int    `json:"run_number,omitempty"`
	RunURL        string `json:"run_url,omitempty"`
	ProviderRunID string `json:"provider_run_id,omitempty"`
	RunAttempt    int    `json:"run_attempt,omitempty"`
	// Registry is the shared object store, e.g. ghcr.io/owner/repo/objstore.
	Registry string `json:"registry,omitempty"`
}

// Target is one concrete graph node.
type Target struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Group string `json:"group"`
	// Type is the artifact kind (the Key's first segment).
	Type string `json:"type"`
	// Arch is the target architecture; empty means architecture-neutral.
	Arch string `json:"arch,omitempty"`
	// Label is the hard required worker label; empty means none.
	Label string `json:"label,omitempty"`
	// Deps are indices of the targets this one depends on.
	Deps []int `json:"deps,omitempty"`
	// Cached means already satisfied by the shared store at setup.
	Cached bool `json:"cached,omitempty"`
	// Unschedulable means no configured runner type can execute the target.
	Unschedulable bool `json:"unschedulable,omitempty"`
}

// RunnerType is a configured (architecture, label) worker class.
type RunnerType struct {
	ID     string `json:"id"`
	Arch   string `json:"arch"`
	Label  string `json:"label"`
	RunsOn string `json:"runs_on"`
	// Max caps the matrix size for this type (0 = only the provider limit).
	Max int `json:"max,omitempty"`
	// Capacity is P(r), the computed maximum structural concurrency.
	Capacity int `json:"capacity"`
	// Matrix is the number of workers to provision: ceil(sqrt(P(r))), capped
	// by the matrix limit and Max.
	Matrix int `json:"matrix"`
}

// Plan is the immutable build plan of one run.
type Plan struct {
	Version     int          `json:"version"`
	RunID       string       `json:"run_id"`
	CreatedAt   time.Time    `json:"created_at"`
	Metadata    RunMetadata  `json:"metadata"`
	Arches      []string     `json:"arches"`
	Targets     []Target     `json:"targets"`
	RunnerTypes []RunnerType `json:"runner_types"`
}

// Load reads and validates a plan file.
func Load(p string) (*Plan, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var pl Plan
	if err := json.Unmarshal(b, &pl); err != nil {
		return nil, fmt.Errorf("plan %s: %w", p, err)
	}
	if err := pl.Validate(); err != nil {
		return nil, fmt.Errorf("plan %s: %w", p, err)
	}
	return &pl, nil
}

// Save writes the plan as JSON.
func (p *Plan) Save(file string) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o644)
}

// Validate checks structural invariants: version, unique keys, in-range
// acyclic dependencies.
func (p *Plan) Validate() error {
	if p.Version != Version {
		return fmt.Errorf("unsupported plan version %d", p.Version)
	}
	seen := make(map[string]bool, len(p.Targets))
	for i, t := range p.Targets {
		if t.Key == "" || seen[t.Key] {
			return fmt.Errorf("target %d: empty or duplicate key %q", i, t.Key)
		}
		seen[t.Key] = true
		for _, d := range t.Deps {
			if d < 0 || d >= len(p.Targets) || d == i {
				return fmt.Errorf("target %s: invalid dependency index %d", t.Key, d)
			}
		}
	}
	if _, err := TopoOrder(p.Targets); err != nil {
		return err
	}
	return nil
}

// TopoOrder returns a topological order of the targets (dependencies first),
// preferring lower indices, or an error on a cycle.
func TopoOrder(ts []Target) ([]int, error) {
	indeg := make([]int, len(ts))
	succ := make([][]int, len(ts))
	for i, t := range ts {
		for _, d := range t.Deps {
			succ[d] = append(succ[d], i)
			indeg[i]++
		}
	}
	// A simple index-ordered queue keeps the order deterministic.
	h := &intHeap{}
	for i := range ts {
		if indeg[i] == 0 {
			h.push(i)
		}
	}
	order := make([]int, 0, len(ts))
	for h.len() > 0 {
		n := h.pop()
		order = append(order, n)
		for _, s := range succ[n] {
			indeg[s]--
			if indeg[s] == 0 {
				h.push(s)
			}
		}
	}
	if len(order) != len(ts) {
		return nil, fmt.Errorf("dependency cycle among targets")
	}
	return order, nil
}

// Eligible is the hard placement predicate.
func Eligible(t *Target, arch, label string) bool {
	return (t.Arch == "" || t.Arch == arch) && (t.Label == "" || t.Label == label)
}

// LabelRule assigns a required worker label to matching target keys.
type LabelRule struct {
	// Match is a path.Match pattern over the target Key, e.g.
	// "debian-pkg-build:linux:*".
	Match string `json:"match"`
	Label string `json:"label"`
}

// Matches reports whether the rule applies to key.
func (r LabelRule) Matches(key string) bool {
	ok, _ := path.Match(r.Match, key)
	return ok
}

// intHeap is a minimal min-heap of ints.
type intHeap struct{ a []int }

func (h *intHeap) len() int { return len(h.a) }
func (h *intHeap) push(x int) {
	h.a = append(h.a, x)
	i := len(h.a) - 1
	for i > 0 {
		p := (i - 1) / 2
		if h.a[p] <= h.a[i] {
			break
		}
		h.a[p], h.a[i] = h.a[i], h.a[p]
		i = p
	}
}
func (h *intHeap) pop() int {
	top := h.a[0]
	last := len(h.a) - 1
	h.a[0] = h.a[last]
	h.a = h.a[:last]
	i := 0
	for {
		l, r, m := 2*i+1, 2*i+2, i
		if l < len(h.a) && h.a[l] < h.a[m] {
			m = l
		}
		if r < len(h.a) && h.a[r] < h.a[m] {
			m = r
		}
		if m == i {
			break
		}
		h.a[m], h.a[i] = h.a[i], h.a[m]
		i = m
	}
	return top
}
