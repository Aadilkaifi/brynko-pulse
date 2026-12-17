// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/platform/host"
	"github.com/Aadilkaifi/brynko-pulse/internal/store"
	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
	"github.com/Aadilkaifi/brynko-pulse/internal/trends"
)

// writeTrends stores readings the way the recorder does: every minute for the last hour, and a week of
// 15-minute averages in which /data grows by 2 GB a day.
func writeTrends(t *testing.T) string {
	t.Helper()
	data := t.TempDir()
	dir := filepath.Join(data, "trends")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	const gb = 1 << 30
	now := time.Now().UTC().Truncate(time.Minute)
	line := func(f *os.File, p trends.Point) {
		b, _ := json.Marshal(p)
		_, _ = f.Write(append(b, '\n'))
	}
	cpu, mem := 30.0, 60.0
	minute, _ := os.Create(filepath.Join(dir, "minute.jsonl"))
	for i := 60; i >= 0; i-- {
		line(minute, trends.Point{At: now.Add(-time.Duration(i) * time.Minute), Samples: 1, CPU: &cpu, Mem: &mem,
			Disks: map[string]trends.Disk{"/": {UsedPct: 40, UsedBytes: 40 * gb, FreeBytes: 60 * gb, TotalBytes: 100 * gb}}})
	}
	minute.Close()
	quarter, _ := os.Create(filepath.Join(dir, "quarter.jsonl"))
	for i := 7 * 96; i >= 0; i-- {
		used := uint64((90 - 2*float64(i)/96) * gb)
		line(quarter, trends.Point{At: now.Add(-time.Duration(i) * 15 * time.Minute), Samples: 15, CPU: &cpu,
			Disks: map[string]trends.Disk{"/data": {UsedBytes: used, FreeBytes: 100*gb - used, TotalBytes: 100 * gb}}})
	}
	quarter.Close()
	return data
}

func TestTrendsJSONContract(t *testing.T) {
	data := writeTrends(t)
	code, out, _ := runCmd("trends", "--json", "--since", "30m", "--data", data)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, out)
	}
	var v struct {
		APIVersion int               `json:"api_version"`
		Command    string            `json:"command"`
		OK         bool              `json:"ok"`
		Level      string            `json:"level"`
		Since      time.Time         `json:"since"`
		Points     []trends.Point    `json:"points"`
		Forecasts  []trends.Forecast `json:"forecasts"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatal(err)
	}
	if v.APIVersion != 1 || v.Command != "trends" || !v.OK || v.Level != "1m" || len(v.Points) < 30 || len(v.Points) > 31 {
		t.Fatalf("unexpected: level %s, %d points\n%s", v.Level, len(v.Points), out)
	}
	if len(v.Forecasts) != 1 || v.Forecasts[0].Disk != "/data" || v.Forecasts[0].DaysLeft < 4 || v.Forecasts[0].DaysLeft > 6 {
		t.Fatalf("forecast: %+v", v.Forecasts)
	}
}

func TestTrendsSaysWhatItShows(t *testing.T) {
	data := writeTrends(t)
	code, out, _ := runCmd("trends", "--since", "7d", "--data", data)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{"Last 7d", "15m", "CPU", "/data", "fills up in about 5 days", "2.0 GB a day"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "—") {
		t.Error("no em dash in user-facing text")
	}
}

func TestTrendsBeforeAnyReading(t *testing.T) {
	code, out, _ := runCmd("trends", "--data", t.TempDir())
	if code != exitOK || !strings.Contains(out, "No readings yet") {
		t.Fatalf("exit %d: %s", code, out)
	}
	code, out, _ = runCmd("trends", "--json", "--data", t.TempDir())
	if code != exitOK || !strings.Contains(out, `"points": []`) || !strings.Contains(out, `"forecasts": []`) {
		t.Fatalf("empty lists, never null: %s", out)
	}
}

func TestTrendsRefusesASpanItDoesNotKeep(t *testing.T) {
	for _, since := range []string{"0m", "120d", "soon"} {
		if code, _, errOut := runCmd("trends", "--since", since, "--data", t.TempDir()); code != exitInvalid || errOut == "" {
			t.Errorf("--since %s: exit %d %q", since, code, errOut)
		}
	}
}

// writeMonitorTrends stores one reading of a few monitors, and the configuration they are in.
func writeMonitorTrends(t *testing.T) string {
	t.Helper()
	data := writeTrends(t)
	h := trends.NewHistory(filepath.Join(data, "trends"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	num := func(v float64) *float64 { return &v }
	h.Record("site", trends.Reading{ID: "site", Type: "http", Well: true, Value: "response_ms", Unit: "ms", V: num(91.2)})
	h.Record("db", trends.Reading{ID: "db", Type: "database", Well: true, Value: "replica_delay_s", Unit: "s", V: num(0)},
		trends.Reading{ID: "db:connections", Type: "database", Well: true, Value: "connections", V: num(7)})
	h.Record("shop", trends.Reading{ID: "shop", Type: "traffic", Well: true})
	h.Count("shop", time.Now().Unix(), traffic.Row{Status: 200, Took: 25, Timed: true})
	h.Record("old", trends.Reading{ID: "old", Type: "service"})
	h.Close()
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	monitors := map[string]store.MonitorStatus{"site": {Type: "http"}, "db": {Type: "database"}, "shop": {Type: "traffic"}, "new": {Type: "log"}}
	if err := st.Save(store.Snapshot{Server: "s", Updated: time.Now(), Monitors: monitors, Access: &host.Rights{Docker: true}}); err != nil {
		t.Fatal(err)
	}
	return data
}

func seriesOf(t *testing.T, args ...string) (map[string]map[string]any, string) {
	t.Helper()
	code, out, errOut := runCmd(append([]string{"trends", "--json"}, args...)...)
	if code != exitOK {
		t.Fatalf("%v: exit %d: %s %s", args, code, out, errOut)
	}
	var v struct {
		Points []trends.Point   `json:"points"`
		Series []map[string]any `json:"series"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || len(v.Points) == 0 {
		t.Fatalf("%v: %v, %d points of the machine", args, err, len(v.Points))
	}
	got := map[string]map[string]any{}
	for _, s := range v.Series {
		got[s["id"].(string)] = s
	}
	return got, out
}

