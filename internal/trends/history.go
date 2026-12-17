// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package trends

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/fsutil"
	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

const (
	indexFile = "series.json"
	// maxMomentBytes is the longest line read back: hundreds of monitors in one minute.
	maxMomentBytes = 4 << 20
	// forgetAfter is how long a removed monitor's readings can still be asked for: as long
	// as the last of them is kept.
	forgetAfter = 90 * 24 * time.Hour
)

// momentFile holds a level's moments. It is separate from the machine's own readings, so
// files written by earlier versions stay as they are.
func (l Level) momentFile() string { return "series-" + l.file }

// Reading is what one check of a monitor said.
type Reading struct {
	ID   string
	Type string
	Well bool
	// Value is the name of the number worth keeping, such as response_ms; empty when the
	// monitor has none. V is the number, nil when this check did not give it.
	Value, Unit string
	V           *float64
}

// About describes one series, kept beside the readings.
type About struct {
	Type  string `json:"type"`
	Value string `json:"value,omitempty"`
	Unit  string `json:"unit,omitempty"`
	From  int64  `json:"from,omitempty"` // readings before this belong to something else with the same name
	Gone  int64  `json:"gone,omitempty"` // since when the monitor is no longer in the configuration
}

// clockSetBack is by how many seconds the clock must go back before it counts as corrected.
const clockSetBack = 5 * 60

// History records what monitors and containers read, minute by minute, on the same levels as
// the machine's own readings. It is safe for use by several goroutines.
type History struct {
	dir string
	log *slog.Logger
	now func() time.Time

	mu     sync.Mutex
	open   map[int64]*moment  // minutes still being filled
	last   map[string]Reading // each monitor's newest reading, which stands until the next one
	about  map[string]*About
	edited bool
	closed int64     // every minute before this one is written
	rolls  []*moment // for each coarser level, the moment its readings are added to now
}

// NewHistory records into dir, which the recorder of the machine's readings has made.
func NewHistory(dir string, log *slog.Logger) *History {
	return newHistory(dir, log, time.Now)
}

func newHistory(dir string, log *slog.Logger, now func() time.Time) *History {
	h := &History{dir: dir, log: log, now: now, open: map[int64]*moment{}, last: map[string]Reading{},
		about: map[string]*About{}, rolls: make([]*moment, len(Levels))}
	h.closed = traffic.Floor(now().Unix(), 60)
	about, err := readAbout(dir)
	if err != nil {
		log.Warn("trends: the list of series is started again", "error", err.Error())
	}
	if about != nil {
		h.about = about
	}
	if err := h.resume(h.now()); err != nil {
		log.Warn("trends: earlier readings not reloaded", "error", err.Error())
	}
	return h
}

// Record notes what one check of monitor id said, as one or more series of it. No readings
// means the check says nothing about the monitor, and neither does its last one any more.
func (h *History) Record(id string, readings ...Reading) {
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.last, func(name string, _ Reading) bool { return ofMonitor(name, id) })
	now := h.now()
	at := traffic.Floor(now.Unix(), 60)
	for _, r := range readings {
		h.describe(r, at)
		h.last[r.ID] = r
		h.minute(at).mark(r)
	}
}

// ofMonitor reports whether a series is the monitor's own, or one beside it (id:connections).
func ofMonitor(series, id string) bool {
	rest, ok := strings.CutPrefix(series, id)
	return ok && (rest == "" || rest[0] == ':')
}

// describe keeps what the series is. Readings of another kind than before start it again.
func (h *History) describe(r Reading, at int64) {
	a := h.about[r.ID]
	if a == nil {
		a = &About{Type: r.Type}
		h.about[r.ID], h.edited = a, true
	} else if a.Type != r.Type || r.Value != "" && a.Value != "" && a.Value != r.Value {
		a = &About{Type: r.Type, From: at}
		h.about[r.ID], h.edited = a, true
	}
	if r.Value != "" && (a.Value != r.Value || a.Unit != r.Unit) {
		a.Value, a.Unit, h.edited = r.Value, r.Unit, true
	}
	if a.Gone != 0 {
		a.Gone, h.edited = 0, true
	}
}

func (h *History) minute(at int64) *moment {
	m := h.open[at]
	if m == nil {
		m = newMoment(at)
		h.open[at] = m
	}
	return m
}

func (m *moment) mark(r Reading) {
	k := &mark{up: average{n: 1}}
	if r.Well {
		k.up.v = 1
	}
	if r.V != nil {
		k.v, k.max = average{*r.V, 1}, *r.V
	}
	mergeInto(m.Monitors, map[string]*mark{r.ID: k})
}

// Following says that a traffic monitor reads its log at this moment.
func (h *History) Following(id string, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests(id, now.Unix())
}

// Count adds one request to the minute it belongs to.
func (h *History) Count(id string, at int64, r traffic.Row) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests(id, at).Add(r)
}

