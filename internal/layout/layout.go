// Package layout computes the viewer's organic, constrained directed graph
// layout: every edge dependency → dependent points
// strictly right (x(dep) < x(dependent)), related artifacts cluster through
// edge attraction, local repulsion and a modest same-group attraction, and
// unrelated artifacts move freely on both axes. There are no columns, ranks,
// quantized positions or uniform edge lengths; seeded per-node and per-edge
// variability avoids artificial alignment. The result is deterministic for a
// given graph and seed, so a run's layout is stable and reproducible.
package layout

import (
	"math"
	"math/rand"
	"sort"
)

// Graph is the layout input. Edges are [dependency, dependent] index pairs.
type Graph struct {
	N      int
	Edges  [][2]int
	Groups []int // group id per node (any small integers)
}

// Result holds world coordinates and the bounding size (with margin).
type Result struct {
	X, Y          []float64
	Width, Height float64
}

// Options tunes the simulation; zero values select defaults.
type Options struct {
	Seed       int64
	Iterations int
	// Spacing is the typical distance between neighbouring nodes.
	Spacing float64
	// MinAspect/MaxAspect bound width/height of the final drawing.
	MinAspect, MaxAspect float64
	Margin               float64
}

func (o *Options) defaults() {
	if o.Iterations == 0 {
		o.Iterations = 350
	}
	if o.Spacing == 0 {
		o.Spacing = 60
	}
	if o.MinAspect == 0 {
		o.MinAspect = 3.4
	}
	if o.MaxAspect == 0 {
		o.MaxAspect = 4.6
	}
	if o.Margin == 0 {
		o.Margin = 45
	}
}

