// Package snapshot defines the presentation-ready run snapshot the scheduler
// publishes to glbx-ci-ui. A snapshot is self-contained and
// completely replaces the previous one for its run. The schema follows the
// viewer's needs: a static graph section (identical for the whole run) plus
// per-target state arrays aligned with the node list and details for targets
// that carry more than a state.
package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/layout"
	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// Schema is the snapshot schema version.
const Schema = 1

// UI target states. Internal states map onto these.
const (
	StateCached  = "cached"
	StateSuccess = "success"
	StateFailure = "failure"
	StateBlocked = "blocked"
	StateRunning = "running"
	StatePending = "pending"
)

// UI stage states.
const (
	StageNotStarted = "not-started"
	StageRunning    = "running"
	StageSuccess    = "success"
	StageFailure    = "failure"
)

// Run-level result.
const (
	ResultRunning = "running"
	ResultSuccess = "success"
	ResultFailure = "failure"
)

// Snapshot is one complete run snapshot.
type Snapshot struct {
	Schema      int              `json:"schema"`
	RunID       string           `json:"run_id"`
	Revision    int64            `json:"revision"`
	GeneratedAt time.Time        `json:"generated_at"`
	StartedAt   time.Time        `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at,omitempty"`
	Finished    bool             `json:"finished"`
	Result      string           `json:"result"`
	Metadata    plan.RunMetadata `json:"metadata"`
	Counts      Counts           `json:"counts"`
	Graph       *Graph           `json:"graph"`
	// States holds the UI state per node index.
	States []string `json:"states"`
	// Stages holds [build, rebuild, publish] per node index for executed
	// targets, or null.
	Stages [][3]string `json:"stages"`
	// Details holds additional information for targets that were executed,
	// failed, or were blocked, keyed by node index (decimal string).
	Details map[string]*Detail `json:"details"`
	// Workers summarizes the worker population seen by the scheduler.
	Workers int `json:"workers"`
}

// Counts are the aggregate target counts. Failure in the UI combines Failed
// and InfraErrors, which are also reported separately.
type Counts struct {
	Total       int `json:"total"`
	Cached      int `json:"cached"`
	Success     int `json:"success"`
	Failed      int `json:"failed"`
	InfraErrors int `json:"infrastructure_errors"`
	Blocked     int `json:"blocked"`
	Running     int `json:"running"`
	Pending     int `json:"pending"`
}

// Graph is the static presentation graph with layout coordinates.
type Graph struct {
	// ID identifies the graph structure (hash of keys and edges), letting
	// clients skip re-processing when only states change.
	ID     string  `json:"id"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	// Nodes are [key, name, group, type, arch, x, y].
	Nodes []Node `json:"nodes"`
	// Edges are [dependency, dependent] node indices.
	Edges [][2]int `json:"edges"`
	// Order is a topological order of node indices (left to right).
	Order []int `json:"order"`
}

// Node is the compact node tuple.
type Node struct {
	Key, Name, Group, Type, Arch string
	X, Y                         float64
}

// MarshalJSON encodes the node as a positional array.
func (n Node) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{n.Key, n.Name, n.Group, n.Type, n.Arch, n.X, n.Y})
}

// UnmarshalJSON decodes the positional array.
func (n *Node) UnmarshalJSON(b []byte) error {
	var a []json.RawMessage
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	if len(a) != 7 {
		return fmt.Errorf("node: expected 7 fields, got %d", len(a))
	}
	for i, dst := range []any{&n.Key, &n.Name, &n.Group, &n.Type, &n.Arch, &n.X, &n.Y} {
		if err := json.Unmarshal(a[i], dst); err != nil {
			return fmt.Errorf("node field %d: %w", i, err)
		}
	}
	return nil
}

// Detail describes one target beyond its state.
type Detail struct {
	// Status is the scheduler state (e.g. "ERROR", "FAILED").
	Status string `json:"status"`
	// Infra marks infrastructure errors (as opposed to build failures).
	Infra  bool   `json:"infra,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Message is an optional longer diagnostic.
	Message string `json:"message,omitempty"`
	// BlockedBy is the key of the unsatisfiable dependency.
	BlockedBy   string `json:"blocked_by,omitempty"`
	Worker      string `json:"worker,omitempty"`
	WorkerArch  string `json:"worker_arch,omitempty"`
	WorkerLabel string `json:"worker_label,omitempty"`
	// JobURL is the provider job log URL, only while underway.
	JobURL   string          `json:"job_url,omitempty"`
	Manifest string          `json:"manifest,omitempty"`
	Logs     protocol.Logs   `json:"logs"`
	Timing   protocol.Timing `json:"timing"`
}

