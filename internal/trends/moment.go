// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package trends

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

// A moment is one stored line of the history: what every monitor and container read in one
// minute, or over the longer time of a coarser level. Several lines may stand for the same
// time (a request logged late, a restart); they are put together when read.
type moment struct {
	At         int64                `json:"at"` // where its time starts, in seconds since 1970
	Monitors   map[string]*mark     `json:"m,omitempty"`
	Traffic    map[string]*requests `json:"t,omitempty"`
	Containers map[string]*usage    `json:"c,omitempty"`
}

func newMoment(at int64) *moment {
	return &moment{At: at, Monitors: map[string]*mark{}, Traffic: map[string]*requests{}, Containers: map[string]*usage{}}
}

func (m *moment) empty() bool { return len(m.Monitors)+len(m.Traffic)+len(m.Containers) == 0 }

func (m *moment) Merge(o *moment) {
	mergeInto(m.Monitors, o.Monitors)
	mergeInto(m.Traffic, o.Traffic)
	mergeInto(m.Containers, o.Containers)
}

// mergeInto adds every entry of from to its namesake. Entries of from are copied, never kept.
func mergeInto[T any, P interface {
	*T
	Merge(P)
}](to, from map[string]P) {
	for name, x := range from {
		if x == nil {
			continue
		}
		if to[name] == nil {
			to[name] = new(T)
		}
		to[name].Merge(x)
	}
}

// average is a mean value that can be added to: the value over so many readings.
type average struct{ v, n float64 }

func (a *average) add(v, n float64) {
	if n > 0 {
		a.v += (v - a.v) * n / (a.n + n)
		a.n += n
	}
}

// mark is how one monitor was: the share of the time it was well, and its value.
// Stored as [up], [up, v], [up, v, max] for one reading, else [up, v, max, readings, readings with a value].
type mark struct {
	up, v average
	max   float64
}

func (m *mark) Merge(o *mark) {
	m.up.add(o.up.v, o.up.n)
	if o.v.n > 0 {
		if m.v.n == 0 || o.max > m.max {
			m.max = o.max
		}
		m.v.add(o.v.v, o.v.n)
	}
}

func (m *mark) MarshalJSON() ([]byte, error) {
	up, v, top := tidy(m.up.v), tidy(m.v.v), tidy(m.max)
	switch {
	case m.up.n != 1 || m.v.n > 1:
		return json.Marshal([]float64{up, v, top, m.up.n, m.v.n})
	case m.v.n == 0:
		return json.Marshal([]float64{up})
	case v == top:
		return json.Marshal([]float64{up, v})
	}
	return json.Marshal([]float64{up, v, top})
}

func (m *mark) UnmarshalJSON(b []byte) error {
	var f []float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if len(f) == 0 {
		return errShort
	}
	*m = mark{up: average{f[0], 1}}
	if len(f) > 1 {
		m.v, m.max = average{f[1], 1}, f[1]
	}
	if len(f) > 2 {
		m.max = f[2]
	}
	if len(f) > 4 {
		m.up.n, m.v.n = f[3], f[4]
	}
	return nil
}

var errShort = errors.New("a stored reading is too short")

// requests are the counts of one traffic monitor, stored as
// [n, s2, s3, s4, s5, timed, bucket, count, bucket, count, ...].
type requests struct{ traffic.Tally }

func (r *requests) Merge(o *requests) { r.Tally.Merge(o.Tally) }

func (r *requests) MarshalJSON() ([]byte, error) {
	out := []int64{r.N, r.S2, r.S3, r.S4, r.S5, r.Timed}
	for i, n := range r.B {
		if n > 0 {
			out = append(out, int64(i), n)
		}
	}
	return json.Marshal(out)
}

func (r *requests) UnmarshalJSON(b []byte) error {
	var f []int64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if len(f) < 6 {
		return errShort
	}
	r.N, r.S2, r.S3, r.S4, r.S5, r.Timed = f[0], f[1], f[2], f[3], f[4], f[5]
	for i := 6; i+1 < len(f); i += 2 {
		if f[i] >= 0 && f[i] < int64(traffic.Buckets) {
			r.B[f[i]] += f[i+1]
		}
	}
	return nil
}

// usage is what one container used, stored as [memory bytes, memory percent, restarts, cpu,
// highest cpu, readings, readings with cpu]. One reading without cpu ends after restarts, one
// with it after the highest cpu.
type usage struct {
	mem, pct average
	cpu      average
	cpuMax   float64
	restarts float64 // as it was at the end
}

func (u *usage) Merge(o *usage) {
	u.mem.add(o.mem.v, o.mem.n)
	u.pct.add(o.pct.v, o.pct.n)
	u.restarts = o.restarts
	if o.cpu.n > 0 {
		if u.cpu.n == 0 || o.cpuMax > u.cpuMax {
			u.cpuMax = o.cpuMax
		}
		u.cpu.add(o.cpu.v, o.cpu.n)
	}
}

func (u *usage) MarshalJSON() ([]byte, error) {
	out := []float64{math.Round(u.mem.v), tidy(u.pct.v), u.restarts}
	if u.mem.n != 1 || u.cpu.n > 1 {
		out = append(out, tidy(u.cpu.v), tidy(u.cpuMax), u.mem.n, u.cpu.n)
	} else if u.cpu.n == 1 {
		out = append(out, tidy(u.cpu.v), tidy(u.cpuMax))
	}
	return json.Marshal(out)
}

func (u *usage) UnmarshalJSON(b []byte) error {
	var f []float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if len(f) < 3 {
		return errShort
	}
	*u = usage{mem: average{f[0], 1}, pct: average{f[1], 1}, restarts: f[2]}
	if len(f) > 4 {
		u.cpu, u.cpuMax = average{f[3], 1}, f[4]
	}
	if len(f) > 6 {
		u.mem.n, u.pct.n, u.cpu.n = f[5], f[5], f[6]
	}
	return nil
}

// tidy drops digits nobody reads: whole numbers stay as they are, others keep one decimal
// from 100 up, two from 1 up and four significant digits below.
func tidy(v float64) float64 {
	a := math.Abs(v)
	digits := 1
	switch {
	case v == math.Trunc(v):
		return v
	case a < 1:
		digits = 4 - int(math.Ceil(math.Log10(a)))
	case a < 100:
		digits = 2
	}
	p := math.Pow10(digits)
	if r := math.Round(v*p) / p; !math.IsNaN(r) && !math.IsInf(r, 0) {
		return r
	}
	return v
}
