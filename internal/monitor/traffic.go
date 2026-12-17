// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/duration"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

const (
	defaultTrafficWindow = 5 * time.Minute
	defaultMinRequests   = 20

	trafficSlots    = 60 // the window is kept in about this many parts
	minTrafficSlot  = 10 * time.Second
	maxErrorPages   = 50 // pages with errors kept in one part of the window
	shownErrorPages = 5

	// A line's own time is used when it is near the present. A web server writes a line when
	// the request ends, and some put the time it began in it.
	maxLineAge   = 15 * time.Minute
	maxLineAhead = time.Minute

	// trafficGrace is how long a log being followed may be away, as while it is rotated or
	// its container is replaced, before that counts as a problem.
	trafficGrace = time.Minute
	// strangeLines is how many lines must be read, with none of them a request, before the
	// description of the log is called wrong.
	strangeLines = 20
	sampleBytes  = 64 << 10
)

// TrafficRecorder keeps requests by the minute, for the history.
type TrafficRecorder interface {
	// Following says the log is being read at this moment, so a minute without requests
	// is known to have had none.
	Following(id string, now time.Time)
	// Count adds one request at a time in seconds since 1970.
	Count(id string, at int64, r traffic.Row)
}

// trafficMonitor follows a web access log, from a file or a container, and counts its
// requests, errors and response times over the window.
type trafficMonitor struct {
	id       string
	source   config.LogSource
	format   traffic.Format
	ignore   []string
	window   time.Duration
	min      int64
	whole    bool // the conditions count requests, so they need a whole window
	timed    bool // the conditions compare response times
	recorder TrafficRecorder
	log      *slog.Logger
	docker   *http.Client
	now      func() time.Time

	*trafficState
}

// trafficState is what a traffic monitor has read. A changed configuration makes a new
// monitor, which takes this over when it reads the same log in the same way.
type trafficState struct {
	following sync.Mutex // held by the one Watch that reads the log
	tail      fileTail
	stream    containerLog

	mu       sync.Mutex
	parser   *traffic.Parser
	slots    map[int64]*trafficSlot // by start time
	watching bool
	since    time.Time // the log has been followed without a break since then; zero: it is not
	lastOK   time.Time
	err      error // why it cannot be read now
}

// trafficSlot is one part of the window.
type trafficSlot struct {
	tally   traffic.Tally
	ignored int64
	strange int64 // lines that are not requests
	failed  traffic.Pages[int64]
}

func newTraffic(m config.Monitor, d Deps) (Checker, error) {
	if m.Source == nil || m.Format == nil {
		return nil, errors.New("a traffic monitor needs a source and a format")
	}
	if err := m.Format.Validate(); err != nil {
		return nil, fmt.Errorf("format: %w", err)
	}
	if m.Source.Container != "" && runtime.GOOS == "windows" {
		return nil, fmt.Errorf("reading a container's log on Windows: %w yet", ErrNotAvailable)
	}
	c := &trafficMonitor{id: m.ID, source: *m.Source, format: *m.Format, ignore: m.Ignore,
		window: orDur(m.Window, defaultTrafficWindow), min: int64(m.MinRequests), recorder: d.Traffic, log: d.Log,
		docker: DockerClient(0), now: time.Now}
	if c.min == 0 {
		c.min = defaultMinRequests
	}
	if c.log == nil {
		c.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	for _, text := range []string{m.AlertWhen, m.ClearWhen} {
		if cond, err := rule.Parse(text); err == nil {
			c.whole = c.whole || cond.Metric == "requests" || cond.Metric == "requests_per_min"
			c.timed = c.timed || cond.Metric == "typical_ms" || cond.Metric == "slow_ms"
		}
	}
	c.trafficState = &trafficState{parser: traffic.NewParser(c.format), slots: map[int64]*trafficSlot{},
		tail: fileTail{path: c.source.File, opener: opener(d.Platform)}, stream: containerLog{name: c.source.Container}}
	return c, nil
}

// Adopt goes on from what prev has read, when prev is the same log read in the same way.
func (c *trafficMonitor) Adopt(prev Checker) {
	if p, ok := prev.(*trafficMonitor); ok && p.window == c.window && reflect.DeepEqual(p.source, c.source) &&
		reflect.DeepEqual(p.format, c.format) && slices.Equal(p.ignore, c.ignore) {
		c.trafficState = p.trafficState
	}
}

// Watch follows the log until ctx ends.
func (c *trafficMonitor) Watch(ctx context.Context, _ func()) {
	c.following.Lock() // the monitor this one replaced may still be on its last line
	defer c.following.Unlock()
	c.mu.Lock()
	c.watching = true
	c.mu.Unlock()
	if c.source.Container != "" {
		c.stream.follow(ctx, c.docker, func(text string) {
			// After Docker was away the lines of that time come at once. They are too late for the
			// values of now, and would look like a rush of requests there.
			if at, err := time.Parse(dockerTime, c.stream.last); err == nil && c.now().Sub(at) > maxLineAge {
				return
			}
			c.line(text)
		}, c.heard)
		return
	}
	defer c.tail.close()
	c.tail.follow(ctx, c.line, func(err error) { c.heard(readable(c.source.File, err)) })
}

// readable words why a log cannot be read, and what to do about it.
func readable(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s does not exist", path)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%s may not be read by pulse. To let pulse read web logs, run: sudo pulse install --logs", path)
	}
	return err
}

