// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package trends

import (
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

// Kinds of series.
const (
	KindValue   = "value"   // a number that is averaged over time
	KindTraffic = "traffic" // counts that are added up over time
)

// trafficType is the monitor type whose series holds counts.
const trafficType = "traffic"

// KindOf is the kind of series a monitor type has.
func KindOf(monitorType string) string {
	if monitorType == trafficType {
		return KindTraffic
	}
	return KindValue
}

// Series is what one monitor read over time, oldest first.
type Series struct {
	ID     string        `json:"id"`
	Type   string        `json:"type"`
	Kind   string        `json:"kind"`
	Value  string        `json:"value,omitempty"`
	Unit   string        `json:"unit,omitempty"`
	Points []SeriesPoint `json:"points"`
}

// SeriesPoint is one point of a series: a value, or the counts of a traffic monitor. Up is the
// share of its readings that were well. A time without any reading has no point.
type SeriesPoint struct {
	At  time.Time `json:"at"`
	V   *float64  `json:"v,omitempty"`
	Max *float64  `json:"max,omitempty"`
	*TrafficCounts
	Up *float64 `json:"up,omitempty"`
}

// TrafficCounts are the requests in a point's time. They add up over points and servers.
type TrafficCounts struct {
	N     int64            `json:"n"`
	S2    int64            `json:"s2"`
	S3    int64            `json:"s3"`
	S4    int64            `json:"s4"`
	S5    int64            `json:"s5"`
	Timed int64            `json:"timed"`
	B     map[string]int64 `json:"b"` // by response time bucket; those with none are left out
}

// Container is what one container used over time, oldest first.
type Container struct {
	Name   string           `json:"name"`
	Points []ContainerPoint `json:"points"`
}

// ContainerPoint is the average over a point's time. CPU is a percentage of the whole machine.
type ContainerPoint struct {
	At       time.Time `json:"at"`
	CPU      *float64  `json:"cpu,omitempty"`
	CPUMax   *float64  `json:"cpu_max,omitempty"`
	MemBytes int64     `json:"mem_bytes"`
	MemPct   float64   `json:"mem_pct"`
	Restarts int       `json:"restarts"`
}

// Past is the stored history of monitors and containers over some time.
type Past struct {
	About   map[string]*About
	moments []*moment // one for each time, oldest first
}

// ReadPast reads one level from `since` on. The newest time, which a coarser level does not
// hold yet, is put together from the minutes.
func ReadPast(dir string, l Level, since time.Time) (Past, error) {
	about, err := readAbout(dir)
	if err != nil {
		return Past{}, err
	}
	at := map[int64]*moment{}
	add := func(start int64, m *moment) {
		if at[start] == nil {
			at[start] = newMoment(start)
		}
		at[start].Merge(m)
	}
	step, stored := int64(l.Step/time.Second), int64(0)
	err = eachMoment(dir, l, since.Unix(), func(m *moment) {
		stored = max(stored, m.At+step)
		add(m.At, m)
	})
	if err == nil && l != Levels[0] {
		err = eachMoment(dir, Levels[0], max(stored, since.Unix()), func(m *moment) { add(traffic.Floor(m.At, step), m) })
	}
	if err != nil {
		return Past{}, err
	}
	p := Past{About: about}
	for _, start := range slices.Sorted(maps.Keys(at)) {
		p.moments = append(p.moments, at[start])
	}
	return p, nil
}

// MainValue reports whether a monitor's own series holds this value.
func (p Past) MainValue(id, value string) bool {
	a := p.About[id]
	return a != nil && a.Value == value
}

// Series is the history of one series; an id that was never recorded has no points.
func (p Past) Series(id string) Series {
	out := Series{ID: id, Points: []SeriesPoint{}}
	var from int64
	if a := p.About[id]; a != nil {
		out.Type, out.Value, out.Unit, from = a.Type, a.Value, a.Unit, a.From
	}
	out.Kind = KindOf(out.Type)
	for _, m := range p.moments {
		k, r := m.Monitors[id], m.Traffic[id]
		if m.At < from {
			continue
		}
		pt := SeriesPoint{At: time.Unix(m.At, 0).UTC()}
		if k != nil {
			pt.Up = number(k.up.v)
		}
		switch {
		case out.Kind == KindTraffic && r != nil:
			pt.TrafficCounts = counts(r.Tally)
		case out.Kind == KindTraffic, k == nil:
			continue // nothing is known about its requests then
		case k.v.n > 0:
			pt.V, pt.Max = number(k.v.v), number(k.max)
		}
		out.Points = append(out.Points, pt)
	}
	return out
}

func number(v float64) *float64 {
	v = tidy(v)
	return &v
}

func counts(t traffic.Tally) *TrafficCounts {
	c := &TrafficCounts{N: t.N, S2: t.S2, S3: t.S3, S4: t.S4, S5: t.S5, Timed: t.Timed, B: map[string]int64{}}
	for i, n := range t.B {
		if n > 0 {
			c.B[strconv.Itoa(i)] = n
		}
	}
	return c
}

// Containers is the history of every container seen in this time, by name.
func (p Past) Containers(names []string) []Container {
	by := map[string][]ContainerPoint{}
	for _, m := range p.moments {
		for name, u := range m.Containers {
			if len(names) > 0 && !slices.Contains(names, name) {
				continue
			}
			pt := ContainerPoint{At: time.Unix(m.At, 0).UTC(), MemBytes: int64(u.mem.v), MemPct: tidy(u.pct.v), Restarts: int(u.restarts)}
			if u.cpu.n > 0 {
				pt.CPU, pt.CPUMax = number(u.cpu.v), number(u.cpuMax)
			}
			by[name] = append(by[name], pt)
		}
	}
	out := []Container{}
	for _, name := range slices.Sorted(maps.Keys(by)) {
		out = append(out, Container{Name: name, Points: by[name]})
	}
	return out
}
