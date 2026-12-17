// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/duration"
	"github.com/Aadilkaifi/brynko-pulse/internal/monitor"
	"github.com/Aadilkaifi/brynko-pulse/internal/store"
	"github.com/Aadilkaifi/brynko-pulse/internal/trends"
)

const trendsDetails = `pulse records CPU, memory, swap, load and disk use once a minute while it runs: every
reading for a day, 15-minute averages for 14 days, hourly averages for 90 days. --since picks
the span; the finest detail that covers it is shown. A disk that has grown steadily is given
the date it will be full at that rate, when that is within 90 days.

  pulse trends --monitors all          what every monitor read over the same time: its main value, such as
                                       a website's response time, and how much of the time it was well
  pulse trends --monitors shop,db      only these; db:connections and db:replica_delay_s are the other
                                       values of a database monitor
  pulse trends --containers            CPU and memory of every container (Linux, with access to Docker)
  pulse trends --containers=api,db     only of these

While pulse is stopped nothing is recorded. Such a time has no points; it does not count as a problem.`

func cmdTrends(args []string, stdout, stderr io.Writer) int {
	fs := newFlags("trends", stderr)
	dataDir := fs.String("data", platformFor().DataDir(), "where state and alert history are kept")
	sinceText := fs.String("since", "24h", "how far back to look, for example 6h, 7d or 30d (at most 90d)")
	monitors := fs.String("monitors", "", "also show what monitors read: all, or their ids separated by commas")
	containers, only := false, []string(nil)
	fs.BoolFunc("containers", "also show what containers used: all, or --containers=name,name", func(text string) error {
		if containers = text != "false"; text == "true" || text == "false" {
			return nil
		}
		for _, name := range strings.Split(text, ",") {
			if name = strings.TrimSpace(name); name != "" {
				only = append(only, name)
			}
		}
		return nil
	})
	asJSON := fs.Bool("json", false, "print JSON")
	if fs.Parse(reorderFlags(args)) != nil {
		return exitUsage
	}
	since, err := duration.Parse(*sinceText)
	if err == nil && (since <= 0 || since > trends.Levels[len(trends.Levels)-1].Keep) {
		err = errors.New("--since must be between 1m and 90d")
	}
	now := time.Now()
	var (
		level     trends.Level
		pts       []trends.Point
		forecasts []trends.Forecast
		extra     trendsExtra
	)
	if err == nil {
		dir := filepath.Join(*dataDir, "trends")
		level = trends.LevelFor(since)
		pts, err = trends.Read(dir, level, now.Add(-since))
		if err == nil {
			forecasts, err = diskForecasts(dir, now)
		}
		if err == nil && (*monitors != "" || containers) {
			extra, err = readTrendsExtra(*dataDir, dir, level, now.Add(-since), *monitors, containers, only)
		}
	}
	if *asJSON {
		if pts == nil {
			pts = []trends.Point{}
		}
		if forecasts == nil {
			forecasts = []trends.Forecast{}
		}
		finish := finishJSON
		if extra.Series != nil || extra.Containers != nil {
			finish = finishCompactJSON // thousands of points: indenting them would triple the size
		}
		return finish(stdout, stderr, struct {
			envelope
			Level     string            `json:"level"`
			Since     time.Time         `json:"since"`
			Points    []trends.Point    `json:"points"`
			Forecasts []trends.Forecast `json:"forecasts"`
			trendsExtra
		}{newEnvelope("trends", err), level.Name, now.Add(-since).UTC().Truncate(time.Second), pts, forecasts, extra}, err)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitInvalid
	}
	if len(pts) == 0 {
		fmt.Fprintln(stdout, "No readings yet. pulse records one a minute while it runs; check back in a few minutes.")
		return exitOK
	}
	printTrends(stdout, pts, level, *sinceText)
	printForecasts(stdout, forecasts)
	printSeries(stdout, extra.Series)
	printContainers(stdout, extra.Containers)
	return exitOK
}

// trendsExtra is what --monitors and --containers add to the answer; neither is there when it
// was not asked for.
type trendsExtra struct {
	Series     []trends.Series    `json:"series,omitzero"`
	Containers []trends.Container `json:"containers,omitzero"`
}