// Compute lays out g.
func Compute(g Graph, opt Options) Result {
	opt.defaults()
	n := g.N
	res := Result{X: make([]float64, n), Y: make([]float64, n)}
	if n == 0 {
		res.Width, res.Height = 2*opt.Margin, 2*opt.Margin
		return res
	}
	rng := rand.New(rand.NewSource(opt.Seed))
	S := opt.Spacing

	// Adjacency, degrees and a topological order (Kahn, index-ordered).
	succ := make([][]int, n)
	pred := make([][]int, n)
	deg := make([]float64, n)
	for _, e := range g.Edges {
		succ[e[0]] = append(succ[e[0]], e[1])
		pred[e[1]] = append(pred[e[1]], e[0])
		deg[e[0]]++
		deg[e[1]]++
	}
	order := topo(n, succ, pred)

	// Per-edge seeded preferred length and minimum horizontal gap.
	m := len(g.Edges)
	restLen := make([]float64, m)
	minGap := make([]float64, m)
	for i := range g.Edges {
		restLen[i] = S * (0.9 + 1.5*rng.Float64())
		minGap[i] = S * (0.18 + 0.5*rng.Float64())
	}
	// Strict-invariant gap for the final pass: small and varied, so the final
	// projection never snaps nodes onto common verticals.
	finalGap := make([]float64, m)
	for i := range finalGap {
		finalGap[i] = S * (0.05 + 0.12*rng.Float64())
	}
	edgeIdx := make(map[[2]int]int, m)
	for i, e := range g.Edges {
		edgeIdx[e] = i
	}

	// Initial placement: depth-driven x with heavy jitter, group-correlated y.
	depth := make([]int, n)
	for _, v := range order {
		for _, u := range pred[v] {
			if depth[u]+1 > depth[v] {
				depth[v] = depth[u] + 1
			}
		}
	}
	groups := g.Groups
	if len(groups) != n {
		groups = make([]int, n)
		for i := range groups {
			groups[i] = i
		}
	}
	nGroups := 0
	for _, gr := range groups {
		if gr+1 > nGroups {
			nGroups = gr + 1
		}
	}
	spread := S * math.Sqrt(float64(n)) * 0.6
	groupY := make([]float64, nGroups)
	for i := range groupY {
		groupY[i] = (rng.Float64() - 0.5) * spread
	}
	X, Y := res.X, res.Y
	for i := 0; i < n; i++ {
		X[i] = float64(depth[i])*S*1.6 + rng.NormFloat64()*S*0.8
		Y[i] = groupY[groups[i]] + rng.NormFloat64()*S*2
	}
	project(X, order, pred, edgeIdx, minGap)

	// Per-node seeded variability in repulsion strength.
	charge := make([]float64, n)
	for i := range charge {
		charge[i] = 0.75 + 0.5*rng.Float64()
	}

	dx := make([]float64, n)
	dy := make([]float64, n)
	gx := make([]float64, nGroups)
	gy := make([]float64, nGroups)
	gc := make([]float64, nGroups)
	cutoff := 3.2 * S
	temp := S * 2.5
	for it := 0; it < opt.Iterations; it++ {
		for i := range dx {
			dx[i], dy[i] = 0, 0
		}
		// Repulsion within the cutoff radius via a uniform grid.
		grid := newGrid(X, Y, cutoff)
		for i := 0; i < n; i++ {
			grid.neighbours(X[i], Y[i], func(j int) {
				if j <= i {
					return
				}
				ddx, ddy := X[i]-X[j], Y[i]-Y[j]
				d2 := ddx*ddx + ddy*ddy
				if d2 > cutoff*cutoff {
					return
				}
				if d2 < 1e-6 {
					ddx, ddy, d2 = rng.Float64()-0.5, rng.Float64()-0.5, 0.25
				}
				d := math.Sqrt(d2)
				// Soft inverse falloff that vanishes at the cutoff.
				f := S * S * charge[i] * charge[j] * (1/d - 1/cutoff) / d
				fx, fy := ddx/d*f, ddy/d*f
				dx[i] += fx
				dy[i] += fy
				dx[j] -= fx
				dy[j] -= fy
			})
		}
		// Edge attraction, normalized by endpoint degree so hubs do not
		// collapse their whole neighbourhood into one point.
		for k, e := range g.Edges {
			u, v := e[0], e[1]
			ddx, ddy := X[v]-X[u], Y[v]-Y[u]
			d := math.Sqrt(ddx*ddx+ddy*ddy) + 1e-9
			f := 0.25 * (d - restLen[k])
			fx, fy := ddx/d*f, ddy/d*f
			wu, wv := 1/math.Sqrt(deg[u]), 1/math.Sqrt(deg[v])
			dx[u] += fx * wu
			dy[u] += fy * wu
			dx[v] -= fx * wv
			dy[v] -= fy * wv
		}
		// Modest attraction toward the group centroid.
		for i := range gx {
			gx[i], gy[i], gc[i] = 0, 0, 0
		}
		for i := 0; i < n; i++ {
			gr := groups[i]
			gx[gr] += X[i]
			gy[gr] += Y[i]
			gc[gr]++
		}
		for i := 0; i < n; i++ {
			gr := groups[i]
			if gc[gr] < 2 {
				continue
			}
			cx, cy := gx[gr]/gc[gr], gy[gr]/gc[gr]
			dx[i] += (cx - X[i]) * 0.06
			dy[i] += (cy - Y[i]) * 0.08
		}
		// Weak vertical gravity keeps components together.
		for i := 0; i < n; i++ {
			dy[i] -= Y[i] * 0.0025
		}
		// Move, limited by the cooling temperature.
		for i := 0; i < n; i++ {
			l := math.Hypot(dx[i], dy[i])
			if l > temp {
				dx[i] *= temp / l
				dy[i] *= temp / l
			}
			X[i] += dx[i]
			Y[i] += dy[i]
		}
		project(X, order, pred, edgeIdx, minGap)
		temp = math.Max(S*0.05, temp*0.992)
	}

	// Final strict pass guarantees x(dependency) < x(dependent) exactly.
	strict(X, order, pred, edgeIdx, finalGap)

	normalize(&res, opt)
	return res
}

