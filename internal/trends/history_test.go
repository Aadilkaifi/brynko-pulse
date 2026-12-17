// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package trends

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// day is a History whose clock the test moves.
type day struct {
	*History
	t   time.Time
	dir string
}

func startDay(t *testing.T, dir string, at time.Time) *day {
	t.Helper()
	d := &day{t: at, dir: dir}
	d.History = newHistory(dir, quiet, func() time.Time { return d.t })
	return d
}

var noon = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func value(v float64) *float64 { return &v }

func site(v float64, well bool) Reading {
	return Reading{ID: "site", Type: "http", Well: well, Value: "response_ms", Unit: "ms", V: &v}
}

// minute lets the minute pass and closes it.
func (d *day) minute(use ...ContainerUse) {
	d.t = d.t.Truncate(time.Minute).Add(time.Minute)
	d.Minute(d.t, use)
}

func (d *day) past(t *testing.T, level int) Past {
	t.Helper()
	p, err := ReadPast(d.dir, Levels[level], time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// short writes points as "12:00 v/max up" for comparing.
func short(s Series) string {
	var out []string
	for _, p := range s.Points {
		line := p.At.Format("15:04")
		if p.V != nil {
			line += fmt.Sprintf(" %g/%g", *p.V, *p.Max)
		}
		if p.TrafficCounts != nil {
			line += fmt.Sprintf(" n%d s5:%d b%v", p.N, p.S5, p.B)
		}
		if p.Up != nil {
			line += fmt.Sprintf(" up%g", *p.Up)
		}
		out = append(out, line)
	}
	return strings.Join(out, "; ")
}

func TestHistoryByTheMinute(t *testing.T) {
	d := startDay(t, t.TempDir(), noon)
	d.Record("site", site(100, true))
	d.t = d.t.Add(20 * time.Second)
	d.Record("site", site(201, false))
	d.Record("web", Reading{ID: "web", Type: "service", Well: true})
	d.minute(ContainerUse{Name: "api", MemBytes: 100, MemPct: 5, Restarts: 1})
	d.minute(ContainerUse{Name: "api", CPU: value(3.25), MemBytes: 300, MemPct: 15, Restarts: 2}) // no new check: the last stands
	d.Record("site")                                                                              // says nothing any more
	d.minute()
	p := d.past(t, 0)
	if got, want := short(p.Series("site")), "12:00 150.5/201 up0.5; 12:01 201/201 up0"; got != want {
		t.Errorf("site: %s\nwant  %s", got, want)
	}
	if got, want := short(p.Series("web")), "12:00 up1; 12:01 up1; 12:02 up1"; got != want {
		t.Errorf("web: %s\nwant %s", got, want)
	}
	if s := p.Series("site"); s.Type != "http" || s.Kind != KindValue || s.Value != "response_ms" || s.Unit != "ms" {
		t.Errorf("about site: %+v", s)
	}
	c := p.Containers(nil)
	if len(c) != 1 || len(c[0].Points) != 2 || c[0].Points[0].CPU != nil || *c[0].Points[1].CPU != 3.25 || c[0].Points[1].Restarts != 2 {
		t.Errorf("containers: %+v", c)
	}
	line, _ := json.Marshal(p.Series("web").Points[0])
	if string(line) != `{"at":"2026-12-15T12:00:00Z","up":1}` {
		t.Errorf("a point without a value: %s", line)
	}
}

func TestHistoryTrafficAddsUp(t *testing.T) {
	d := startDay(t, t.TempDir(), noon)
	at := noon.Unix()
	for i := range 30 {
		d.Count("shop", at+int64(i), traffic.Row{Status: 200, Took: 25, Timed: true})
	}
	d.Following("shop", d.t)
	d.Record("shop", Reading{ID: "shop", Type: "traffic", Well: true})
	d.minute()
	d.Following("shop", d.t) // a quiet minute is known to be quiet
	d.Count("shop", at+50, traffic.Row{Status: 503})
	d.minute()
	for range 20 {
		d.Following("shop", d.t)
		d.minute()
	}
	p := d.past(t, 0)
	if got, want := short(p.Series("shop")), "12:00 n31 s5:1 bmap[3:30] up1; 12:01 n0 s5:0 bmap[] up1; "; !strings.HasPrefix(got, want) {
		t.Errorf("by the minute: %s\nwant it to start with %s", got, want)
	}
	if got, want := short(d.past(t, 1).Series("shop")), "12:00 n31 s5:1 bmap[3:30] up1; 12:15 n0 s5:0 bmap[] up1"; got != want {
		t.Errorf("by the quarter: %s\nwant %s", got, want)
	}
	line, _ := json.Marshal(p.Series("shop").Points[0])
	if want := `{"at":"2026-12-15T12:00:00Z","n":31,"s2":30,"s3":0,"s4":0,"s5":1,"timed":30,"b":{"3":30},"up":1}`; string(line) != want {
		t.Errorf("point %s\nwant  %s", line, want)
	}
}

// A request logged after its quarter was written still counts there, once.
func TestHistoryLateRequests(t *testing.T) {
	d := startDay(t, t.TempDir(), noon)
	for range 16 {
		d.Following("shop", d.t)
		d.Record("shop", Reading{ID: "shop", Type: "traffic", Well: true})
		d.minute()
	}
	d.Count("shop", noon.Unix()+60*14, traffic.Row{Status: 500})
	d.minute()
	if got, want := short(d.past(t, 1).Series("shop")), "12:00 n1 s5:1 bmap[] up1; 12:15 n0 s5:0 bmap[] up1"; got != want {
		t.Errorf("by the quarter: %s\nwant %s", got, want)
	}
}

// While pulse is stopped there are no points, at any level: a gap is not downtime. And the
// averages that were open when it stopped are not lost.
func TestHistoryRestartsAndGaps(t *testing.T) {
	dir := t.TempDir()
	d := startDay(t, dir, noon)
	for i := range 5 {
		d.Record("site", site(float64(100+i*10), true))
		d.minute()
	}
	d.t = d.t.Add(10 * time.Second)
	d.Record("site", site(150, true))
	d.Close() // 12:05:10, in the middle of everything

	d = startDay(t, dir, noon.Add(7*time.Minute+30*time.Second)) // soon back: the same quarter
	d.Record("site", site(300, false))
	for range 10 {
		d.minute()
	}
	d.Close()
	if got, want := short(d.past(t, 1).Series("site")), "12:00 225/300 up0.4286; 12:15 300/300 up0"; got != want {
		t.Errorf("a restart inside a quarter: %s\nwant %s", got, want)
	}

	d = startDay(t, dir, noon.Add(3*time.Hour)) // long away
	d.Record("site", site(50, true))
	d.minute()
	if got, want := short(d.past(t, 1).Series("site")), "12:00 225/300 up0.4286; 12:15 300/300 up0; 15:00 50/50 up1"; got != want {
		t.Errorf("after a long stop: %s\nwant %s", got, want)
	}
	if got, want := short(d.past(t, 2).Series("site")), "12:00 234.4/300 up0.375; 15:00 50/50 up1"; got != want {
		t.Errorf("by the hour: %s\nwant %s", got, want)
	}
	if got := short(d.past(t, 0).Series("site")); strings.Contains(got, "12:06") || strings.Contains(got, "13:") {
		t.Errorf("readings while pulse was stopped: %s", got)
	}
}

func TestHistoryNothingIsSaidOfTheTimeBeforeTheStart(t *testing.T) {
	d := startDay(t, t.TempDir(), noon)
	d.Record("site", site(50, true))
	d.Count("shop", noon.Unix()-180, traffic.Row{Status: 200}) // a request from before
	d.minute()
	if got, want := short(d.past(t, 0).Series("site")), "12:00 50/50 up1"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

func TestHistoryOfAChangedOrRemovedMonitor(t *testing.T) {
	d := startDay(t, t.TempDir(), noon)
	d.Record("x", Reading{ID: "x", Type: "file", Well: true, Value: "age", Unit: "s", V: value(1000)})
	d.Record("db", Reading{ID: "db", Type: "database", Well: true, Value: "connections", V: value(5)},
		Reading{ID: "db:replica_delay_s", Type: "database", Well: true, Value: "replica_delay_s", Unit: "s", V: value(0)})
	d.minute()
	d.Record("x", Reading{ID: "x", Type: "file", Well: true, Value: "size_bytes", Unit: "bytes", V: value(7)})
	d.minute()
	p := d.past(t, 0)
	if s := p.Series("x"); s.Unit != "bytes" || short(s) != "12:01 7/7 up1" {
		t.Errorf("another value starts again: %+v %s", s, short(s))
	}
	if got := short(p.Series("db:replica_delay_s")); got != "12:00 0/0 up1; 12:01 0/0 up1" {
		t.Errorf("beside the main value: %s", got)
	}
	d.Keep([]string{"x"}, []string{"x"})
	d.minute()
	p = d.past(t, 0)
	if got := short(p.Series("db")); got != "12:00 5/5 up1; 12:01 5/5 up1" || p.About["db"].Gone == 0 || p.About["db:replica_delay_s"].Gone == 0 {
		t.Errorf("a removed monitor: %s, %+v", got, p.About["db"])
	}
	d.t = d.t.Add(100 * 24 * time.Hour)
	d.Keep([]string{"x"}, []string{"x"})
	d.minute()
	if about := d.past(t, 0).About; about["db"] != nil || about["x"] == nil {
		t.Errorf("long after: %v", about)
	}
}

func TestHistoryIsPruned(t *testing.T) {
	dir := t.TempDir()
	d := startDay(t, dir, noon)
	d.Record("site", site(1, true))
	for range 27 * 4 { // a minute in every quarter of an hour
		d.minute()
		d.t = d.t.Add(14 * time.Minute)
	}
	data, err := os.ReadFile(filepath.Join(dir, "series-minute.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "\n"); n < 24*4 || n >= 27*4 {
		t.Errorf("%d readings kept after 27 hours", n)
	}
	if first, _ := firstMoment(filepath.Join(dir, "series-minute.jsonl"), 0); first < noon.Add(2*time.Hour).Unix() {
		t.Errorf("the first minute kept is %s", time.Unix(first, 0).UTC())
	}
	if n := len(d.past(t, 2).Series("site").Points); n != 27 {
		t.Errorf("%d hours, want 27", n)
	}
}

// A line cut short by a power cut costs that line, and not the next one.
func TestHistoryAfterAPowerCut(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "series-minute.jsonl")
	good := `{"at":` + fmt.Sprint(noon.Unix()) + `,"m":{"site":[1,5]}}`
	os.WriteFile(path, []byte(good+"\n"+good[:30]), 0o640)
	d := startDay(t, dir, noon.Add(2*time.Minute))
	d.Record("site", site(7, true))
	d.minute()
	if got, want := short(d.past(t, 0).Series("site")), "12:00 5/5 up1; 12:02 7/7 up1"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

func TestStoredNumbersComeBack(t *testing.T) {
	for _, want := range []mark{
		{up: average{1, 1}}, {up: average{1, 1}, v: average{5, 1}, max: 5}, {up: average{0, 1}, v: average{5, 1}, max: 9},
		{up: average{0.5, 15}}, {up: average{0.5, 15}, v: average{-2.25, 10}, max: -1},
	} {
		data, _ := json.Marshal(&want)
		var got mark
		if err := json.Unmarshal(data, &got); err != nil || got != want {
			t.Errorf("%s gives %+v, want %+v", data, got, want)
		}
	}
	for _, want := range []usage{
		{mem: average{9, 1}, pct: average{2, 1}, restarts: 3}, {mem: average{9, 1}, pct: average{2, 1}, cpu: average{1, 1}, cpuMax: 1},
		{mem: average{9, 15}, pct: average{2, 15}, cpu: average{1, 14}, cpuMax: 8, restarts: 3},
	} {
		data, _ := json.Marshal(&want)
		var got usage
		if err := json.Unmarshal(data, &got); err != nil || got != want {
			t.Errorf("%s gives %+v, want %+v", data, got, want)
		}
	}
	for in, want := range map[float64]float64{1234567: 1234567, 1234.567: 1234.6, 91.234: 91.23, 0.0123456: 0.01235, 0: 0, -3.456: -3.46} {
		if got := tidy(in); got != want {
			t.Errorf("tidy(%v) = %v, want %v", in, got, want)
		}
	}
}

// How much a busy server stores: 40 monitors (two of them traffic) and 40 containers.
func TestHistoryStaysSmall(t *testing.T) {
	dir := t.TempDir()
	d := startDay(t, dir, noon)
	var use []ContainerUse
	for i := range 40 {
		use = append(use, ContainerUse{Name: fmt.Sprintf("production-service-%02d", i), CPU: value(1.234), MemBytes: 310_000_000, MemPct: 30.33})
	}
	for m := range 60 {
		for i := range 38 {
			id := fmt.Sprintf("website-number-%02d", i)
			d.Record(id, Reading{ID: id, Type: "http", Well: true, Value: "response_ms", Unit: "ms", V: value(90.123 + float64(m*i))})
		}
		for i := range 2 {
			for k := range 100 {
				d.Count(fmt.Sprintf("traffic-%d", i), d.t.Unix(), traffic.Row{Status: 200, Took: float64(k * k), Timed: true})
			}
		}
		d.minute(use...)
	}
	fi, err := os.Stat(filepath.Join(dir, "series-minute.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if perDay := fi.Size() * 24; perDay > 10<<20 {
		t.Errorf("%d MB for a day of minutes", perDay>>20)
	} else {
		t.Logf("%.1f MB for a day of minutes", float64(perDay)/(1<<20))
	}
}

// The clock was two days ahead when pulse started, and is put right: recording goes on at once.
func TestHistoryGoesOnAfterTheClockIsSetBack(t *testing.T) {
	d := startDay(t, t.TempDir(), noon.Add(48*time.Hour))
	d.Record("site", site(10, true))
	d.minute()
	d.t = noon
	for range 5 {
		d.Record("site", site(20, true))
		d.minute()
	}
	n := 0
	for _, p := range d.past(t, 0).Series("site").Points {
		if p.At.Before(noon.Add(time.Hour)) {
			n++
		}
	}
	if n < 5 || len(d.open) > 2 {
		t.Errorf("%d minutes recorded, %d held in memory", n, len(d.open))
	}
}

func TestOnlyTheContainersAskedFor(t *testing.T) {
	d := startDay(t, t.TempDir(), noon)
	d.minute(ContainerUse{Name: "api"}, ContainerUse{Name: "db"})
	p := d.past(t, 0)
	if all, one := p.Containers(nil), p.Containers([]string{"db", "gone"}); len(all) != 2 || len(one) != 1 || one[0].Name != "db" {
		t.Errorf("%v, %v", all, one)
	}
}
