package layout

import (
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

func checkInvariant(t *testing.T, g Graph, r Result) {
	t.Helper()
	for _, e := range g.Edges {
		if !(r.X[e[0]] < r.X[e[1]]) {
			t.Fatalf("edge %v violates x order: %.2f !< %.2f", e, r.X[e[0]], r.X[e[1]])
		}
	}
	for i := range r.X {
		if math.IsNaN(r.X[i]) || math.IsNaN(r.Y[i]) || r.X[i] < 0 || r.Y[i] < 0 || r.X[i] > r.Width || r.Y[i] > r.Height {
			t.Fatalf("node %d out of bounds (%.1f,%.1f) in %.1fx%.1f", i, r.X[i], r.Y[i], r.Width, r.Height)
		}
	}
}

func randomDAG(rng *rand.Rand, n int, p float64) Graph {
	g := Graph{N: n, Groups: make([]int, n)}
	for i := 0; i < n; i++ {
		g.Groups[i] = rng.Intn(n/4 + 1)
		for j := 0; j < i; j++ {
			if rng.Float64() < p {
				g.Edges = append(g.Edges, [2]int{j, i})
			}
		}
	}
	return g
}

func TestInvariantAndDeterminism(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for k := 0; k < 5; k++ {
		g := randomDAG(rng, 60+rng.Intn(100), 0.05)
		r1 := Compute(g, Options{Seed: 7, Iterations: 120})
		checkInvariant(t, g, r1)
		r2 := Compute(g, Options{Seed: 7, Iterations: 120})
		for i := range r1.X {
			if r1.X[i] != r2.X[i] || r1.Y[i] != r2.Y[i] {
				t.Fatal("layout not deterministic")
			}
		}
	}
	empty := Compute(Graph{}, Options{})
	if empty.Width <= 0 {
		t.Fatal("empty layout")
	}
	one := Compute(Graph{N: 1}, Options{})
	checkInvariant(t, Graph{N: 1}, one)
}

// TestRealGraph lays out a real glbx export cloned to two arches when
// GLBX_CI_TEST_GRAPH is set; GLBX_CI_LAYOUT_PNG writes a preview image.
func TestRealGraph(t *testing.T) {
	path := os.Getenv("GLBX_CI_TEST_GRAPH")
	if path == "" {
		t.Skip("GLBX_CI_TEST_GRAPH not set")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var exp struct {
		Nodes []struct{ Key, GroupKey string } `json:"nodes"`
		Edges []struct{ From, To string }      `json:"edges"`
	}
	if err := json.Unmarshal(b, &exp); err != nil {
		t.Fatal(err)
	}
	idx := map[string]int{}
	gid := map[string]int{}
	var g Graph
	for _, arch := range []string{"amd64", "arm64"} {
		for _, n := range exp.Nodes {
			key := strings.TrimSuffix(n.Key, ":amd64") + ":" + arch
			idx[key] = g.N
			if _, ok := gid[n.GroupKey]; !ok {
				gid[n.GroupKey] = len(gid)
			}
			g.Groups = append(g.Groups, gid[n.GroupKey])
			g.N++
		}
		for _, e := range exp.Edges {
			g.Edges = append(g.Edges, [2]int{idx[strings.TrimSuffix(e.From, ":amd64")+":"+arch], idx[strings.TrimSuffix(e.To, ":amd64")+":"+arch]})
		}
	}
	start := time.Now()
	r := Compute(g, Options{Seed: 1})
	t.Logf("%d nodes %d edges: %v, %.0fx%.0f", g.N, len(g.Edges), time.Since(start), r.Width, r.Height)
	checkInvariant(t, g, r)
	if out := os.Getenv("GLBX_CI_LAYOUT_PNG"); out != "" {
		writePNG(t, out, g, r)
	}
}

func writePNG(t *testing.T, path string, g Graph, r Result) {
	const W = 2400
	s := W / r.Width
	H := int(r.Height*s) + 1
	img := image.NewRGBA(image.Rect(0, 0, W, H))
	bg := color.RGBA{0x28, 0x28, 0x28, 0xff}
	for i := range img.Pix {
		if i%4 == 3 {
			img.Pix[i] = 0xff
		} else {
			img.Pix[i] = []uint8{bg.R, bg.G, bg.B}[i%4]
		}
	}
	blend := func(x, y int, c color.RGBA, a float64) {
		if x < 0 || y < 0 || x >= W || y >= H {
			return
		}
		o := img.PixOffset(x, y)
		img.Pix[o] = uint8(float64(img.Pix[o])*(1-a) + float64(c.R)*a)
		img.Pix[o+1] = uint8(float64(img.Pix[o+1])*(1-a) + float64(c.G)*a)
		img.Pix[o+2] = uint8(float64(img.Pix[o+2])*(1-a) + float64(c.B)*a)
	}
	ec := color.RGBA{0xa8, 0x99, 0x84, 0xff}
	for _, e := range g.Edges {
		x0, y0, x1, y1 := r.X[e[0]]*s, r.Y[e[0]]*s, r.X[e[1]]*s, r.Y[e[1]]*s
		steps := int(math.Hypot(x1-x0, y1-y0)) + 1
		for k := 0; k <= steps; k++ {
			f := float64(k) / float64(steps)
			blend(int(x0+(x1-x0)*f), int(y0+(y1-y0)*f), ec, 0.03)
		}
	}
	cols := []color.RGBA{{0x98, 0x97, 0x1a, 0xff}, {0x45, 0x85, 0x88, 0xff}}
	for i := 0; i < g.N; i++ {
		c := cols[0]
		if i >= g.N/2 {
			c = cols[1]
		}
		cx, cy := int(r.X[i]*s), int(r.Y[i]*s)
		for ddx := -2; ddx <= 2; ddx++ {
			for ddy := -2; ddy <= 2; ddy++ {
				if ddx*ddx+ddy*ddy <= 5 {
					blend(cx+ddx, cy+ddy, c, 1)
				}
			}
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}
