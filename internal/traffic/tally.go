// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package traffic

import "math"

// edges are the upper ends of the response time buckets in ms, inclusive. One more bucket
// follows for anything slower.
var edges = [...]float64{5, 10, 20, 30, 50, 75, 100, 150, 200, 300, 400, 500, 750, 1000, 1500, 2000, 3000, 5000,
	7500, 10000, 15000, 30000, 60000}

// Buckets is how many response time buckets there are.
const Buckets = len(edges) + 1

// Tally counts requests. Tallies of different minutes or servers are added up, never averaged.
type Tally struct {
	N, S2, S3, S4, S5 int64 // all, under 300, 300 to 399, 400 to 499, 500 and up
	Timed             int64 // with a response time
	B                 [Buckets]int64
}

// Add counts one request.
func (t *Tally) Add(r Row) {
	t.N++
	switch {
	case r.Status < 300:
		t.S2++
	case r.Status < 400:
		t.S3++
	case r.Status < 500:
		t.S4++
	default:
		t.S5++
	}
	if r.Timed {
		t.Timed++
		t.B[bucket(r.Took)]++
	}
}

// Merge adds another tally's counts.
func (t *Tally) Merge(o Tally) {
	t.N, t.S2, t.S3, t.S4, t.S5 = t.N+o.N, t.S2+o.S2, t.S3+o.S3, t.S4+o.S4, t.S5+o.S5
	t.Timed += o.Timed
	for i, n := range o.B {
		t.B[i] += n
	}
}

func bucket(ms float64) int {
	for i, edge := range edges {
		if ms <= edge {
			return i
		}
	}
	return len(edges)
}

// Percentile is the response time in whole ms that a share p of the requests stayed under
// (0.5 for half of them): a straight line inside the bucket that holds it. Without timed
// requests there is none.
func (t Tally) Percentile(p float64) (float64, bool) {
	if t.Timed == 0 {
		return 0, false
	}
	want, seen, low := p*float64(t.Timed), 0.0, 0.0
	for i, edge := range edges {
		n := float64(t.B[i])
		if n > 0 && seen+n >= want {
			return math.Floor(low + (want-seen)/n*(edge-low) + 0.5), true
		}
		seen, low = seen+n, edge
	}
	return edges[len(edges)-1], true
}

// Pages counts by page, at most max of them; later new ones are counted together as Other.
type Pages[T any] struct {
	Max   int
	pages map[string]*T
}

// Get returns the count for a page, starting one when there is room.
func (p *Pages[T]) Get(page string) *T {
	if p.pages == nil {
		p.pages = map[string]*T{}
	}
	if c, ok := p.pages[page]; ok {
		return c
	}
	if len(p.pages) >= p.Max {
		page = Other
		if c, ok := p.pages[page]; ok {
			return c
		}
	}
	c := new(T)
	p.pages[page] = c
	return c
}

// All gives every page with its count.
func (p *Pages[T]) All() map[string]*T { return p.pages }