// heard notes whether the log can be read right now.
func (c *trafficMonitor) heard(err error) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if c.err == nil {
			c.log.Info("a web log cannot be read for now", "monitor", c.id, "reason", err.Error())
		}
		c.err = err
		return
	}
	if c.since.IsZero() || now.Sub(c.lastOK) > trafficGrace {
		c.since = now // what came in the meantime is not known
	}
	c.err, c.lastOK = nil, now
	if c.recorder != nil {
		c.recorder.Following(c.id, now)
	}
}

// line counts one line. Nothing of it is kept but its numbers and, for an error, its page.
func (c *trafficMonitor) line(text string) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	_, c.parser.Zone = now.Zone()
	row, what := c.parser.Line(text)
	at := now.Unix()
	switch what {
	case traffic.Skipped:
		return
	case traffic.Unknown:
		c.slot(at, now).strange++
		return
	}
	if row.At >= now.Add(-maxLineAge).Unix() && row.At <= now.Add(maxLineAhead).Unix() {
		at = row.At
	}
	slot := c.slot(at, now)
	if traffic.Ignored(row.Path, c.ignore) {
		slot.ignored++
		return
	}
	slot.tally.Add(row)
	if row.Status >= 500 {
		*slot.failed.Get(traffic.Page(row.Path))++
	}
	if c.recorder != nil {
		c.recorder.Count(c.id, at, row)
	}
}

func (c *trafficMonitor) step() int64 {
	return int64(max(minTrafficSlot, c.window/trafficSlots) / time.Second)
}

// from is the start of the window that ends now, on a slot's edge.
func (c *trafficMonitor) from(now time.Time) int64 {
	return traffic.Floor(now.Unix(), c.step()) - int64(c.window/time.Second) + c.step()
}

// slot is the part of the window at falls in. Starting a new one drops those that have left it.
func (c *trafficMonitor) slot(at int64, now time.Time) *trafficSlot {
	at = traffic.Floor(at, c.step())
	s := c.slots[at]
	if s == nil {
		from := min(c.from(now), now.Add(-maxLineAge).Unix())
		maps.DeleteFunc(c.slots, func(start int64, _ *trafficSlot) bool { return start < from-c.step() })
		s = &trafficSlot{failed: traffic.Pages[int64]{Max: maxErrorPages}}
		c.slots[at] = s
	}
	return s
}

// Check gives the values of the window that ends now.
func (c *trafficMonitor) Check(context.Context) (rule.Values, error) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.watching {
		return nil, ErrNotReady
	}
	if c.err != nil && (c.lastOK.IsZero() || now.Sub(c.lastOK) > trafficGrace) {
		if errors.Is(c.err, errContainerStopped) || errors.Is(c.err, errNoContainer) {
			return nil, c.err
		}
		return nil, &Blind{c.err}
	}
	if c.since.IsZero() {
		return nil, ErrNotReady
	}
	sum, strange, ignored := c.sum(now)
	watched := now.Sub(c.since)
	enough := sum.N
	if c.timed {
		enough = sum.Timed
	}
	if c.source.File != "" && strange >= strangeLines && sum.N+ignored == 0 {
		return nil, &Blind{fmt.Errorf("format does not fit %s: none of the %d lines read is a request with a time and a result code",
			c.source.File, strange)}
	}
	if watched < c.window && (c.whole || watched < time.Minute || enough < c.min) {
		return nil, ErrNotReady
	}

	seconds := min(float64(now.Unix()-c.from(now)), watched.Seconds())
	v := rule.Values{"requests": float64(sum.N), "errors": float64(sum.S5),
		"requests_per_min": float64(sum.N) / (max(seconds, 1) / 60)}
	if sum.N > 0 {
		v["error_pct"] = 100 * float64(sum.S5) / float64(sum.N)
	}
	if typical, ok := sum.Percentile(0.5); ok {
		v["typical_ms"] = typical
		v["slow_ms"], _ = sum.Percentile(0.95)
	}
	return v, c.notJudged(sum, strange)
}