func (h *History) requests(id string, at int64) *requests {
	at = traffic.Floor(at, 60)
	m := h.minute(at)
	r := m.Traffic[id]
	if r == nil {
		h.describe(Reading{ID: id, Type: trafficType}, at) // also while too few requests came to judge it
		r = &requests{}
		m.Traffic[id] = r
	}
	return r
}

// Keep says which monitors are in the configuration and checked. The others' last readings
// stop counting; what was recorded of them stays until it is too old.
func (h *History) Keep(checked, configured []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in := func(list []string, series string) bool {
		id, _, _ := strings.Cut(series, ":")
		return slices.Contains(list, id)
	}
	maps.DeleteFunc(h.last, func(name string, _ Reading) bool { return !in(checked, name) })
	now := h.now()
	for name, a := range h.about {
		switch here := in(configured, name); {
		case here && a.Gone != 0:
			a.Gone, h.edited = 0, true
		case !here && a.Gone == 0:
			a.Gone, h.edited = now.Unix(), true
		case !here && now.Sub(time.Unix(a.Gone, 0)) > forgetAfter:
			delete(h.about, name)
			h.edited = true
		}
	}
}

// ContainerUse is what one container used at one moment.
type ContainerUse struct {
	Name     string
	CPU      *float64 // percent of the whole machine; nil on the first look
	MemBytes uint64
	MemPct   float64 // of its limit, or of the machine's memory when it has none
	Restarts int
}

// Minute closes every minute before now, the first one with what the containers used in it.
func (h *History) Minute(now time.Time, containers []ContainerUse) {
	h.mu.Lock()
	defer h.mu.Unlock()
	end := traffic.Floor(now.Unix(), 60)
	if h.closed-end > clockSetBack {
		h.closed = end - 60 // the clock was ahead; waiting for it to catch up would lose that time
		maps.DeleteFunc(h.open, func(at int64, _ *moment) bool { return at > end })
	}
	if end <= h.closed {
		return
	}
	closed := h.minute(end - 60)
	for _, c := range containers {
		u := &usage{mem: average{float64(c.MemBytes), 1}, pct: average{c.MemPct, 1}, restarts: float64(c.Restarts)}
		if c.CPU != nil {
			u.cpu, u.cpuMax = average{*c.CPU, 1}, *c.CPU
		}
		closed.Containers[c.Name] = u
	}
	for at, m := range h.open {
		if at < h.closed || at >= end {
			continue
		}
		for id, r := range h.last {
			if m.Monitors[id] == nil { // checked less often than every minute: the last answer stands
				m.mark(r)
			}
		}
	}
	h.closed = end
	if err := h.flush(end, end); err != nil {
		h.log.Warn("trends: readings of monitors not recorded", "error", err.Error())
	}
	for _, l := range Levels {
		if err := pruneMoments(h.dir, l, now); err != nil {
			h.log.Warn("trends: old readings not removed", "error", err.Error())
		}
	}
}

// Close writes what the minute that is still open holds.
func (h *History) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.flush(math.MaxInt64, traffic.Floor(h.now().Unix(), 60)); err != nil {
		h.log.Warn("trends: last readings of monitors not recorded", "error", err.Error())
	}
}

