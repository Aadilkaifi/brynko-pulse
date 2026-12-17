// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
)

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(end) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLogFileFollowsAppendsAndRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(path, []byte("ERROR old line, before the monitor started\n"), 0o640)
	c, err := newLog(config.Monitor{Source: &config.LogSource{File: path}, Pattern: `ERROR`}, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	lm := c.(*logMonitor)
	if _, err := lm.Check(context.Background()); !errors.Is(err, ErrNotReady) {
		t.Fatalf("before watching: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var kicks atomic.Int32
	go lm.Watch(ctx, func() { kicks.Add(1) })
	time.Sleep(300 * time.Millisecond)

	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("INFO fine\nERROR one\nERROR tw")
	f.Close()
	count := func() float64 {
		v, err := lm.Check(context.Background())
		if err != nil {
			return -1
		}
		return v["matches"].(float64)
	}
	waitUntil(t, func() bool { return count() == 1 })
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("o\n")
	f.Close()
	waitUntil(t, func() bool { return count() == 2 })

	// Rotation: the file is moved away and a new one starts.
	os.Rename(path, path+".1")
	os.WriteFile(path, []byte("ERROR after rotation\n"), 0o640)
	waitUntil(t, func() bool { return count() == 3 })
	v, _ := lm.Check(context.Background())
	if v["last_line"] != "ERROR after rotation" || kicks.Load() < 3 {
		t.Fatalf("last_line %v, kicks %d", v["last_line"], kicks.Load())
	}
}

func TestLogWindow(t *testing.T) {
	lm := &logMonitor{window: time.Minute, running: true}
	lm.matches = []time.Time{time.Now().Add(-2 * time.Minute), time.Now().Add(-10 * time.Second)}
	v, err := lm.Check(context.Background())
	if err != nil || v["matches"].(float64) != 1 {
		t.Fatalf("got %v %v", v, err)
	}
}

func TestSplitLines(t *testing.T) {
	var got []string
	onLine := func(s string) { got = append(got, s) }
	var s lineSplitter
	s.write([]byte("a\r\nb\nparti"), onLine)
	s.write([]byte("al\n\n"), onLine)
	if strings.Join(got, "|") != "a|b|partial|" {
		t.Fatalf("got %q", got)
	}
	// A huge line, in pieces: its start once, the rest dropped, the next line whole.
	got = nil
	for range 3 {
		s.write([]byte(strings.Repeat("x", maxLogLine/2+5)), onLine)
	}
	if len(got) != 1 || len(got[0]) != maxLogLine || len(s.part) != 0 {
		t.Fatal("an endless line must be cut, not kept in memory")
	}
	s.write([]byte("end of it\nnext\n"), onLine)
	if len(got) != 2 || got[1] != "next" {
		t.Fatalf("after a cut line: %d lines, last %q", len(got), got[len(got)-1])
	}
	got = nil
	s.write([]byte(strings.Repeat("y", maxLogLine+5)+"\nafter\n"), onLine)
	if len(got) != 2 || len(got[0]) != maxLogLine || got[1] != "after" {
		t.Fatalf("a huge line with its end: %d lines", len(got))
	}
}

// A log that may not be read at first and then may: only what is added from then on is new.
func TestFileTailStartsAtTheEndOnceItMayRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(path, []byte("old\n"), 0o640)
	tail := &fileTail{path: path, began: true, late: true}
	defer tail.close()
	tail.buf = make([]byte, 1<<10)
	var got []string
	if err := tail.poll(func(s string) { got = append(got, s) }); err != nil || len(got) != 0 {
		t.Fatalf("%v, lines %q", err, got)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("new\n")
	f.Close()
	if err := tail.poll(func(s string) { got = append(got, s) }); err != nil || strings.Join(got, "|") != "new" {
		t.Fatalf("%v, lines %q", err, got)
	}
}

// Truncation in place, and the lines written to a moved file just before the new one appears.
func TestFileTailTruncationAndLastLinesBeforeRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(path, []byte("before\n"), 0o640)
	tail := &fileTail{path: path, buf: make([]byte, 1<<10)}
	defer tail.close()
	if err := tail.open(true); err != nil {
		t.Fatal(err)
	}
	var got []string
	poll := func() error { return tail.poll(func(s string) { got = append(got, s) }) }
	add := func(p, text string) {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(text)
		f.Close()
	}
	add(path, "half a li")
	_ = poll()
	os.Truncate(path, 0)
	add(path, "a\n")
	if err := poll(); err != nil || strings.Join(got, "|") != "a" {
		t.Fatalf("after truncation: %v %q", err, got)
	}
	if runtime.GOOS == "windows" {
		return // where an open file cannot be moved away
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	add(path+".1", "b\n")
	if err := poll(); !errors.Is(err, os.ErrNotExist) || len(got) != 2 {
		t.Fatalf("while the file is away: %v %q", err, got)
	}
	add(path+".1", "c\n")
	add(path, "d\n")
	if err := poll(); err != nil || strings.Join(got, "|") != "a|b|c|d" {
		t.Fatalf("after rotation: %v %q", err, got)
	}
}

func TestJournalText(t *testing.T) {
	if journalText(json.RawMessage(`"hello"`)) != "hello" || journalText(json.RawMessage(`[104,105]`)) != "hi" {
		t.Fatal("journal MESSAGE forms")
	}
}

func TestLogBadPattern(t *testing.T) {
	if _, err := newLog(config.Monitor{Source: &config.LogSource{File: "x"}, Pattern: "("}, Deps{}); err == nil {
		t.Fatal("bad regex must be refused")
	}
}

func TestFileWatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	c := &file{path: path}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var kicks atomic.Int32
	go c.Watch(ctx, func() { kicks.Add(1) })
	time.Sleep(100 * time.Millisecond)
	os.WriteFile(path, []byte("x"), 0o640)
	waitUntil(t, func() bool { return kicks.Load() >= 1 })
}

func TestDockerEventsKickByName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("docker socket")
	}
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"Type":"container","Action":"die","Actor":{"ID":"abc","Attributes":{"name":"web"}}}` + "\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})}
	go srv.Serve(ln)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := NewDockerEvents(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}
	var web, other atomic.Int32
	e.watch("web", func() { web.Add(1) })
	e.watch("db", func() { other.Add(1) })
	waitUntil(t, func() bool { return web.Load() == 1 })
	if other.Load() != 0 {
		t.Fatal("only the named container is checked")
	}
}

// What writes the log must be able to rotate it while it is followed (Windows keeps open files from that).
func TestAFollowedLogCanBeRenamedAndRemoved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	os.WriteFile(path, []byte("one\n"), 0o640)
	tail := &fileTail{path: path, opener: opener(platform.Current()), buf: make([]byte, 1<<10)}
	defer tail.close()
	if err := tail.open(false); err != nil {
		t.Fatal(err)
	}
	var got []string
	tail.poll(func(s string) { got = append(got, s) })
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	os.WriteFile(path, []byte("two\n"), 0o640)
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := tail.poll(func(s string) { got = append(got, s) }); err != nil || strings.Join(got, "|") != "one|two" {
		t.Fatalf("%v, lines %q", err, got)
	}
}

func TestAFolderIsNotALog(t *testing.T) {
	tail := &fileTail{path: t.TempDir(), buf: make([]byte, 1<<10)}
	defer tail.close()
	if err := tail.poll(func(string) {}); err == nil || !strings.Contains(err.Error(), "not a file") {
		t.Fatalf("%v", err)
	}
}