// notJudged says which values rest on too few requests, or nil when none does.
func (c *trafficMonitor) notJudged(sum traffic.Tally, strange int64) error {
	span := duration.Format(c.window)
	switch {
	case sum.N < c.min:
		why := fmt.Sprintf("%s in %s, fewer than %d", count(sum.N, "request"), span, c.min)
		if strange > sum.N {
			why += fmt.Sprintf("; %s not a request", count(strange, "line was", "lines were"))
		}
		return &NotJudged{Metrics: []string{"error_pct", "typical_ms", "slow_ms"}, Why: why}
	case sum.Timed < c.min:
		return &NotJudged{Metrics: []string{"typical_ms", "slow_ms"}, Why: fmt.Sprintf(
			"%s with a response time in %s, fewer than %d", count(sum.Timed, "request"), span, c.min)}
	}
	return nil
}

// count words a number of things; many is the word for all but one, one+"s" when left out.
func count(n int64, one string, many ...string) string {
	if n == 1 {
		return "1 " + one
	}
	if len(many) > 0 {
		return fmt.Sprintf("%d %s", n, many[0])
	}
	return fmt.Sprintf("%d %ss", n, one)
}

func (c *trafficMonitor) sum(now time.Time) (sum traffic.Tally, strange, ignored int64) {
	from := c.from(now)
	for at, s := range c.slots {
		if at >= from {
			sum.Merge(s.tally)
			strange += s.strange
			ignored += s.ignored
		}
	}
	return sum, strange, ignored
}

// Explain names the pages with the most errors in the window.
func (c *trafficMonitor) Explain(metric string) string {
	if metric != "error_pct" && metric != "errors" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	from, pages := c.from(c.now()), map[string]int64{}
	for at, s := range c.slots {
		if at < from {
			continue
		}
		for page, n := range s.failed.All() {
			pages[page] += *n
		}
	}
	names := slices.SortedFunc(maps.Keys(pages), func(a, b string) int {
		return cmp.Or(cmp.Compare(pages[b], pages[a]), cmp.Compare(a, b))
	})
	var top []string
	for _, p := range names[:min(len(names), shownErrorPages)] {
		top = append(top, fmt.Sprintf("%s %d", plainPage(p), pages[p]))
	}
	if len(top) == 0 {
		return ""
	}
	return "most errors: " + strings.Join(top, ", ")
}

// plainPage makes a page safe to show in a message. Visitors choose the paths they ask for,
// so nothing in one may act as markup, a mention or a hidden character.
func plainPage(p string) string {
	return strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) || strings.ContainsRune("<>&@`|\\\"'", r) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(p, "?"))
}

// Test looks at the log once, for a try before the monitor runs: it must be readable, and
// its last lines must fit the description.
func (c *trafficMonitor) Test(ctx context.Context) error {
	if c.source.Container != "" {
		_, err := c.stream.inspect(ctx, c.docker)
		return err
	}
	f, err := os.Open(c.source.File)
	if err != nil {
		return readable(c.source.File, err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return err
	} else if fi.IsDir() {
		return fmt.Errorf("%s is a folder, not a log file", c.source.File)
	} else if fi.Size() > sampleBytes {
		if _, err := f.Seek(-sampleBytes, io.SeekEnd); err != nil {
			return err
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, sampleBytes))
	if err != nil {
		return err
	}
	var lines lineSplitter
	var read, understood int
	p := traffic.NewParser(c.format)
	lines.write(data, func(line string) {
		switch _, what := p.Line(line); what {
		case traffic.Understood:
			understood++
			read++
		case traffic.Unknown:
			read++
		}
	})
	if read > 1 && understood == 0 { // the first may be half a line
		return fmt.Errorf("format does not fit %s: none of its last %d lines is a request with a time and a result code",
			c.source.File, read)
	}
	return nil
}