// BuildGraph creates the presentation graph of a plan, computing the layout.
// This is expensive (seconds for thousands of nodes) and done once per run.
func BuildGraph(p *plan.Plan) *Graph {
	n := len(p.Targets)
	g := &Graph{Nodes: make([]Node, n)}
	groupIDs := map[string]int{}
	lg := layout.Graph{N: n, Groups: make([]int, n)}
	h := sha256.New()
	for i, t := range p.Targets {
		gid, ok := groupIDs[t.Group]
		if !ok {
			gid = len(groupIDs)
			groupIDs[t.Group] = gid
		}
		lg.Groups[i] = gid
		fmt.Fprintf(h, "n %s\x00", t.Key)
		for _, d := range t.Deps {
			g.Edges = append(g.Edges, [2]int{d, i})
			fmt.Fprintf(h, "e %d %d\x00", d, i)
		}
	}
	lg.Edges = g.Edges
	// Seed from the structure so the layout of a graph is reproducible.
	sum := h.Sum(nil)
	g.ID = hex.EncodeToString(sum[:12])
	seed := int64(0)
	for _, b := range sum[:8] {
		seed = seed<<8 | int64(b)
	}
	r := layout.Compute(lg, layout.Options{Seed: seed})
	round := func(v float64) float64 { return math.Round(v*100) / 100 }
	for i, t := range p.Targets {
		g.Nodes[i] = Node{Key: t.Key, Name: t.Name, Group: t.Group, Type: t.Type, Arch: t.Arch, X: round(r.X[i]), Y: round(r.Y[i])}
	}
	g.Width, g.Height = math.Ceil(r.Width), math.Ceil(r.Height)
	g.Order = make([]int, n)
	for i := range g.Order {
		g.Order[i] = i
	}
	// Strictly increasing x along edges makes x order a topological order.
	sort.SliceStable(g.Order, func(a, b int) bool { return r.X[g.Order[a]] < r.X[g.Order[b]] })
	return g
}

// Validate performs the basic structural checks the UI applies to uploads
// (payload sanity, not graph semantics).
func (s *Snapshot) Validate() error {
	if s.Schema != Schema {
		return fmt.Errorf("unsupported snapshot schema %d", s.Schema)
	}
	if err := protocol.ValidID("run id", s.RunID); err != nil {
		return err
	}
	if s.Revision <= 0 {
		return fmt.Errorf("revision must be positive")
	}
	if s.Graph == nil {
		return fmt.Errorf("missing graph")
	}
	n := len(s.Graph.Nodes)
	if len(s.States) != n || (s.Stages != nil && len(s.Stages) != n) {
		return fmt.Errorf("state arrays do not match %d nodes", n)
	}
	for _, e := range s.Graph.Edges {
		if e[0] < 0 || e[0] >= n || e[1] < 0 || e[1] >= n {
			return fmt.Errorf("edge out of range")
		}
	}
	return nil
}

// Log returns the stored log reference of node key for kind ("build" or
// "rebuild").
func (s *Snapshot) Log(key, kind string) (*protocol.LogRef, error) {
	if s.Graph == nil {
		return nil, fmt.Errorf("no graph")
	}
	for i, n := range s.Graph.Nodes {
		if n.Key != key {
			continue
		}
		d := s.Details[fmt.Sprint(i)]
		if d == nil {
			return nil, nil
		}
		switch kind {
		case "build":
			return d.Logs.Build, nil
		case "rebuild":
			return d.Logs.Rebuild, nil
		}
		return nil, fmt.Errorf("unknown log kind %q", kind)
	}
	return nil, fmt.Errorf("unknown target %q", key)
}

// ManifestRef returns the registry location of the output manifest blob of
// node key, or nil if the target has no recorded manifest. The manifest lives
// in the same object store as the target's logs; without a log reference the
// run's registry (metadata) is used. The digest is the glbx blob hash, which
// is the OCI layer digest.
func (s *Snapshot) ManifestRef(key string) (*protocol.LogRef, error) {
	if s.Graph == nil {
		return nil, fmt.Errorf("no graph")
	}
	for i, n := range s.Graph.Nodes {
		if n.Key != key {
			continue
		}
		d := s.Details[fmt.Sprint(i)]
		if d == nil || d.Manifest == "" {
			return nil, nil
		}
		ref := &protocol.LogRef{Digest: "sha256:" + d.Manifest}
		switch {
		case d.Logs.Build != nil:
			ref.Registry, ref.Repository = d.Logs.Build.Registry, d.Logs.Build.Repository
		case d.Logs.Rebuild != nil:
			ref.Registry, ref.Repository = d.Logs.Rebuild.Registry, d.Logs.Rebuild.Repository
		default:
			host, repo, ok := strings.Cut(s.Metadata.Registry, "/")
			if !ok {
				return nil, fmt.Errorf("no registry recorded for the manifest of %q", key)
			}
			ref.Registry, ref.Repository = host, repo
		}
		return ref, nil
	}
	return nil, fmt.Errorf("unknown target %q", key)
}