// flush writes the minutes before `until`, oldest first, and adds them to the coarser levels,
// which are written once their own time is over at end.
func (h *History) flush(until, end int64) error {
	var errs []error
	for _, at := range slices.Sorted(maps.Keys(h.open)) {
		if at >= until {
			break
		}
		m := h.open[at]
		delete(h.open, at) // even when it cannot be written: a full disk must not fill the memory
		if m.empty() {
			continue
		}
		for _, k := range m.Monitors { // each minute weighs the same, however often it was checked
			k.up.n, k.v.n = 1, min(k.v.n, 1)
		}
		errs = append(errs, appendMoment(h.dir, Levels[0], m))
		for i := 1; i < len(Levels); i++ {
			errs = append(errs, h.roll(i, m, end))
		}
	}
	for i := 1; i < len(Levels); i++ {
		errs = append(errs, h.close(i, end))
	}
	if h.edited {
		data, err := json.Marshal(h.about)
		if err == nil {
			err = fsutil.WriteAtomic(filepath.Join(h.dir, indexFile), data, filePerm)
		}
		h.edited = err != nil
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// roll adds a minute to a coarser level.
func (h *History) roll(i int, m *moment, end int64) error {
	step := int64(Levels[i].Step / time.Second)
	at := traffic.Floor(m.At, step)
	open := h.rolls[i]
	if open == nil || open.At != at {
		part := newMoment(at)
		part.Merge(m)
		if open != nil && at < open.At || open == nil && at+step <= end {
			return appendMoment(h.dir, Levels[i], part) // its time is over: a line of its own
		}
		h.rolls[i] = part
		if open != nil {
			return appendMoment(h.dir, Levels[i], open)
		}
		return nil
	}
	open.Merge(m)
	return nil
}

// close writes a coarser level's moment once its time is over.
func (h *History) close(i int, end int64) error {
	open, step := h.rolls[i], int64(Levels[i].Step/time.Second)
	if open == nil || open.At+step > end {
		return nil
	}
	h.rolls[i] = nil
	return appendMoment(h.dir, Levels[i], open)
}

// resume goes on where the last run stopped: minutes that were never added to a coarser
// level are added now, so a restart loses none of them.
func (h *History) resume(now time.Time) error {
	var errs []error
	done := make([]int64, len(Levels)) // where the written moments of each level end
	from := now.Unix()
	for i, l := range Levels {
		errs = append(errs, mendEnd(filepath.Join(h.dir, l.momentFile())))
		if i == 0 {
			continue
		}
		errs = append(errs, eachMoment(h.dir, l, 0, func(m *moment) {
			done[i] = max(done[i], m.At+int64(l.Step/time.Second))
		}))
		from = min(from, done[i])
	}
	end := traffic.Floor(now.Unix(), 60)
	errs = append(errs, eachMoment(h.dir, Levels[0], from, func(m *moment) {
		for i := 1; i < len(Levels); i++ {
			if m.At >= done[i] {
				errs = append(errs, h.roll(i, m, 0)) // gathered first, so it becomes one line
			}
		}
	}))
	for i := 1; i < len(Levels); i++ {
		errs = append(errs, h.close(i, end))
	}
	return errors.Join(errs...)
}

// mendEnd ends a file's last line, which a power cut may have left open. The next line
// would otherwise be lost with it.
func mendEnd(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], fi.Size()-1); err != nil || last[0] == '\n' {
		return err
	}
	_, err = f.Write([]byte{'\n'})
	return err
}

func appendMoment(dir string, l Level, m *moment) error {
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return appendLine(filepath.Join(dir, l.momentFile()), line)
}

// momentStart is how every stored line begins, so its time can be read without the rest.
const momentStart = `{"at":`

func momentAt(line []byte) (int64, bool) {
	rest, ok := bytes.CutPrefix(line, []byte(momentStart))
	if !ok {
		return 0, false
	}
	if i := bytes.IndexAny(rest, ",}"); i >= 0 {
		rest = rest[:i]
	}
	at, err := strconv.ParseInt(string(rest), 10, 64)
	return at, err == nil
}

// eachLine calls f with every stored line from `since` on.
func eachLine(dir string, l Level, since int64, f func(at int64, line []byte) error) error {
	file, err := os.Open(filepath.Join(dir, l.momentFile()))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 0, 64<<10), maxMomentBytes)
	for sc.Scan() {
		if at, ok := momentAt(sc.Bytes()); ok && at >= since {
			if err := f(at, sc.Bytes()); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read %s: %w", l.momentFile(), err)
	}
	return nil
}

// eachMoment calls f with every stored moment from `since` on. A line cut short by a power
// cut is left out.
func eachMoment(dir string, l Level, since int64, f func(*moment)) error {
	return eachLine(dir, l, since, func(at int64, line []byte) error {
		m := newMoment(at)
		if json.Unmarshal(line, m) == nil {
			f(m)
		}
		return nil
	})
}

// pruneMoments removes what a level no longer keeps. It waits until a tenth more than that
// has gathered, so the file is not written again for a few lines.
func pruneMoments(dir string, l Level, now time.Time) error {
	path := filepath.Join(dir, l.momentFile())
	oldest, err := firstMoment(path, now.Unix())
	if err != nil || now.Sub(time.Unix(oldest, 0)) < l.Keep+l.Keep/10 {
		return err
	}
	return fsutil.WriteAtomicFrom(path, filePerm, func(w io.Writer) error {
		out := bufio.NewWriter(w)
		err := eachLine(dir, l, now.Add(-l.Keep).Unix(), func(_ int64, line []byte) error {
			if _, err := out.Write(line); err != nil {
				return err
			}
			return out.WriteByte('\n')
		})
		return errors.Join(err, out.Flush())
	})
}

// firstMoment is the time of the file's first line, or def when there is none. A line that
// cannot be read counts as old, so that it goes.
func firstMoment(path string, def int64) (int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return def, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var head [64]byte
	n, err := f.Read(head[:])
	if n == 0 && errors.Is(err, io.EOF) {
		return def, nil
	}
	if err != nil {
		return 0, err
	}
	at, _ := momentAt(head[:n])
	return at, nil
}

func readAbout(dir string) (map[string]*About, error) {
	data, err := os.ReadFile(filepath.Join(dir, indexFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var about map[string]*About
	if err := json.Unmarshal(data, &about); err != nil {
		return nil, fmt.Errorf("read %s: %w", indexFile, err)
	}
	maps.DeleteFunc(about, func(_ string, a *About) bool { return a == nil })
	return about, nil
}
