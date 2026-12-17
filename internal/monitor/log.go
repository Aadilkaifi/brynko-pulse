// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
)

const (
	maxLogLine     = 64 << 10 // longer lines are cut, so one huge line cannot use unbounded memory
	maxLogMatches  = 10_000   // timestamps kept for the rate; beyond this the count saturates
	logPollEvery   = time.Second
	maxReadPerPoll = 4 << 20
	lastLineChars  = 300
)

// logMonitor follows a file, the systemd journal or a Windows Event Log
// channel and counts the lines that match within the window.
type logMonitor struct {
	source  config.LogSource
	re      *regexp.Regexp
	window  time.Duration
	p       platform.Platform
	log     *slog.Logger
	started time.Time

	mu      sync.Mutex
	matches []time.Time
	last    string
	err     error
	running bool
}

func newLog(m config.Monitor, d Deps) (Checker, error) {
	if m.Source == nil {
		return nil, errors.New("a log monitor needs a source")
	}
	re, err := regexp.Compile(m.Pattern)
	if err != nil {
		return nil, fmt.Errorf("pattern is not a valid regular expression: %w", err)
	}
	log := d.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &logMonitor{source: *m.Source, re: re, window: orDur(m.Window, time.Minute), p: d.Platform,
		log: log, started: time.Now()}, nil
}

func (c *logMonitor) Check(context.Context) (rule.Values, error) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return nil, c.err
	}
	if !c.running {
		return nil, ErrNotReady
	}
	cut := now.Add(-c.window)
	keep := c.matches[:0]
	for _, t := range c.matches {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	c.matches = keep
	v := rule.Values{"matches": float64(len(keep))}
	if c.last != "" {
		v["last_line"] = c.last
	}
	return v, nil
}

// Watch follows the source until ctx ends and asks for a check on each match.
func (c *logMonitor) Watch(ctx context.Context, changed func()) {
	onLine := func(line string) {
		if !c.re.MatchString(line) {
			return
		}
		c.mu.Lock()
		if len(c.matches) < maxLogMatches {
			c.matches = append(c.matches, time.Now())
		}
		c.last = truncate(line, lastLineChars)
		c.mu.Unlock()
		changed()
	}
	c.setRunning(nil)
	var err error
	switch {
	case c.source.File != "":
		err = followFile(ctx, c.source.File, opener(c.p), onLine)
	case c.source.Journal != nil:
		err = followJournal(ctx, *c.source.Journal, onLine, c.log)
	case c.source.EventLog != "":
		err = c.p.FollowEventLog(ctx, c.source.EventLog, onLine)
	default:
		err = errors.New("the log source is empty")
	}
	if err != nil && ctx.Err() == nil {
		c.setRunning(err)
		changed()
	}
}

