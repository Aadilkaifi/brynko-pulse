// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
)

func TestContainerUse(t *testing.T) {
	stats := ""
	s := &ContainerStats{log: slog.New(slog.NewTextHandler(io.Discard, nil)), before: map[string]cpuTicks{},
		client: &http.Client{Transport: dockerAnswers(func(r *http.Request) (int, []byte) {
			if strings.HasSuffix(r.URL.Path, "/stats") {
				return 200, []byte(stats)
			}
			return 200, []byte(`{"RestartCount": 3}`)
		})}}
	answer := func(cpu, machine, usage, limit uint64, cache string) {
		stats = fmt.Sprintf(`{"cpu_stats":{"cpu_usage":{"total_usage":%d},"system_cpu_usage":%d},
			"memory_stats":{"usage":%d,"limit":%d,"stats":{%s}}}`, cpu, machine, usage, limit, cache)
	}
	c := containerRef{ID: "abc", Name: "shop"}

	answer(100, 1000, 300, 1000, `"inactive_file":100`)
	use, ticks, err := s.one(context.Background(), c)
	if err != nil || use.CPU != nil || use.MemBytes != 200 || use.MemPct != 20 || use.Restarts != 3 || use.Name != "shop" {
		t.Fatalf("first look: %+v %v", use, err)
	}
	s.before[c.ID] = ticks
	answer(350, 2000, 50, 1000, `"total_inactive_file":80,"inactive_file":1`)
	if use, _, _ = s.one(context.Background(), c); use.CPU == nil || *use.CPU != 25 || use.MemBytes != 0 {
		t.Errorf("a quarter of the machine, and more cache than use: %+v", use)
	}
	answer(10, 3000, 50, 0, "")
	if use, _, _ = s.one(context.Background(), c); use.CPU != nil || use.MemPct != 0 {
		t.Errorf("started again, without a limit: %+v", use)
	}
	if (*ContainerStats)(nil).Read(context.Background()) != nil {
		t.Error("where containers are not read there are none")
	}
}

func TestReadings(t *testing.T) {
	for _, tc := range []struct {
		typ, when string
		v         rule.Values
		failed    bool
		want      string // id value unit number, one for each series
	}{
		{"http", "ok == false", rule.Values{"latency_ms": 12.0, "ok": true}, false, "m response_ms ms 12"},
		{"http", "ok == false", nil, true, "m   -"},
		{"ssl", "days_left < 14", nil, true, ""},
		{"ssl", "days_left < 14", rule.Values{"days_left": 30.0}, false, "m days_left days 30"},
		{"log", "matches > 5", rule.Values{"matches": 2.0}, false, "m matches  2"},
		{"file", "size_bytes > 5", rule.Values{"size_bytes": 9.0, "age": 1.0}, false, "m size_bytes bytes 9"},
		{"file", "age > 1h", rule.Values{"size_bytes": 9.0, "age": 1.0}, false, "m age s 1"},
		{"command", "exit_code != 0", rule.Values{"exit_code": 0.0}, false, "m   -"},
		{"command", "value > 1", rule.Values{"value": 4.0}, false, "m value  4"},
		{"service", "running == false", rule.Values{"running": true}, false, "m   -"},
		{"cpu", "used_percent > 90", nil, true, ""},
		{"database", "up == 0", rule.Values{"up": true, "connections": 3.0}, false, "m connections  3"},
		{"database", "up == 0", rule.Values{"up": true, "connections": 3.0, "replica_delay_s": 0.0}, false, "m connections  3|m:replica_delay_s replica_delay_s s 0"},
		{"database", "replica_delay_s > 60", rule.Values{"up": true, "connections": 3.0, "replica_delay_s": 0.0}, false, "m replica_delay_s s 0|m:connections connections  3"},
		{"database", "connections_pct > 90", rule.Values{"up": true, "connections": 3.0}, false, "m connections  3"},
		{"database", "value > 1", rule.Values{"up": true, "connections": 3.0, "replica_delay_s": 1.0, "value": 7.0}, false,
			"m value  7|m:connections connections  3|m:replica_delay_s replica_delay_s s 1"},
		{"database", "up == 0", rule.Values{"up": false}, false, "m connections  -"},
	} {
		when, err := rule.Parse(tc.when)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range Readings("m", tc.typ, when, Verdict{Failed: tc.failed, Bad: tc.failed}, tc.v) {
			n := "-"
			if r.V != nil {
				n = fmt.Sprint(*r.V)
			}
			if r.Well == tc.failed || r.Type != tc.typ {
				t.Errorf("%s: %+v", tc.typ, r)
			}
			got = append(got, fmt.Sprintf("%s %s %s %s", r.ID, r.Value, r.Unit, n))
		}
		if strings.Join(got, "|") != tc.want {
			t.Errorf("%s %v:\n got %q\nwant %q", tc.typ, tc.v, strings.Join(got, "|"), tc.want)
		}
	}
}