// project relaxes violated horizontal constraints symmetrically (both
// endpoints move), a few Gauss-Seidel sweeps in topological order.
func project(X []float64, order []int, pred [][]int, edgeIdx map[[2]int]int, gap []float64) {
	for sweep := 0; sweep < 4; sweep++ {
		moved := false
		for _, v := range order {
			for _, u := range pred[v] {
				want := gap[edgeIdx[[2]int{u, v}]]
				if d := X[u] + want - X[v]; d > 0 {
					X[u] -= d * 0.5
					X[v] += d * 0.5
					moved = true
				}
			}
		}
		if !moved {
			return
		}
	}
}

// strict pushes dependents right until every edge satisfies its gap.
func strict(X []float64, order []int, pred [][]int, edgeIdx map[[2]int]int, gap []float64) {
	for _, v := range order {
		for _, u := range pred[v] {
			if want := X[u] + gap[edgeIdx[[2]int{u, v}]]; X[v] < want {
				X[v] = want
			}
		}
	}
}

func normalize(res *Result, opt Options) {
	X, Y := res.X, res.Y
	minX, maxX, minY, maxY := math.Inf(1), math.Inf(-1), math.Inf(1), math.Inf(-1)
	for i := range X {
		minX = math.Min(minX, X[i])
		maxX = math.Max(maxX, X[i])
		minY = math.Min(minY, Y[i])
		maxY = math.Max(maxY, Y[i])
	}
	w, h := math.Max(maxX-minX, 1), math.Max(maxY-minY, 1)
	sx, sy := 1.0, 1.0
	if a := w / h; a > opt.MaxAspect {
		sy = (w / opt.MaxAspect) / h
	} else if a < opt.MinAspect {
		sx = (h * opt.MinAspect) / w // positive x scaling preserves order
	}
	for i := range X {
		X[i] = round2((X[i]-minX)*sx + opt.Margin)
		Y[i] = round2((Y[i]-minY)*sy + opt.Margin)
	}
	res.Width = round2(w*sx + 2*opt.Margin)
	res.Height = round2(h*sy + 2*opt.Margin)
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func topo(n int, succ, pred [][]int) []int {
	indeg := make([]int, n)
	for v := 0; v < n; v++ {
		indeg[v] = len(pred[v])
	}
	var queue []int
	for v := 0; v < n; v++ {
		if indeg[v] == 0 {
			queue = append(queue, v)
		}
	}
	order := make([]int, 0, n)
	for len(queue) > 0 {
		sort.Ints(queue)
		next := queue
		queue = nil
		for _, u := range next {
			order = append(order, u)
			for _, v := range succ[u] {
				indeg[v]--
				if indeg[v] == 0 {
					queue = append(queue, v)
				}
			}
		}
	}
	if len(order) != n { // cycle: append the rest (callers validate DAGs)
		seen := make([]bool, n)
		for _, v := range order {
			seen[v] = true
		}
		for v := 0; v < n; v++ {
			if !seen[v] {
				order = append(order, v)
			}
		}
	}
	return order
}

type grid struct {
	cell  float64
	cells map[[2]int][]int
}

func newGrid(X, Y []float64, cell float64) *grid {
	g := &grid{cell: cell, cells: make(map[[2]int][]int, len(X))}
	for i := range X {
		k := [2]int{int(math.Floor(X[i] / cell)), int(math.Floor(Y[i] / cell))}
		g.cells[k] = append(g.cells[k], i)
	}
	return g
}

func (g *grid) neighbours(x, y float64, fn func(j int)) {
	cx, cy := int(math.Floor(x/g.cell)), int(math.Floor(y/g.cell))
	for ix := cx - 1; ix <= cx+1; ix++ {
		for iy := cy - 1; iy <= cy+1; iy++ {
			for _, j := range g.cells[[2]int{ix, iy}] {
				fn(j)
			}
		}
	}
}
