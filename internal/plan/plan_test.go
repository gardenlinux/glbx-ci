package plan

import (
	"encoding/json"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/glbx"
)

// bruteWidth computes the maximum antichain by exhaustive search.
func bruteWidth(ts []Target, arch, label string, inclUnlabeled bool) int {
	n := len(ts)
	reach := make([][]bool, n)
	order, _ := TopoOrder(ts)
	for i := range reach {
		reach[i] = make([]bool, n)
	}
	// reach[a][b]: b transitively depends on a, through residual nodes.
	for _, b := range order {
		if ts[b].Cached {
			continue
		}
		for _, d := range ts[b].Deps {
			if ts[d].Cached {
				continue
			}
			reach[d][b] = true
			for a := 0; a < n; a++ {
				if reach[a][d] {
					reach[a][b] = true
				}
			}
		}
	}
	var E []int
	for i := range ts {
		if !ts[i].Cached && (ts[i].Arch == "" || ts[i].Arch == arch) && (ts[i].Label == label || (inclUnlabeled && ts[i].Label == "")) {
			E = append(E, i)
		}
	}
	best := 0
	for mask := 0; mask < 1<<len(E); mask++ {
		var set []int
		for i, e := range E {
			if mask&(1<<i) != 0 {
				set = append(set, e)
			}
		}
		ok := true
		for i := 0; i < len(set) && ok; i++ {
			for j := 0; j < len(set); j++ {
				if i != j && reach[set[i]][set[j]] {
					ok = false
					break
				}
			}
		}
		if ok && len(set) > best {
			best = len(set)
		}
	}
	return best
}

func TestCapacityMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for iter := 0; iter < 300; iter++ {
		n := 1 + rng.Intn(13)
		ts := make([]Target, n)
		for i := range ts {
			ts[i].Key = string(rune('a' + i))
			ts[i].Arch = []string{"amd64", "arm64", ""}[rng.Intn(3)]
			if rng.Intn(4) == 0 {
				ts[i].Label = "large"
			}
			ts[i].Cached = rng.Intn(5) == 0
			for j := 0; j < i; j++ {
				if rng.Intn(3) == 0 {
					ts[i].Deps = append(ts[i].Deps, j)
				}
			}
		}
		for _, c := range []struct {
			arch, label string
			incl        bool
		}{{"amd64", "", false}, {"arm64", "", false}, {"amd64", "large", false}, {"amd64", "large", true}} {
			want := bruteWidth(ts, c.arch, c.label, c.incl)
			if c.label != "" {
				mandatory := false
				for _, x := range ts {
					if !x.Cached && x.Label == c.label && (x.Arch == "" || x.Arch == c.arch) {
						mandatory = true
					}
				}
				if !mandatory {
					want = 0
				}
			}
			if got := Capacity(ts, c.arch, c.label, c.incl); got != want {
				t.Fatalf("iter %d %v: got %d want %d (%+v)", iter, c, got, want, ts)
			}
		}
	}
}

func TestBuildFromGraphs(t *testing.T) {
	g := &glbx.Graph{
		Nodes: []glbx.Node{
			{Key: "debian-pkg-build:a:amd64", ShortName: "a", GroupKey: "a", Arch: "amd64"},
			{Key: "debian-binary-pkg:a:liba:amd64", ShortName: "liba", GroupKey: "a", Arch: "amd64"},
			{Key: "debian-pkg-build:linux:amd64", ShortName: "linux", GroupKey: "linux", Arch: "amd64"},
		},
		Edges: []glbx.Edge{
			{From: "debian-pkg-build:a:amd64", To: "debian-binary-pkg:a:liba:amd64"},
			{From: "debian-binary-pkg:a:liba:amd64", To: "debian-pkg-build:linux:amd64"},
		},
		BuiltStatus: map[string]bool{"debian-pkg-build:a:amd64": true},
	}
	cfg := &Config{
		Arches: []string{"amd64"},
		Labels: []LabelRule{{Match: "debian-pkg-build:linux:*", Label: "large"}},
		Runners: []RunnerType{
			{ID: "amd64", Arch: "amd64", RunsOn: "x"},
			{ID: "amd64-large", Arch: "amd64", Label: "large", RunsOn: "y"},
			{ID: "arm64", Arch: "arm64", RunsOn: "z"},
		},
	}
	p, warns, err := Build(cfg, map[string]*glbx.Graph{"amd64": g})
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Fatal(warns)
	}
	if !p.Targets[0].Cached || p.Targets[2].Label != "large" || p.Targets[2].Deps[0] != 1 || p.Targets[1].Type != "debian-binary-pkg" {
		t.Fatalf("%+v", p.Targets)
	}
	mat := map[string]int{}
	for _, r := range p.RunnerTypes {
		mat[r.ID] = r.Matrix
	}
	// default: liba only (linux needs label) => 1; large: only linux counts => 1; arm64 none.
	if mat["amd64"] != 1 || mat["amd64-large"] != 1 || mat["arm64"] != 0 {
		t.Fatalf("%v", mat)
	}
}