func (c *logMonitor) setRunning(err error) {
	c.mu.Lock()
	c.running, c.err = err == nil, err
	c.mu.Unlock()
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// followFile reads lines appended after it starts, like tail -F: it notices
// when the file is replaced or truncated, as log rotation does, and starts over.
func followFile(ctx context.Context, path string, open openFunc, onLine func(string)) error {
	t := &fileTail{path: path, opener: open}
	defer t.close()
	t.follow(ctx, onLine, nil)
	return nil
}

// openFunc opens a log so that whoever writes it can still rename and remove it.
type openFunc func(path string) (*os.File, error)

func opener(p platform.Platform) openFunc {
	if p == nil {
		return os.Open
	}
	return p.OpenLog
}

// fileTail is a place in a growing file. It can be followed, left and followed again
// without missing or repeating a line.
type fileTail struct {
	path   string
	opener openFunc // os.Open when nil
	began  bool
	// late is set while the file exists but may not be read: once it may, only what is
	// added from then on is new.
	late  bool
	f     *os.File
	info  os.FileInfo // the file pos is a place in, also while it is closed
	pos   int64
	more  bool // the last look stopped before the end of the file
	lines lineSplitter
	buf   []byte
}

// follow reads until ctx ends. onState, when set, hears after each look whether the file
// can be read (nil) or why not.
func (t *fileTail) follow(ctx context.Context, onLine func(string), onState func(error)) {
	report := func(err error) {
		if onState != nil {
			onState(err)
		}
	}
	if t.buf == nil {
		t.buf = make([]byte, 64<<10)
	}
	if !t.began {
		t.began = true
		report(t.open(true))
	}
	tick := time.NewTicker(logPollEvery)
	defer tick.Stop()
	for {
		if !t.more || ctx.Err() != nil {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
		report(t.poll(onLine))
	}
}

func (t *fileTail) poll(onLine func(string)) error {
	fi, err := os.Stat(t.path)
	switch {
	case err != nil: // gone for now, for example mid-rotation: the old file may still be written to
		if t.f == nil {
			t.late = t.late || !errors.Is(err, fs.ErrNotExist)
			return err
		}
		rerr := t.read(onLine)
		if !errors.Is(err, fs.ErrNotExist) || rerr != nil {
			t.close() // on Windows a removed file blocks its name for as long as it is open
		}
		return err
	case t.f != nil && !os.SameFile(fi, t.info):
		if t.read(onLine); t.more { // first the last lines of the file that was moved away
			return nil
		}
		if err := t.open(false); err != nil {
			return err
		}
	case t.f == nil:
		if err := t.open(t.late); err != nil {
			return err
		}
	case fi.Size() < t.pos: // truncated in place
		t.pos, t.lines = 0, lineSplitter{}
	}
	if err := t.read(onLine); err != nil {
		t.close() // tried again from the same place
		return err
	}
	return nil
}

func (t *fileTail) open(fromEnd bool) error {
	t.close()
	open := t.opener
	if open == nil {
		open = os.Open
	}
	if fi, err := os.Stat(t.path); err == nil && !fi.Mode().IsRegular() { // opening a pipe would wait for a writer
		return fmt.Errorf("%s is not a file that can be followed", t.path)
	}
	f, err := open(t.path)
	if err != nil {
		t.late = !errors.Is(err, fs.ErrNotExist)
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	t.f, t.late = f, false
	if t.info != nil && os.SameFile(fi, t.info) && fi.Size() >= t.pos {
		return nil // followed before: go on where it was left
	}
	t.info, t.pos, t.lines = fi, 0, lineSplitter{}
	if fromEnd {
		t.pos = fi.Size()
	}
	return nil
}

// read gives the lines up to the end of the file, or as many as one look may take.
func (t *fileTail) read(onLine func(string)) error {
	t.more = false
	for read := 0; read < maxReadPerPoll; {
		n, err := t.f.ReadAt(t.buf, t.pos)
		t.pos += int64(n)
		read += n
		t.lines.write(t.buf[:n], onLine)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if err != nil || n == 0 {
			return nil
		}
	}
	t.more = true
	return nil
}

func (t *fileTail) close() {
	if t.f != nil {
		t.f.Close()
		t.f = nil
	}
}

// lineSplitter turns a stream of bytes into lines and keeps the unfinished one. A line
// longer than maxLogLine is cut: its start is given, the rest of it is dropped.
type lineSplitter struct {
	part []byte
	skip bool // inside a line that was already cut
}

func (s *lineSplitter) write(data []byte, onLine func(string)) {
	for {
		i := bytes.IndexByte(data, '\n')
		line := data
		if i >= 0 {
			line = data[:i]
		}
		switch {
		case s.skip:
		case i >= 0 && len(s.part) == 0 && len(line) <= maxLogLine:
			onLine(strings.TrimRight(string(line), "\r"))
		default:
			s.part = append(s.part, line[:min(len(line), maxLogLine+1-len(s.part))]...)
			if len(s.part) > maxLogLine {
				onLine(string(s.part[:maxLogLine]))
				s.part, s.skip = s.part[:0], true
			} else if i >= 0 {
				onLine(strings.TrimRight(string(s.part), "\r"))
				s.part = s.part[:0]
			}
		}
		if i < 0 {
			return
		}
		s.skip, data = false, data[i+1:]
	}
}

// followJournal runs journalctl and reads its JSON output. An empty unit
// follows the whole journal.
func followJournal(ctx context.Context, unit string, onLine func(string), log *slog.Logger) error {
	if strings.HasPrefix(unit, "-") {
		return fmt.Errorf("invalid unit name %q", unit)
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return errors.New("journalctl was not found, so the journal cannot be followed")
	}
	args := []string{"--follow", "--output=json", "--lines=0", "--quiet"}
	if unit != "" {
		args = append(args, "--unit="+unit)
	}
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := runJournal(ctx, args, onLine)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		log.Warn("journalctl stopped; starting it again", "error", fmt.Sprint(err), "in", backoff.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	return nil
}

func runJournal(ctx context.Context, args []string, onLine func(string)) error {
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var entry struct {
			Message json.RawMessage `json:"MESSAGE"`
		}
		if json.Unmarshal(sc.Bytes(), &entry) != nil {
			continue
		}
		onLine(journalText(entry.Message))
	}
	return cmd.Wait()
}

// journalText decodes MESSAGE, which journald gives as a string, or as an
// array of bytes when it is not valid text.
func journalText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var b []byte
	var ints []int
	if json.Unmarshal(raw, &ints) == nil {
		for _, i := range ints {
			b = append(b, byte(i))
		}
		return string(b)
	}
	return ""
}
