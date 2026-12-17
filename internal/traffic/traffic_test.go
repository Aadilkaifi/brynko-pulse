// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package traffic

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type options struct {
	Step     int64    `json:"step"`
	PageStep int64    `json:"page_step"`
	Since    int64    `json:"since"`
	Zone     int      `json:"tz_seconds"`
	Ignore   []string `json:"ignore"`
}

// summarize gives the answer every program gives for a whole log, its lines sorted by byte.
func summarize(text string, f Format, o options) string {
	body, partial := "", text
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		body, partial = text[:i], text[i+1:]
	}
	p := NewParser(f)
	p.Zone = o.Zone
	minutes := map[int64]*Tally{}
	pages := map[int64]*Pages[Tally]{}
	var failed []string
	var read, understood, left, first, last int64
	for _, line := range strings.Split(body, "\n") {
		row, what := p.Line(line)
		if what == Skipped {
			continue
		}
		read++
		if what == Unknown {
			continue
		}
		understood++
		if first == 0 || row.At < first {
			first = row.At
		}
		last = max(last, row.At)
		if row.At < o.Since {
			continue
		}
		if Ignored(row.Path, o.Ignore) {
			left++
			continue
		}
		at, slot := Floor(row.At, o.Step), Floor(row.At, o.PageStep)
		if minutes[at] == nil {
			minutes[at] = &Tally{}
		}
		minutes[at].Add(row)
		if pages[slot] == nil {
			pages[slot] = &Pages[Tally]{Max: 300}
		}
		page := Page(row.Path)
		pages[slot].Get(page).Add(row)
		if row.Status >= 500 {
			took := ""
			if row.Timed {
				took = fmt.Sprint(int64(row.Took + 0.5))
			}
			failed = append(failed, fmt.Sprintf("X\t%d\t%d\t%s\t%s\t%s", row.At, row.Status, row.Method, page, took))
		}
	}
	var out []string
	for at, t := range minutes {
		out = append(out, fmt.Sprintf("M\t%d\t%s", at, columns(t)))
	}
	for at, slot := range pages {
		for page, t := range slot.All() {
			out = append(out, fmt.Sprintf("P\t%d\t%s\t%s", at, page, columns(t)))
		}
	}
	out = append(out, failed[max(0, len(failed)-20):]...)
	if f.Kind == kindW3C {
		out = append(out, "F\t"+strings.Join(p.Columns(), " "))
	}
	out = append(out, fmt.Sprintf("S\t%d\t%d\t%d\t%d\t%d\t%d", read, understood, left, first, last, len(partial)))
	sort.Strings(out)
	return strings.Join(out, "\n") + "\n"
}

func columns(t *Tally) string {
	var b []string
	for i, n := range t.B {
		if n > 0 {
			b = append(b, fmt.Sprintf("%d:%d", i, n))
		}
	}
	return fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%d\t%s", t.N, t.S2, t.S3, t.S4, t.S5, t.Timed, strings.Join(b, ","))
}

// The sample logs bind this package to every other program that reads logs by these rules.
func TestSampleLogs(t *testing.T) {
	cases, err := filepath.Glob(filepath.Join("testdata", "*", "case.json"))
	if err != nil || len(cases) < 11 {
		t.Fatalf("%d sample logs, %v", len(cases), err)
	}
	for _, path := range cases {
		dir := filepath.Dir(path)
		t.Run(filepath.Base(dir), func(t *testing.T) {
			var c struct {
				Format  Format  `json:"format"`
				Options options `json:"options"`
			}
			raw, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(raw, &c) != nil {
				t.Fatalf("case.json: %v", err)
			}
			input, err := os.ReadFile(filepath.Join(dir, "input.txt"))
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join(dir, "expected.tsv"))
			if err != nil {
				t.Fatal(err)
			}
			if got := summarize(string(input), c.Format, c.Options); got != string(want) {
				g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
				for i := range max(len(g), len(w)) {
					if i >= len(g) || i >= len(w) || g[i] != w[i] {
						t.Fatalf("line %d differs\n got %q\nwant %q", i+1, at(g, i), at(w, i))
					}
				}
			}
		})
	}
}

func at(l []string, i int) string {
	if i < len(l) {
		return l[i]
	}
	return "(no line)"
}

func place(i int) *int { return &i }

var combined = Format{V: 1, Kind: kindFields, Time: &Field{At: place(3), As: "clf"}, Request: &Field{At: place(4)},
	Status: &Field{At: place(5)}}

