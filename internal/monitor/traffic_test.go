// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

func place(i int) *int { return &i }

var timedFormat = traffic.Format{V: 1, Kind: "fields", Time: &traffic.Field{At: place(3), As: "clf"},
	Request: &traffic.Field{At: place(4)}, Status: &traffic.Field{At: place(5)}, Took: &traffic.Field{At: place(6)}}

// seen records what a traffic monitor hands to the history.
type seen struct {
	mu        sync.Mutex
	rows      []traffic.Row
	at        []int64
	following int
}

func (s *seen) Following(string, time.Time) { s.mu.Lock(); s.following++; s.mu.Unlock() }
func (s *seen) Count(_ string, at int64, r traffic.Row) {
	s.mu.Lock()
	s.rows, s.at = append(s.rows, r), append(s.at, at)
	s.mu.Unlock()
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// trafficAt is a monitor whose clock the test moves and whose lines the test gives.
func trafficAt(t *testing.T, m config.Monitor, rec TrafficRecorder) (*trafficMonitor, *clock) {
	t.Helper()
	m.ID, m.Type = "shop", "traffic"
	if m.Source == nil {
		m.Source = &config.LogSource{File: "shop.log"}
	}
	if m.Format == nil {
		m.Format = &timedFormat
	}
	chk, _, err := New(m, Deps{Traffic: rec})
	if err != nil {
		t.Fatal(err)
	}
	c := chk.(*trafficMonitor)
	ck := &clock{t: time.Date(2026, 12, 15, 10, 24, 0, 0, time.UTC)}
	c.now = ck.now
	c.watching = true
	c.heard(nil)
	return c, ck
}

func request(at time.Time, path string, status int, seconds string) string {
	return fmt.Sprintf(`203.0.113.9 - - [%s] "GET %s HTTP/1.1" %d %s`, at.Format("02/Jan/2006:15:04:05 -0700"), path, status, seconds)
}

func judge(t *testing.T, c *trafficMonitor, alert string) (Verdict, rule.Values, error) {
	t.Helper()
	cond, err := rule.Parse(alert)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.Check(context.Background())
	if errors.Is(err, ErrNotReady) {
		return Verdict{}, nil, err
	}
	return Judge("traffic", c, cond, nil, v, err), v, nil
}

func TestTrafficValuesOverTheWindow(t *testing.T) {
	rec := &seen{}
	c, ck := trafficAt(t, config.Monitor{AlertWhen: "error_pct > 2", Ignore: []string{"/health"}}, rec)
	if _, _, err := judge(t, c, "error_pct > 2"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("nothing read yet: %v", err)
	}
	for i := range 300 { // one a second for five minutes
		ck.t = ck.t.Add(time.Second)
		status := 200
		if i%25 == 12 {
			status = 502
		}
		c.line(request(ck.t, fmt.Sprintf("/orders/%d?token=secret", i), status, "0.060"))
		c.line(request(ck.t, "/health", 500, "9"))
		c.heard(nil)
	}
	verdict, v, err := judge(t, c, "error_pct > 2")
	if err != nil || !verdict.Bad || verdict.Failed {
		t.Fatalf("verdict %+v, %v", verdict, err)
	}
	if v["errors"] != 12.0 || v["requests"] != 291.0 || // the window starts on a 10 second edge
		v["error_pct"].(float64) != 1200.0/291 || v["typical_ms"] != 63.0 || v["slow_ms"] != 74.0 {
		t.Errorf("values %v", v)
	}
	if n := v["requests_per_min"].(float64); n < 59 || n > 61 {
		t.Errorf("requests per minute %v, want 60", n)
	}
	if want := "(most errors: /orders/* 12)"; !strings.HasSuffix(verdict.Detail, want) {
		t.Errorf("detail %q, want it to end with %q", verdict.Detail, want)
	}
	if len(rec.rows) != 300 || rec.at[0] != time.Date(2026, 12, 15, 10, 24, 1, 0, time.UTC).Unix() || rec.following == 0 {
		t.Errorf("the history got %d requests", len(rec.rows))
	}
	// Ten quiet minutes later nothing of it is left, in the values or in memory.
	ck.t = ck.t.Add(30 * time.Minute)
	c.heard(nil)
	c.line(request(ck.t, "/", 200, "0.001"))
	if len(c.slots) != 1 {
		t.Errorf("%d parts of old windows kept", len(c.slots))
	}
}

func TestTrafficFewRequestsAreNotJudged(t *testing.T) {
	c, ck := trafficAt(t, config.Monitor{AlertWhen: "error_pct > 2"}, nil)
	for range 6 {
		ck.t = ck.t.Add(time.Minute)
		c.heard(nil)
	}
	for _, alert := range []string{"error_pct > 2", "slow_ms > 1", "typical_ms > 1"} {
		verdict, _, err := judge(t, c, alert)
		if err != nil || verdict.Bad || !verdict.Clear || verdict.Detail != "Not judged: 0 requests in 5m, fewer than 20" {
			t.Errorf("%s without requests: %+v %v", alert, verdict, err)
		}
	}
	c.line(request(ck.t, "/", 500, "1"))
	verdict, v, _ := judge(t, c, "error_pct > 2")
	if verdict.Bad || !strings.Contains(verdict.Detail, "1 request in 5m") || v["errors"] != 1.0 {
		t.Errorf("one failed request: %+v %v", verdict, v)
	}
	if verdict, _, _ = judge(t, c, "requests < 5"); !verdict.Bad { // a count is always judged
		t.Errorf("requests < 5 with one request: %+v", verdict)
	}
	// Enough requests, but without response times.
	for range 30 {
		c.line(request(ck.t, "/", 200, "-"))
	}
	if verdict, _, _ = judge(t, c, "slow_ms > 1"); verdict.Bad || !strings.Contains(verdict.Detail, "1 request with a response time") {
		t.Errorf("no response times: %+v", verdict)
	}
	if verdict, _, _ = judge(t, c, "error_pct > 2"); !verdict.Bad {
		t.Errorf("31 requests are enough for error_pct: %+v", verdict)
	}
}

func TestTrafficStartsBeforeTheWindowIsFullOnlyWhenItCanJudge(t *testing.T) {
	errorsOnly, ck := trafficAt(t, config.Monitor{AlertWhen: "error_pct > 2"}, nil)
	counts, ck2 := trafficAt(t, config.Monitor{AlertWhen: "requests_per_min < 1"}, nil)
	for i, c := range []*trafficMonitor{errorsOnly, counts} {
		k := []*clock{ck, ck2}[i]
		for range 70 {
			k.t = k.t.Add(time.Second)
			c.line(request(k.t, "/", 200, "0.1"))
			c.heard(nil)
		}
	}
	if _, v, err := judge(t, errorsOnly, "error_pct > 2"); err != nil || v["requests"] != 70.0 {
		t.Errorf("after 70 seconds with 70 requests: %v %v", v, err)
	}
	if _, _, err := judge(t, counts, "requests_per_min < 1"); !errors.Is(err, ErrNotReady) {
		t.Errorf("a count needs the whole window: %v", err)
	}
}

func TestTrafficLogThatCannotBeRead(t *testing.T) {
	c, ck := trafficAt(t, config.Monitor{AlertWhen: "error_pct > 2"}, nil)
	ck.t = ck.t.Add(6 * time.Minute)
	c.lastOK = ck.t
	c.heard(readable("shop.log", os.ErrNotExist)) // rotation
	if verdict, _, err := judge(t, c, "error_pct > 2"); err != nil || verdict.Failed {
		t.Errorf("away for a moment: %+v %v", verdict, err)
	}
	ck.t = ck.t.Add(2 * time.Minute)
	c.heard(readable("shop.log", os.ErrPermission))
	verdict, _, _ := judge(t, c, "error_pct > 2")
	if !verdict.Failed || !strings.Contains(verdict.Detail, "sudo pulse install --logs") {
		t.Errorf("not readable: %+v", verdict)
	}
	c.heard(nil) // back: what happened meanwhile is not known, so start over
	if _, _, err := judge(t, c, "error_pct > 2"); !errors.Is(err, ErrNotReady) {
		t.Errorf("after a break: %v", err)
	}
}

func TestTrafficFormatThatDoesNotFit(t *testing.T) {
	c, _ := trafficAt(t, config.Monitor{AlertWhen: "error_pct > 2"}, nil)
	for range 25 {
		c.line("level=info msg=hello")
	}
	verdict, _, err := judge(t, c, "error_pct > 2")
	if err != nil || !verdict.Failed || !strings.Contains(verdict.Detail, "format does not fit shop.log") || strings.Contains(verdict.Detail, "hello") {
		t.Errorf("%+v %v", verdict, err)
	}
}

// A line's own time counts when it is near the present, else the moment it was read.
func TestTrafficLineTimes(t *testing.T) {
	rec := &seen{}
	c, ck := trafficAt(t, config.Monitor{AlertWhen: "error_pct > 2"}, rec)
	c.line(request(ck.t.Add(-3*time.Minute), "/", 200, "1"))
	c.line(request(ck.t.Add(-5*time.Hour), "/", 200, "1"))
	c.line(request(ck.t.Add(5*time.Hour), "/", 200, "1"))
	now := ck.t.Unix()
	if want := []int64{now - 180, now, now}; fmt.Sprint(rec.at) != fmt.Sprint(want) {
		t.Errorf("times %v, want %v", rec.at, want)
	}
}

func TestErrorPagesAreBoundedAndPlain(t *testing.T) {
	c, ck := trafficAt(t, config.Monitor{AlertWhen: "errors > 0"}, nil)
	for i := range 500 {
		c.line(request(ck.t, "/p"+string(rune('a'+i%26))+string(rune('a'+i/26)), 500, "1"))
	}
	for _, s := range c.slots {
		if len(s.failed.All()) > maxErrorPages+1 {
			t.Errorf("%d pages kept", len(s.failed.All()))
		}
	}
	for range 9 {
		c.line(request(ck.t, "/<!channel>/@here/\x9bx\xe2\x80\xae", 500, "1"))
	}
	text := c.Explain("errors")
	if strings.ContainsAny(text, "<>@\u009b\u202e") || strings.Count(text, ", ") != shownErrorPages-1 {
		t.Errorf("unsafe or too long: %q", text)
	}
	if got := plainPage("/café/<a>"); got != "/café/?a?" {
		t.Errorf("plainPage = %q", got)
	}
}

// A changed configuration goes on counting when the same log is read in the same way.
func TestTrafficGoesOnAfterAReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shop.log")
	os.WriteFile(path, []byte(request(time.Now(), "/old", 200, "1")+"\n"), 0o640)
	write := func(p string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintln(f, request(time.Now(), p, 500, "1"))
	}
	build := func(alert string) *trafficMonitor {
		c, err := newTraffic(config.Monitor{ID: "shop", AlertWhen: alert, Format: &timedFormat,
			Source: &config.LogSource{File: path}}, Deps{})
		if err != nil {
			t.Fatal(err)
		}
		return c.(*trafficMonitor)
	}
	n := func(c *trafficMonitor) int64 {
		c.mu.Lock()
		defer c.mu.Unlock()
		sum, _, _ := c.sum(time.Now())
		return sum.N
	}
	first := build("errors > 5")
	ctx, cancel := context.WithCancel(context.Background())
	go first.Watch(ctx, func() {})
	waitUntil(t, func() bool { first.mu.Lock(); defer first.mu.Unlock(); return !first.since.IsZero() })
	write("/a")
	waitUntil(t, func() bool { return n(first) == 1 })
	cancel()
	second := build("errors > 9")
	second.Adopt(first)
	write("/while-changing")
	ctx, cancel = context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); second.Watch(ctx, func() {}) }()
	waitUntil(t, func() bool { return n(second) == 2 })
	cancel()
	<-done // the file is closed before the folder is removed

	other := build("errors > 9")
	other.ignore = []string{"/x"}
	other.Adopt(second)
	if n(other) != 0 {
		t.Error("a log read in another way starts from nothing")
	}
}