func TestTrendsOfMonitors(t *testing.T) {
	data := writeMonitorTrends(t)
	all, _ := seriesOf(t, "--monitors", "all", "--data", data)
	if len(all) != 5 {
		t.Fatalf("all: %v", all)
	}
	point := func(id string) map[string]any { return all[id]["points"].([]any)[0].(map[string]any) }
	if s := all["site"]; s["kind"] != "value" || s["value"] != "response_ms" || s["unit"] != "ms" || point("site")["v"] != 91.2 || point("site")["up"] != 1.0 {
		t.Errorf("site: %v", s)
	}
	if p := point("shop"); all["shop"]["kind"] != "traffic" || p["n"] != 1.0 || p["s2"] != 1.0 || p["s5"] != 0.0 || p["b"].(map[string]any)["3"] != 1.0 {
		t.Errorf("shop: %v", all["shop"])
	}
	if all["db:connections"]["value"] != "connections" || len(all["new"]["points"].([]any)) != 0 || all["new"]["type"] != "log" {
		t.Errorf("beside the main value: %v; nothing recorded yet: %v", all["db:connections"], all["new"])
	}
	some, _ := seriesOf(t, "--monitors", "old, db:replica_delay_s", "--data", data)
	if len(some) != 2 || len(some["old"]["points"].([]any)) != 1 || len(some["db:replica_delay_s"]["points"].([]any)) != 1 {
		t.Errorf("a removed monitor, and a main value by its other name: %v", some)
	}
	week, _ := seriesOf(t, "--monitors", "shop", "--since", "7d", "--data", data)
	if len(week["shop"]["points"].([]any)) != 1 {
		t.Errorf("the newest minutes also show in a longer span: %v", week)
	}
	for _, id := range []string{"nope", "site:connections", "db:value"} {
		code, out, _ := runCmd("trends", "--json", "--monitors", "site,"+id, "--data", data)
		if code != exitInvalid || !strings.Contains(out, "there is no monitor with id "+id) || strings.Contains(out, `"series"`) {
			t.Errorf("%s: exit %d %s", id, code, out)
		}
	}
	if code, out, _ := runCmd("trends", "--monitors", "all", "--containers", "--data", data); code != exitOK ||
		!strings.Contains(out, "response_ms (ms)") || !strings.Contains(out, "requests 1, errors 0") || !strings.Contains(out, "No containers were recorded") {
		t.Errorf("as text: %s", out)
	}
}

func TestTrendsAddNothingThatWasNotAsked(t *testing.T) {
	data := writeMonitorTrends(t)
	if _, out, _ := runCmd("trends", "--json", "--data", data); strings.Contains(out, `"series"`) || strings.Contains(out, `"containers"`) {
		t.Error("without --monitors the answer is as before")
	}
	if _, out, _ := runCmd("trends", "--json", "--containers", "--data", data); !strings.Contains(out, `"containers":[]`) || strings.Contains(out, `"series"`) {
		t.Error("no containers is an empty list")
	}
	if _, out, _ := runCmd("status", "--json", "--data", data); !strings.Contains(strings.Join(strings.Fields(out), ""), `"access":{"docker":true,"journal":false,"logs":false}`) {
		t.Errorf("status has no access: %s", out)
	}
}