func TestTimes(t *testing.T) {
	const want = 1797330240 // 2026-12-15 10:24:00 UTC
	for _, c := range []struct {
		as, text string
		zone     int64
		want     int64
		ok       bool
	}{
		{"clf", "15/Dec/2026:15:54:00 +0530", 0, want, true},
		{"clf", "15/Dec/2026:15:54:00.655 +05:30", 0, want, true},
		{"clf", "15/Dec/2026:15:54:00", 19800, want, true},
		{"clf", "15/Dec/2026:15:54:00 +05", 19800, want, true},
		{"clf", "15/dec/2026:15:54:00", 0, 0, false},
		{"clf", "15/Foo/2026:15:54:00", 0, 0, false},
		{"clf", "32/Dec/2026:15:54:00", 0, 0, false},
		{"clf", "15/Dec/2026:24:54:00", 0, 0, false},
		{"iso", "2026-12-15T10:24:00Z", 19800, want, true},
		{"iso", "2026-12-15 10:24:00,5Z", 19800, want, true},
		{"iso", "2026-12-15T06:54:00.123-03:30", 0, want, true},
		{"iso", "2026-12-15T10:24", 0, 0, false},
		{"iso", "2026-12-15X10:24:00", 0, 0, false},
		{"epoch", "1797330240.999", 0, want, true},
		{"epoch_ms", "1797330240999", 0, want, true},
		{"epoch", "-", 0, 0, false},
		{"epoch", "99999999999999999999999999", 0, 0, false},
		{"iso", "", 0, 0, false},
		{"iso", "1969-12-31T23:59:59Z", 0, -1, true},
		{"iso", "0000-01-01T00:00:00Z", 0, -62167219200, true},
	} {
		got, ok := epoch(c.text, c.as, c.zone)
		if got != c.want || ok != c.ok {
			t.Errorf("%s %q = %d %v, want %d %v", c.as, c.text, got, ok, c.want, c.ok)
		}
	}
	if Floor(-1, 60) != -60 || Floor(119, 60) != 60 {
		t.Error("slots start at whole steps, before 1970 too")
	}
}