// TestCapacityRealGraph exercises the capacity analysis at gl-packages scale
// when a graph export is available (GLBX_CI_TEST_GRAPH=/path/graph.json).
func TestCapacityRealGraph(t *testing.T) {
	path := os.Getenv("GLBX_CI_TEST_GRAPH")
	if path == "" {
		t.Skip("GLBX_CI_TEST_GRAPH not set")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var g glbx.Graph
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	g2 := clone(g, "amd64", "arm64")
	cfg := &Config{
		Arches:  []string{"amd64", "arm64"},
		Labels:  []LabelRule{{Match: "debian-pkg-build:linux:*", Label: "large"}},
		Runners: []RunnerType{{ID: "amd64", Arch: "amd64"}, {ID: "arm64", Arch: "arm64"}, {ID: "amd64-large", Arch: "amd64", Label: "large"}},
	}
	start := time.Now()
	p, _, err := Build(cfg, map[string]*glbx.Graph{"amd64": &g, "arm64": g2})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.RunnerTypes {
		t.Logf("%s: capacity %d matrix %d", r.ID, r.Capacity, r.Matrix)
	}
	t.Logf("%d targets, plan+capacity in %v", len(p.Targets), time.Since(start))
}

func clone(g glbx.Graph, from, to string) *glbx.Graph {
	re := func(s string) string { return s[:len(s)-len(from)] + to }
	out := &glbx.Graph{}
	for _, n := range g.Nodes {
		n.Key = re(n.Key)
		n.Arch = to
		out.Nodes = append(out.Nodes, n)
	}
	for _, e := range g.Edges {
		out.Edges = append(out.Edges, glbx.Edge{From: re(e.From), To: re(e.To)})
	}
	return out
}

// Specialized runner types are provisioned only for the targets that require
// them; unlabeled work counts towards the default type of its architecture,
// or towards the specialized types if the architecture has no default type.
func TestCapacityBudgetsByRequiredType(t *testing.T) {
	var nodes []glbx.Node
	for _, n := range []string{"a", "b", "c", "linux", "linux-rt"} {
		nodes = append(nodes, glbx.Node{Key: "debian-pkg-build:" + n + ":amd64", ShortName: n, GroupKey: n, Arch: "amd64"})
	}
	g := &glbx.Graph{Nodes: nodes}
	labels := []LabelRule{{Match: "debian-pkg-build:linux*", Label: "large"}}
	matrix := func(runners []RunnerType) map[string]int {
		p, _, err := Build(&Config{Arches: []string{"amd64"}, Labels: labels, Runners: runners}, map[string]*glbx.Graph{"amd64": g})
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]int{}
		for _, r := range p.RunnerTypes {
			m[r.ID] = r.Capacity
		}
		return m
	}
	m := matrix([]RunnerType{{ID: "d", Arch: "amd64"}, {ID: "l", Arch: "amd64", Label: "large"}})
	if m["d"] != 3 || m["l"] != 2 {
		t.Fatalf("with a default type: %v, want d=3 l=2", m)
	}
	m = matrix([]RunnerType{{ID: "l", Arch: "amd64", Label: "large"}})
	if m["l"] != 5 {
		t.Fatalf("without a default type: %v, want l=5", m)
	}
}

func TestWorkers(t *testing.T) {
	for p, want := range map[int]int{0: 0, 1: 1, 2: 2, 3: 2, 4: 2, 5: 3, 9: 3, 10: 4, 432: 21, 65536: 256, 65537: 257} {
		if got := Workers(p); got != want {
			t.Errorf("Workers(%d) = %d, want %d", p, got, want)
		}
	}
}
