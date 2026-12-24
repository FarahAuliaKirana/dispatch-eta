package matching

import "math"

// noPair is the cost of a rider and driver that must not be matched. It is
// larger than any sum of real costs, so the solver first matches as many riders
// as possible and only then minimises the total.
const noPair = 1e9

// assignMinCost solves the assignment problem (Hungarian algorithm with
// potentials, O(min^2 * max)). It returns the column for each row, or -1.
func assignMinCost(cost [][]float64) []int {
	rows := len(cost)
	if rows == 0 {
		return nil
	}
	out := make([]int, rows)
	for i := range out {
		out[i] = -1
	}
	cols := len(cost[0])
	if cols == 0 {
		return out
	}
	at := func(i, j int) float64 { return cost[i][j] }
	n, m, flipped := rows, cols, rows > cols
	if flipped { // the algorithm needs n <= m
		at = func(i, j int) float64 { return cost[j][i] }
		n, m = cols, rows
	}
	u, v := make([]float64, n+1), make([]float64, m+1)
	match := make([]int, m+1) // match[j] = row on column j, 1-based, 0 = free
	way := make([]int, m+1)
	minv := make([]float64, m+1)
	used := make([]bool, m+1)
	for i := 1; i <= n; i++ {
		match[0] = i
		for j := range minv {
			minv[j], used[j] = math.Inf(1), false
		}
		j0 := 0
		for match[j0] != 0 {
			used[j0] = true
			i0, j1, delta := match[j0], 0, math.Inf(1)
			for j := 1; j <= m; j++ {
				if used[j] {
					continue
				}
				if c := at(i0-1, j-1) - u[i0] - v[j]; c < minv[j] {
					minv[j], way[j] = c, j0
				}
				if minv[j] < delta {
					delta, j1 = minv[j], j
				}
			}
			for j := 0; j <= m; j++ {
				if used[j] {
					u[match[j]] += delta
					v[j] -= delta
				} else {
					minv[j] -= delta
				}
			}
			j0 = j1
		}
		for j0 != 0 {
			match[j0] = match[way[j0]]
			j0 = way[j0]
		}
	}
	for j := 1; j <= m; j++ {
		if match[j] == 0 {
			continue
		}
		r, c := match[j]-1, j-1
		if flipped {
			r, c = c, r
		}
		if cost[r][c] < noPair {
			out[r] = c
		}
	}
	return out
}