func TestTrafficTest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shop.log")
	c, _ := trafficAt(t, config.Monitor{Source: &config.LogSource{File: path}}, nil)
	if err := c.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing: %v", err)
	}
	os.WriteFile(path, []byte("a\nb\nc\n"), 0o640)
	if err := c.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "format does not fit") {
		t.Errorf("not an access log: %v", err)
	}
	os.WriteFile(path, []byte("half\n"+request(time.Now(), "/", 200, "1")+"\n"), 0o640)
	if err := c.Test(context.Background()); err != nil {
		t.Errorf("a good log: %v", err)
	}
}

func frame(stream byte, text string) []byte {
	out := []byte{stream, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(out[4:], uint32(len(text)))
	return append(out, text...)
}

func TestContainerLogFrames(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "one\nhalf"))
	in.Write(frame(2, "error "))
	in.Write(frame(1, " of two\n"))
	in.Write(frame(2, "line\n"))
	in.Write(frame(1, strings.Repeat("x", 200<<10)+"\nlast\n"))
	in.Write([]byte{1, 0, 0}) // cut short
	var got []string
	if err := readContainerLog(&in, false, func(s string) { got = append(got, s) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0] != "one" || got[1] != "half of two" || got[2] != "error line" || len(got[3]) != maxLogLine || got[4] != "last" {
		t.Errorf("%d lines: %.80q", len(got), got)
	}
	got = nil
	_ = readContainerLog(strings.NewReader("a\r\nb\r\nc"), true, func(s string) { got = append(got, s) })
	if strings.Join(got, "|") != "a|b" {
		t.Errorf("with a terminal: %q", got)
	}
}