func TestPages(t *testing.T) {
	for path, want := range map[string]string{
		"/": "/", "/orders/48213": "/orders/*", "/users/jane%40example.com/edit": "/users/*/edit",
		"/u/a@b.c": "/u/*", "/item/9f8e7d6c-5b4a": "/item/*", "/item/deadbeef": "/item/deadbeef",
		"/t/a1b2c3d4e5f6g7h8": "/t/*", "/t/a1b2c3d4-e5f6g7h8": "/t/a1b2c3d4-e5f6g7h8",
		"/t/summer_sale_2026_with_a_long_name_x": "/t/*", "/app/logo.PNG": "/app/*", "/app/page.php": "/app/page.php",
		"/css/": "/css/", "/a/b/c/d/e/f/g/h": "/a/b/c/d/e/f/g/h", "/a/b/c/d/e/f/g/h/i.css": "/a/b/c/d/e/f/g/h/*",
		None: None, Other: Other, "/" + strings.Repeat("x", 119): "/" + strings.Repeat("x", 119),
		"/" + strings.Repeat("x", 120): Other,
	} {
		if got := Page(path); got != want {
			t.Errorf("Page(%q) = %q, want %q", path, got, want)
		}
	}
	for path, want := range map[string]string{
		"/a?token=x": "/a", "/a;jsessionid=x": "/a", "/a#b": "/a", "": None, "*": Other, "/a\x01": Other,
		"https://shop.example.com/a?b": "/a", "http://shop.example.com": "/", "?x": None, "://x": Other,
	} {
		if got := barePath(path); got != want {
			t.Errorf("barePath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestIgnored(t *testing.T) {
	list := []string{"/health", "/images/*"}
	for path, want := range map[string]bool{"/health": true, "/healthz": false, "/images/a/b": true, "/images": false} {
		if Ignored(path, list) != want {
			t.Errorf("%s: want %v", path, want)
		}
	}
}

func TestPercentiles(t *testing.T) {
	var none Tally
	if _, ok := none.Percentile(0.5); ok {
		t.Error("no timed requests, no percentile")
	}
	var one Tally
	one.Add(Row{Status: 200, Took: 60, Timed: true}) // the bucket from 50 to 75
	if v, _ := one.Percentile(0.5); v != 63 {        // 62.5, rounded up
		t.Errorf("half of one request in 50 to 75 is %v", v)
	}
	var many Tally
	for range 90 {
		many.Add(Row{Status: 200, Took: 1, Timed: true})
	}
	for range 10 {
		many.Add(Row{Status: 500, Took: 999999, Timed: true})
	}
	if v, _ := many.Percentile(0.45); v != 3 { // half way through 0 to 5: 2.5
		t.Errorf("0.45 = %v", v)
	}
	if v, _ := many.Percentile(0.95); v != 60000 {
		t.Errorf("slower than every edge = %v", v)
	}
	sum := one
	sum.Merge(many)
	if sum.N != 101 || sum.S5 != 10 || sum.Timed != 101 || sum.B[0] != 90 || sum.B[Buckets-1] != 10 {
		t.Errorf("merged %+v", sum)
	}
}

func TestFormatIsChecked(t *testing.T) {
	for name, text := range map[string]string{
		"newer version":     `{"v":2,"kind":"fields"}`,
		"unknown kind":      `{"v":1,"kind":"xml"}`,
		"no status":         `{"v":1,"kind":"fields","time":{"at":0}}`,
		"json with at":      `{"v":1,"kind":"json","time":{"at":0},"status":{"key":"s"}}`,
		"fields with key":   `{"v":1,"kind":"fields","time":{"key":"t"},"status":{"at":1}}`,
		"separator":         `{"v":1,"kind":"fields","sep":"#","time":{"at":0},"status":{"at":1}}`,
		"unit":              `{"v":1,"kind":"fields","time":{"at":0},"status":{"at":1},"took":{"at":2,"unit":"min"}}`,
		"w3c without date":  `{"v":1,"kind":"w3c","columns":["time","sc-status"]}`,
		"w3c with a field":  `{"v":1,"kind":"w3c","columns":["date","time","sc-status"],"took":{"at":1}}`,
		"columns elsewhere": `{"v":1,"kind":"json","columns":["a"],"time":{"key":"t"},"status":{"key":"s"}}`,
	} {
		var f Format
		if err := json.Unmarshal([]byte(text), &f); err != nil {
			t.Fatal(err)
		}
		if f.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := combined.Validate(); err != nil {
		t.Errorf("combined: %v", err)
	}
}

// Broken and hostile lines: never a panic, never a request that was not there.
func FuzzLine(f *testing.F) {
	for _, s := range []string{`"`, `[`, `"\`, `a "b`, `1.2.3.4 - - [15/Dec/2026:10:24:00 +0000] "GET /x HTTP/1.1" 200 1 "-" "-"`,
		`{"ts":1797330240,"status":200,"uri":"\`, `#Fields: `, "\x00\xff", `"status"`, `"status" : `, "[]]]", `:::"status":`} {
		f.Add(s)
	}
	jsonFormat := Format{V: 1, Kind: kindJSON, Time: &Field{Key: "ts", As: "epoch"}, Status: &Field{Key: "status"},
		Path: &Field{Key: "uri"}, Took: &Field{Key: "d"}}
	bracket := Format{V: 1, Kind: kindFields, Base: "bracket", Time: &Field{At: place(0)}, Status: &Field{At: place(-2)},
		Request: &Field{At: place(-1)}, Took: &Field{At: place(3), Split: "/", Part: -9, Prefix: "x"}}
	w3c := Format{V: 1, Kind: kindW3C, Columns: []string{"date", "time", "sc-status"}}
	f.Fuzz(func(t *testing.T, line string) {
		for _, format := range []Format{combined, jsonFormat, bracket, w3c} {
			p := NewParser(format)
			row, what := p.Line(line)
			if what == Understood && (row.Status < 100 || row.Status > 599 || row.Path == "" || len(Page(row.Path)) > maxPage) {
				t.Errorf("%q gave %+v", line, row)
			}
			if row.Timed && (row.Took < 0 || math.IsNaN(row.Took)) {
				t.Errorf("%q took %v", line, row.Took)
			}
		}
	})
}

func BenchmarkLine(b *testing.B) {
	f := combined
	f.Took = &Field{At: place(9), Prefix: "rt="}
	p := NewParser(f)
	const line = `203.0.113.1 - - [15/Dec/2026:15:54:03 +0530] "GET /api/orders/48213?token=x HTTP/1.1" 200 512 "https://ref.example/?q=1" "Mozilla/5.0 (X11; \"quoted\" Linux) [x]" rt=0.420`
	var t Tally
	b.ReportAllocs()
	for b.Loop() {
		row, _ := p.Line(line)
		t.Add(row)
		_ = Page(row.Path)
	}
}
