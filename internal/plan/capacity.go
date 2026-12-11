package plan

import "math/bits"

// countsTowards reports whether target t is part of the provisioning budget
// of runner type (arch, label); see Capacity.
func countsTowards(t *Target, arch, label string, includeUnlabeled bool) bool {
	if t.Unschedulable || !(t.Arch == "" || t.Arch == arch) {
		return false
	}
	return t.Label == label || (includeUnlabeled && t.Label == "")
}

// Capacity computes P(r) for runner type (arch, label): the width of the
// dependency partial order restricted to the residual targets that count
// towards r's budget, with reachability evaluated through the whole residual
// graph.
//
// A target counts only towards the runner type it requires: unlabeled
// targets towards the default (unlabeled) type of their architecture, labeled
// targets towards the type with that label. A specialized worker may still
// execute unlabeled work at run time, but it is not provisioned for it. Only
// when an architecture has no default type do its unlabeled targets count
// towards that architecture's specialized types instead (includeUnlabeled),
// since they could otherwise never get a worker. A specialized type without
// any outstanding mandatory target of its compatible architecture and label
// gets 0.
//
// By Dilworth's theorem the width equals |E| minus a maximum matching in the
// bipartite graph E_left → E_right with an edge u → v whenever v transitively
// depends on u (minimum chain cover). The matching uses Hopcroft-Karp.
func Capacity(ts []Target, arch, label string, includeUnlabeled bool) int {
	residual := func(i int) bool { return !ts[i].Cached }
	if label != "" {
		mandatory := false
		for i := range ts {
			if residual(i) && ts[i].Label == label && (ts[i].Arch == "" || ts[i].Arch == arch) {
				mandatory = true
				break
			}
		}
		if !mandatory {
			return 0
		}
	}
	eIdx := make([]int, len(ts)) // target -> position in E, or -1
	var E []int
	for i := range ts {
		eIdx[i] = -1
		if residual(i) && countsTowards(&ts[i], arch, label, includeUnlabeled) {
			eIdx[i] = len(E)
			E = append(E, i)
		}
	}
	if len(E) <= 1 {
		return len(E)
	}

	// Successor lists within the residual graph.
	succ := make([][]int, len(ts))
	for i := range ts {
		if !residual(i) {
			continue
		}
		for _, d := range ts[i].Deps {
			if residual(d) {
				succ[d] = append(succ[d], i)
			}
		}
	}
	order, err := TopoOrder(ts)
	if err != nil {
		return len(E) // cannot happen for a validated plan; be conservative
	}
	words := (len(E) + 63) / 64
	desc := make([][]uint64, len(ts)) // E-nodes reachable from i (excluding i)
	for k := len(order) - 1; k >= 0; k-- {
		u := order[k]
		if !residual(u) {
			continue
		}
		b := make([]uint64, words)
		for _, v := range succ[u] {
			if e := eIdx[v]; e >= 0 {
				b[e/64] |= 1 << (e % 64)
			}
			for w, x := range desc[v] {
				b[w] |= x
			}
		}
		desc[u] = b
	}
	adj := make([][]int32, len(E))
	for li, t := range E {
		for w, x := range desc[t] {
			for x != 0 {
				tz := bits.TrailingZeros64(x)
				adj[li] = append(adj[li], int32(w*64+tz))
				x &= x - 1
			}
		}
	}
	return len(E) - hopcroftKarp(adj, len(E))
}

func hopcroftKarp(adj [][]int32, nRight int) int {
	const inf = int32(1 << 30)
	nLeft := len(adj)
	matchL := make([]int32, nLeft)
	matchR := make([]int32, nRight)
	for i := range matchL {
		matchL[i] = -1
	}
	for i := range matchR {
		matchR[i] = -1
	}
	dist := make([]int32, nLeft)
	queue := make([]int32, 0, nLeft)
	bfs := func() bool {
		queue = queue[:0]
		for u := 0; u < nLeft; u++ {
			if matchL[u] < 0 {
				dist[u] = 0
				queue = append(queue, int32(u))
			} else {
				dist[u] = inf
			}
		}
		found := false
		for qi := 0; qi < len(queue); qi++ {
			u := queue[qi]
			for _, v := range adj[u] {
				w := matchR[v]
				if w < 0 {
					found = true
				} else if dist[w] == inf {
					dist[w] = dist[u] + 1
					queue = append(queue, w)
				}
			}
		}
		return found
	}
	// Iterative DFS to avoid deep recursion on long chains.
	it := make([]int, nLeft)
	var dfs func(u int32) bool
	dfs = func(root int32) bool {
		stack := []int32{root}
		parentEdge := map[int32]int32{} // left u -> right v chosen to reach next left
		for len(stack) > 0 {
			u := stack[len(stack)-1]
			advanced := false
			for it[u] < len(adj[u]) {
				v := adj[u][it[u]]
				it[u]++
				w := matchR[v]
				if w < 0 {
					// Augment along the stack.
					parentEdge[u] = v
					for i := len(stack) - 1; i >= 0; i-- {
						lu := stack[i]
						rv := parentEdge[lu]
						matchL[lu] = rv
						matchR[rv] = lu
					}
					return true
				}
				if dist[w] == dist[u]+1 {
					parentEdge[u] = v
					stack = append(stack, w)
					advanced = true
					break
				}
			}
			if !advanced {
				dist[u] = inf
				stack = stack[:len(stack)-1]
			}
		}
		return false
	}
	matching := 0
	for bfs() {
		for i := range it {
			it[i] = 0
		}
		for u := 0; u < nLeft; u++ {
			if matchL[u] < 0 && dfs(int32(u)) {
				matching++
			}
		}
	}
	return matching
}
