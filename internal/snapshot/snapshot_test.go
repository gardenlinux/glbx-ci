package snapshot

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"testing"

	"github.com/gardenlinux/glbx-ci/internal/plan"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

func randomPlan(n int, seed int64) *plan.Plan {
	r := rand.New(rand.NewSource(seed))
	p := &plan.Plan{}
	for i := 0; i < n; i++ {
		arch := "amd64"
		if i >= n/2 {
			arch = "arm64"
		}
		t := plan.Target{Key: fmt.Sprintf("debian-pkg-build:p%d:%s", i, arch), Name: fmt.Sprintf("p%d", i),
			Group: fmt.Sprintf("g%d", i/3), Type: "debian-pkg-build", Arch: arch}
		lo := 0
		if arch == "arm64" {
			lo = n / 2
		}
		for k := 0; k < 3 && i > lo; k++ {
			d := lo + r.Intn(i-lo)
			dup := false
			for _, x := range t.Deps {
				dup = dup || x == d
			}
			if !dup {
				t.Deps = append(t.Deps, d)
			}
		}
		p.Targets = append(p.Targets, t)
	}
	return p
}

func TestBuildGraph(t *testing.T) {
	p := randomPlan(400, 7)
	g := BuildGraph(p)
	if len(g.Nodes) != 400 || g.Width <= 0 || g.Height <= 0 {
		t.Fatalf("nodes %d size %vx%v", len(g.Nodes), g.Width, g.Height)
	}
	for _, e := range g.Edges {
		if !(g.Nodes[e[0]].X < g.Nodes[e[1]].X) {
			t.Fatalf("edge %v does not point right: %v -> %v", e, g.Nodes[e[0]].X, g.Nodes[e[1]].X)
		}
	}
	pos := make([]int, len(g.Order))
	for i, id := range g.Order {
		pos[id] = i
	}
	for _, e := range g.Edges {
		if pos[e[0]] >= pos[e[1]] {
			t.Fatalf("order is not topological for edge %v", e)
		}
	}
	// Deterministic for the same structure.
	g2 := BuildGraph(randomPlan(400, 7))
	if g.ID != g2.ID {
		t.Fatal("graph id not deterministic")
	}
	for i := range g.Nodes {
		if g.Nodes[i] != g2.Nodes[i] {
			t.Fatalf("layout not deterministic at %d", i)
		}
	}
	if BuildGraph(randomPlan(400, 8)).ID == g.ID {
		t.Fatal("different structures share a graph id")
	}
}

func TestNodeJSONAndValidate(t *testing.T) {
	g := BuildGraph(randomPlan(10, 1))
	s := &Snapshot{Schema: Schema, RunID: "run-1", Revision: 3, Graph: g, States: make([]string, 10),
		Details: map[string]*Detail{"2": {Status: "SUCCESS", Logs: protocol.Logs{Build: &protocol.LogRef{Registry: "ghcr.io", Repository: "a/b", Digest: "sha256:00"}}}}}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var back Snapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Graph.Nodes[4] != g.Nodes[4] {
		t.Fatalf("node round trip: %+v vs %+v", back.Graph.Nodes[4], g.Nodes[4])
	}
	if err := back.Validate(); err != nil {
		t.Fatal(err)
	}
	ref, err := back.Log(g.Nodes[2].Key, "build")
	if err != nil || ref == nil || ref.Repository != "a/b" {
		t.Fatalf("log lookup: %v %v", ref, err)
	}
	if ref, _ := back.Log(g.Nodes[2].Key, "rebuild"); ref != nil {
		t.Fatal("unexpected rebuild log")
	}
	if ref, _ := back.Log(g.Nodes[3].Key, "build"); ref != nil {
		t.Fatal("log for a target without details")
	}
	for name, mut := range map[string]func(*Snapshot){
		"schema":   func(s *Snapshot) { s.Schema = 99 },
		"revision": func(s *Snapshot) { s.Revision = 0 },
		"states":   func(s *Snapshot) { s.States = s.States[:3] },
		"edge":     func(s *Snapshot) { s.Graph.Edges = append(s.Graph.Edges, [2]int{0, 99}) },
		"run id":   func(s *Snapshot) { s.RunID = "../x" },
	} {
		var c Snapshot
		json.Unmarshal(b, &c)
		mut(&c)
		if c.Validate() == nil {
			t.Errorf("%s: invalid snapshot accepted", name)
		}
	}
	var n Node
	if json.Unmarshal([]byte(`["a","b","c"]`), &n) == nil {
		t.Fatal("short node accepted")
	}
}