func readTrendsExtra(dataDir, dir string, level trends.Level, since time.Time, monitors string, containers bool, only []string) (trendsExtra, error) {
	var out trendsExtra
	past, err := trends.ReadPast(dir, level, since)
	if err != nil {
		return out, err
	}
	if monitors != "" {
		snap, err := store.ReadState(dataDir)
		if err != nil {
			return out, err
		}
		configured := map[string]store.MonitorStatus{}
		if snap != nil {
			configured = snap.Monitors
		}
		if out.Series, err = pickSeries(past, configured, monitors); err != nil {
			return trendsExtra{}, err
		}
	}
	if containers {
		out.Containers = past.Containers(only)
	}
	return out, nil
}

// pickSeries gives the series asked for. A monitor counts as known when it is in the
// configuration, or when it was and its readings are still kept.
func pickSeries(past trends.Past, configured map[string]store.MonitorStatus, want string) ([]trends.Series, error) {
	out := []trends.Series{}
	add := func(id string) bool {
		monitorID, extra, isExtra := strings.Cut(id, ":")
		ms, now := configured[monitorID]
		about := past.About[monitorID]
		if !now && about == nil {
			return false
		}
		typ := ms.Type
		if !now {
			typ = about.Type
		}
		if isExtra {
			if typ != "database" || !slices.Contains(monitor.DatabaseExtras, extra) {
				return false
			}
			if past.MainValue(monitorID, extra) {
				s := past.Series(monitorID) // it is the main value, so it is kept once
				s.ID = id
				out = append(out, s)
				return true
			}
		}
		s := past.Series(id)
		if s.Type != typ { // nothing recorded yet, or only from a monitor of another type
			s = trends.Series{ID: id, Type: typ, Kind: trends.KindOf(typ), Points: []trends.SeriesPoint{}}
		}
		out = append(out, s)
		return true
	}
	if want == "all" {
		for _, id := range slices.Sorted(maps.Keys(configured)) {
			add(id)
			for _, extra := range monitor.DatabaseExtras {
				if a := past.About[id+":"+extra]; a != nil && a.Type == configured[id].Type && !past.MainValue(id, extra) {
					add(id + ":" + extra)
				}
			}
		}
		return out, nil
	}
	asked := map[string]bool{}
	for _, id := range strings.Split(want, ",") {
		if id = strings.TrimSpace(id); id == "" || asked[id] {
			continue
		}
		asked[id] = true
		if !add(id) {
			return nil, fmt.Errorf("there is no monitor with id %s", id)
		}
	}
	return out, nil
}

// diskForecasts reads the 15-minute averages of the last week, the detail forecasts are made from.
func diskForecasts(dir string, now time.Time) ([]trends.Forecast, error) {
	pts, err := trends.Read(dir, trends.Levels[1], now.Add(-7*24*time.Hour))
	if err != nil {
		return nil, err
	}
	return trends.DiskForecasts(pts, now), nil
}

func printTrends(w io.Writer, pts []trends.Point, level trends.Level, since string) {
	fmt.Fprintf(w, "Last %s (%d points of %s):\n\n", since, len(pts), level.Name)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "\tNOW\tAVERAGE\tHIGHEST")
	row := func(name string, get func(trends.Point) *float64, peak func(trends.Point) *float64, unit string) {
		var sum, n, top float64
		var last *float64
		for _, p := range pts {
			if v := get(p); v != nil {
				sum, n, last = sum+*v, n+1, v
				h := *v
				if peak != nil && peak(p) != nil {
					h = *peak(p)
				}
				top = max(top, h)
			}
		}
		if n > 0 {
			fmt.Fprintf(tw, "%s\t%.1f%s\t%.1f%s\t%.1f%s\n", name, *last, unit, sum/n, unit, top, unit)
		}
	}
	row("CPU", func(p trends.Point) *float64 { return p.CPU }, func(p trends.Point) *float64 { return p.CPUMax }, "%")
	row("Memory", func(p trends.Point) *float64 { return p.Mem }, func(p trends.Point) *float64 { return p.MemMax }, "%")
	row("Swap", func(p trends.Point) *float64 { return p.Swap }, nil, "%")
	row("Load (1 min)", func(p trends.Point) *float64 { return p.Load1 }, nil, "")
	tw.Flush()

	last := pts[len(pts)-1]
	if len(last.Disks) == 0 {
		return
	}
	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DISK\tUSED NOW\tFREE\tCHANGE IN THIS TIME")
	paths := make([]string, 0, len(last.Disks))
	for p := range last.Disks {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		d := last.Disks[path]
		change := "-"
		for _, p := range pts {
			if first, ok := p.Disks[path]; ok {
				change = signedBytes(int64(d.UsedBytes) - int64(first.UsedBytes))
				break
			}
		}
		fmt.Fprintf(tw, "%s\t%.1f%%\t%s\t%s\n", path, d.UsedPct, bytesText(d.FreeBytes), change)
	}
	tw.Flush()
}