type dockerAnswers func(*http.Request) (int, []byte)

func (f dockerAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	code, body := f(r)
	return &http.Response{StatusCode: code, Status: fmt.Sprint(code), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
}

// A container that restarts: the log is opened again from the last line read, once each.
func TestContainerLogGoesOnAfterARestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened, since := 0, ""
	client := &http.Client{Transport: dockerAnswers(func(r *http.Request) (int, []byte) {
		if strings.HasSuffix(r.URL.Path, "/json") {
			return 200, []byte(`{"State":{"Running":true},"Config":{"Tty":false}}`)
		}
		opened++
		since = r.URL.Query().Get("since")
		if opened == 1 {
			return 200, frame(1, "2999-01-01T00:00:01.000000000Z a\n2999-01-01T00:00:02.500000000Z b\n")
		}
		return 200, frame(1, "2999-01-01T00:00:02.500000000Z b\n2999-01-01T00:00:03.000000000Z c\nno time\n")
	})}
	var got []string
	var states []string
	l := &containerLog{name: "shop-web"}
	l.follow(ctx, client, func(s string) {
		if got = append(got, s); s == "c" {
			cancel()
		}
	}, func(err error) { states = append(states, fmt.Sprint(err)) })
	if strings.Join(got, "|") != "a|b|c" || opened != 2 || since != "32472144002.500000000" {
		t.Errorf("lines %q, opened %d times, since %s", got, opened, since)
	}
	if len(states) < 2 || states[0] != "<nil>" || states[1] != "container shop-web is not running" {
		t.Errorf("states %q", states)
	}
	stopped := &http.Client{Transport: dockerAnswers(func(*http.Request) (int, []byte) { return 200, []byte(`{"State":{"Running":false}}`) })}
	if _, err := l.inspect(context.Background(), stopped); !errors.Is(err, errContainerStopped) {
		t.Errorf("stopped: %v", err)
	}
	missing := &http.Client{Transport: dockerAnswers(func(*http.Request) (int, []byte) { return 404, nil })}
	if _, err := l.inspect(context.Background(), missing); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing: %v", err)
	}
}