func printSeries(w io.Writer, list []trends.Series) {
	if list == nil {
		return
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MONITOR\tWELL\tVALUE\tNOW\tAVERAGE\tHIGHEST")
	for _, s := range list {
		var up, ups, sum, n, top float64
		var last *float64
		var sent, failed int64
		for _, p := range s.Points {
			if p.Up != nil {
				up, ups = up+*p.Up, ups+1
			}
			if p.V != nil {
				sum, last = sum+*p.V, p.V
				if n == 0 || *p.Max > top {
					top = *p.Max
				}
				n++
			}
			if p.TrafficCounts != nil {
				sent, failed = sent+p.N, failed+p.S5
			}
		}
		well := "-"
		if ups > 0 {
			well = fmt.Sprintf("%.1f%%", 100*up/ups)
		}
		switch {
		case s.Kind == trends.KindTraffic:
			fmt.Fprintf(tw, "%s\t%s\trequests %d, errors %d\t\t\t\n", s.ID, well, sent, failed)
		case last == nil:
			fmt.Fprintf(tw, "%s\t%s\t-\t\t\t\n", s.ID, well)
		default:
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, well, strings.TrimSpace(s.Value+" "+unitText(s.Unit)),
				numberText(*last), numberText(sum/n), numberText(top))
		}
	}
	tw.Flush()
}

func unitText(unit string) string {
	if unit == "" {
		return ""
	}
	return "(" + unit + ")"
}

func numberText(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.1f", v)
}

func printContainers(w io.Writer, list []trends.Container) {
	if list == nil {
		return
	}
	fmt.Fprintln(w)
	if len(list) == 0 {
		fmt.Fprintln(w, "No containers were recorded in this time. It needs Docker, and pulse must be allowed to use it (sudo pulse install --docker).")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CONTAINER\tCPU AVERAGE\tCPU HIGHEST\tMEMORY NOW\tOF ITS LIMIT\tRESTARTS")
	for _, c := range list {
		var sum, n, top float64
		for _, p := range c.Points {
			if p.CPU != nil {
				sum, n, top = sum+*p.CPU, n+1, max(top, *p.CPUMax)
			}
		}
		last := c.Points[len(c.Points)-1]
		fmt.Fprintf(tw, "%s\t%.1f%%\t%.1f%%\t%s\t%.1f%%\t%d\n", c.Name, sum/max(n, 1), top, bytesText(uint64(last.MemBytes)), last.MemPct, last.Restarts)
	}
	tw.Flush()
}

func printForecasts(w io.Writer, fc []trends.Forecast) {
	if len(fc) == 0 {
		return
	}
	fmt.Fprintln(w)
	for _, f := range fc {
		fmt.Fprintf(w, "%s fills up in about %s (around %s) at its rate of the last %.0f days: %s a day, %s free.\n",
			f.Disk, daysText(f.DaysLeft), f.FullAt.Local().Format("2 Jan"), f.BasedOnDays,
			bytesText(f.GrowthPerDay), bytesText(f.FreeBytes))
	}
}

func daysText(d float64) string {
	if d < 1 {
		return fmt.Sprintf("%.0f hours", d*24)
	}
	if d < 1.5 {
		return "1 day"
	}
	return fmt.Sprintf("%.0f days", d)
}

func bytesText(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %sB", float64(b)/float64(div), strings.Split("K M G T P", " ")[exp])
}

func signedBytes(d int64) string {
	if d < 0 {
		return "-" + bytesText(uint64(-d))
	}
	return "+" + bytesText(uint64(d))
}
