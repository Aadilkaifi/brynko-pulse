// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package runner

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/alert"
	"github.com/Aadilkaifi/brynko-pulse/internal/engine"
	"github.com/Aadilkaifi/brynko-pulse/internal/notify"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/silence"
	"github.com/Aadilkaifi/brynko-pulse/internal/store"
	"github.com/Aadilkaifi/brynko-pulse/internal/trends"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o750)
		if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
}

// End to end: a file that does not exist fires an alert to a webhook,
// creating it resolves the alert, and both land in state and history.
func TestRunFiresAndResolves(t *testing.T) {
	var mu sync.Mutex
	var got []alert.Alert
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a alert.Alert
		json.NewDecoder(r.Body).Decode(&a)
		mu.Lock()
		got = append(got, a)
		mu.Unlock()
	}))
	defer hook.Close()

	cfgDir, dataDir := t.TempDir(), t.TempDir()
	watched := filepath.Join(t.TempDir(), "backup.tar")
	writeFiles(t, cfgDir, map[string]string{
		"pulse.yaml":    "version: 1\nserver_name: test-box\ndefaults:\n  notify: [hook]\n  interval: 1s\n",
		"channels.yaml": "channels:\n  hook:\n    type: webhook\n    url: " + hook.URL + "\n",
		"monitors/m.yaml": "monitors:\n  - id: backup\n    type: file\n    path: " + filepath.ToSlash(watched) +
			"\n    alert_when: age > 1d\n    severity: critical\n",
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Version: "test"})
	}()

	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 1 })
	os.WriteFile(watched, []byte("x"), 0o600)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if got[0].Kind != alert.KindFiring || !strings.Contains(got[0].Detail, "does not exist") || got[1].Kind != alert.KindResolved {
		t.Fatalf("alerts = %+v", got)
	}
	mu.Unlock()

	snap, err := store.ReadState(dataDir)
	if err != nil || snap == nil || snap.Monitors["backup"].Status != engine.OK || snap.Server != "test-box" {
		t.Fatalf("state = %+v, %v", snap, err)
	}
	recs, _ := store.History(dataDir, 10)
	if len(recs) != 2 || recs[0].Kind != alert.KindResolved || len(recs[1].Channels) != 1 {
		t.Fatalf("history = %+v", recs)
	}
}

// A check that cannot run alerts only when the next one cannot run either, says so, and
// its recovery says the monitor can be checked again.
func TestACheckThatCannotRunAlertsOnceItFailsTwice(t *testing.T) {
	old := engine.FailedFor
	engine.FailedFor = time.Second
	t.Cleanup(func() { engine.FailedFor = old })
	var mu sync.Mutex
	var got []alert.Alert
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a alert.Alert
		json.NewDecoder(r.Body).Decode(&a)
		mu.Lock()
		got = append(got, a)
		mu.Unlock()
	}))
	defer hook.Close()

	cfgDir, dataDir := t.TempDir(), t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	check, _ := json.Marshal([]string{os.Args[0], "-test.run=^TestHelperTouch$", "--", "number", ready})
	writeFiles(t, cfgDir, map[string]string{
		"pulse.yaml":    "version: 1\nserver_name: test-box\ndefaults:\n  notify: [hook]\n  interval: 1s\n",
		"channels.yaml": "channels:\n  hook:\n    type: webhook\n    url: " + hook.URL + "\n",
		"monitors/m.yaml": "monitors:\n  - id: queue\n    type: command\n    run: " + string(check) +
			"\n    parse: number\n    alert_when: value < 0\n",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Version: "test"})
	}()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 1 })
	os.WriteFile(ready, nil, 0o600)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	fired, back := got[0], got[1]
	if fired.Kind != alert.KindFiring || !fired.CheckFailed || fired.At.Sub(fired.Since) < time.Second ||
		!strings.HasPrefix(fired.Subject(), "[Cannot check] test-box: queue: ") {
		t.Fatalf("first alert = %+v (%s)", fired, fired.Subject())
	}
	if back.Kind != alert.KindResolved || !back.CheckFailed || !strings.Contains(back.Subject(), "can be checked again") {
		t.Fatalf("second alert = %+v (%s)", back, back.Subject())
	}
}

// Right after an install, `pulse status` must find a state, not report pulse as never run until the
// first save tick five seconds later.
func TestRunReportsAsSoonAsItStarts(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	writeFiles(t, cfgDir, map[string]string{
		"pulse.yaml":      "version: 1\nserver_name: test-box\ndefaults:\n  interval: 1h\n",
		"monitors/m.yaml": "monitors:\n  - id: mem\n    type: memory\n    alert_when: used_percent > 99\n",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Version: "test"})
	}()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(2 * time.Second) // well before the first save tick (saveEvery)
	for time.Now().Before(deadline) {
		if snap, err := store.ReadState(dataDir); err == nil && snap != nil {
			if _, ok := snap.Monitors["mem"]; !ok || snap.Server != "test-box" {
				t.Fatalf("first state = %+v", snap)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no state %v after start; the first save came only with the %v tick", 2*time.Second, saveEvery)
}

func TestRunRefusesInvalidConfig(t *testing.T) {
	cfgDir := t.TempDir()
	writeFiles(t, cfgDir, map[string]string{"pulse.yaml": "version: 2\nserver_name: x\n"})
	err := Run(context.Background(), Options{ConfigDir: cfgDir, DataDir: t.TempDir(), Platform: platform.Current(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true})
	if err == nil || !strings.Contains(err.Error(), "pulse validate") {
		t.Fatalf("err = %v", err)
	}
}

func TestReloadKeepsRunningOnBadConfig(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	writeFiles(t, cfgDir, map[string]string{
		"pulse.yaml":      "version: 1\nserver_name: before\n",
		"monitors/m.yaml": "monitors:\n  - id: mem\n    type: memory\n    alert_when: used_percent > 101\n",
	})
	reload := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Reload: reload})
	}()

	waitFor(t, func() bool {
		s, _ := store.ReadState(dataDir)
		return s != nil && s.Server == "before"
	})
	writeFiles(t, cfgDir, map[string]string{"pulse.yaml": "version: 1\nserver_name: [broken\n"})
	reload <- struct{}{}
	writeFiles(t, cfgDir, map[string]string{"pulse.yaml": "version: 1\nserver_name: after\n"})
	reload <- struct{}{}
	waitFor(t, func() bool {
		s, _ := store.ReadState(dataDir)
		return s != nil && s.Server == "after"
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A silence holds alerts back; when it ends with the problem still there,
// exactly one alert goes out.
func TestSilenceHoldsThenReminds(t *testing.T) {
	var mu sync.Mutex
	var got []alert.Alert
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a alert.Alert
		json.NewDecoder(r.Body).Decode(&a)
		mu.Lock()
		got = append(got, a)
		mu.Unlock()
	}))
	defer hook.Close()

	cfgDir, dataDir := t.TempDir(), t.TempDir()
	writeFiles(t, cfgDir, map[string]string{
		"pulse.yaml":    "version: 1\nserver_name: box\ndefaults:\n  notify: [hook]\n  interval: 1s\n",
		"channels.yaml": "channels:\n  hook:\n    type: webhook\n    url: " + hook.URL + "\n",
		"monitors/m.yaml": "monitors:\n  - id: gone\n    type: file\n    path: " +
			filepath.ToSlash(filepath.Join(t.TempDir(), "missing")) + "\n    alert_when: age > 1d\n",
	})
	if _, err := silence.Add(dataDir, silence.All, 3*time.Second, "deploy", time.Now()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true})
	}()

	waitFor(t, func() bool {
		recs, _ := store.History(dataDir, 10)
		return len(recs) == 1 && recs[0].Silenced
	})
	mu.Lock()
	if len(got) != 0 {
		t.Fatalf("sent during the silence: %+v", got)
	}
	mu.Unlock()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 1 })
	time.Sleep(2500 * time.Millisecond) // more checks; the cooldown must keep them quiet
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].Kind != alert.KindFiring || !strings.Contains(got[0].Detail, "after the silence ended") {
		t.Fatalf("want one reminder after the silence, got %+v", got)
	}
}

// An alert a channel could not deliver gets its own history line, tied to the alert by its
// kind and time, so "sent to email" is never read as "email arrived".
func TestUndeliveredAlertIsInHistory(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{o: Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, st: st}
	at := time.Date(2026, 10, 17, 20, 23, 20, 0, time.UTC)
	r.undelivered(notify.Failure{Channel: "email", Err: "connect to smtp.example.co:587: no such host",
		Alert: alert.Alert{Monitor: "api", MonitorName: "API", Kind: alert.KindFiring, Severity: "critical", At: at}})
	recs, _ := store.History(dir, 5)
	if len(recs) != 1 {
		t.Fatalf("history = %+v", recs)
	}
	got := recs[0]
	if got.Kind != store.KindUndelivered || got.Monitor != "api" || got.Name != "API" || got.Severity != "critical" ||
		got.AlertKind != alert.KindFiring || !got.AlertAt.Equal(at) || len(got.Channels) != 1 || got.Channels[0] != "email" ||
		!strings.Contains(got.Detail, "no such host") {
		t.Fatalf("record = %+v", got)
	}
}

// A restart keeps a channel's last delivery error while channels.yaml and secrets.env are
// as they were when it was saved, and starts fresh once either changed.
func TestRestartKeepsChannelHealth(t *testing.T) {
	for _, changed := range []bool{false, true} {
		cfgDir, dataDir := t.TempDir(), t.TempDir()
		writeFiles(t, cfgDir, map[string]string{
			"pulse.yaml":      "version: 1\nserver_name: test-box\ndefaults:\n  interval: 1h\n",
			"channels.yaml":   "channels:\n  hook:\n    type: webhook\n    url: https://example.invalid/h\n",
			"monitors/m.yaml": "monitors:\n  - id: mem\n    type: memory\n    alert_when: used_percent > 99\n",
		})
		old := time.Now().Add(-time.Hour)
		for _, f := range []string{"pulse.yaml", "channels.yaml", "monitors/m.yaml"} {
			os.Chtimes(filepath.Join(cfgDir, filepath.FromSlash(f)), old, old)
		}
		st, _ := store.Open(dataDir)
		st.Save(store.Snapshot{Server: "test-box", Updated: time.Now().Add(-time.Minute),
			Channels: map[string]store.ChannelStatus{"hook": {Type: "webhook", LastError: "no such host",
				LastErrorAt: time.Now().Add(-2 * time.Minute)}}})
		if changed {
			os.Chtimes(filepath.Join(cfgDir, "channels.yaml"), time.Now(), time.Now())
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(),
				Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Version: "test"})
		}()
		waitFor(t, func() bool {
			snap, err := store.ReadState(dataDir)
			return err == nil && snap != nil && snap.PID != 0
		})
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		snap, _ := store.ReadState(dataDir)
		if got := snap.Channels["hook"].LastError; (got == "no such host") == changed {
			t.Fatalf("changed=%v: last error after restart = %q", changed, got)
		}
	}
}

// The watchdog checks in soon after start with the key from secrets.env, the server's
// name and the email addresses of its channels, and status shows how it went.
func TestWatchdogChecksInAndStatusShowsIt(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	var auth string
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c map[string]any
		json.NewDecoder(r.Body).Decode(&c)
		mu.Lock()
		got, auth = append(got, c), r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer relay.Close()

	cfgDir, dataDir := t.TempDir(), t.TempDir()
	writeFiles(t, cfgDir, map[string]string{
		"pulse.yaml": "version: 1\nserver_name: test-box\nserver_address: 203.0.113.10\ndefaults:\n  notify: [team]\n  interval: 1h\n" +
			"watchdog:\n  key: ${PULSE_BRYNKO_KEY}\n  url: " + relay.URL + "\n",
		// The dead-server alert goes through brynko relay channels (every one, when it names none).
		"channels.yaml": "channels:\n  team:\n    type: brynko\n    api_key: ${PULSE_BRYNKO_KEY}\n" +
			"    email: [ops@example.com, oncall@example.com]\n",
		"secrets.env":     "PULSE_BRYNKO_KEY=k3y\n",
		"monitors/m.yaml": "monitors:\n  - id: mem\n    type: memory\n    alert_when: used_percent > 99\n",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(), HTTPClient: relay.Client(),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Version: "test"})
	}()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 1 })
	waitFor(t, func() bool {
		snap, _ := store.ReadState(dataDir)
		return snap != nil && snap.Watchdog != nil && !snap.Watchdog.LastOK.IsZero()
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	c := got[0]
	if auth != "Bearer k3y" || c["server"] != "test-box" || c["address"] != "203.0.113.10" || c["version"] != "test" ||
		len(c["email"].([]any)) != 2 || c["every"] != float64(60) {
		t.Fatalf("check-in = %v, auth %q", c, auth)
	}
	snap, _ := store.ReadState(dataDir)
	if w := snap.Watchdog; w.LastError != "" || len(w.Email) != 2 {
		t.Fatalf("watchdog status = %+v", w)
	}
}

// What monitors read is recorded over time, also across a changed configuration, and a
// traffic monitor goes on counting after it.
func TestRunRecordsMonitorsOverTime(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) }))
	defer site.Close()
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	logFile := filepath.Join(t.TempDir(), "access.log")
	writeFiles(t, filepath.Dir(logFile), map[string]string{"access.log": ""})
	config := func(errors string) map[string]string {
		return map[string]string{
			"pulse.yaml": "version: 1\nserver_name: test-box\ndefaults:\n  interval: 1s\n",
			"monitors/m.yaml": "monitors:\n  - id: site\n    type: http\n    url: " + site.URL + "\n" +
				"  - id: shop\n    type: traffic\n    source: {file: '" + filepath.ToSlash(logFile) + "'}\n" +
				"    format: {v: 1, kind: fields, time: {at: 3}, request: {at: 4}, status: {at: 5}}\n    alert_when: " + errors + "\n",
		}
	}
	writeFiles(t, cfgDir, config("errors > 5"))
	request := func() {
		f, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.WriteString(`203.0.113.9 - - [` + time.Now().Format("02/Jan/2006:15:04:05 -0700") + `] "GET /?token=abc HTTP/1.1" 200 5` + "\n")
	}
	ctx, cancel := context.WithCancel(context.Background())
	reload := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ConfigDir: cfgDir, DataDir: dataDir, Platform: platform.Current(), Reload: reload,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SkipSecurityCheck: true, Version: "test"})
	}()
	time.Sleep(1500 * time.Millisecond) // the log is followed from its end
	request()
	time.Sleep(1500 * time.Millisecond)
	writeFiles(t, cfgDir, config("errors > 9"))
	reload <- struct{}{}
	request()
	time.Sleep(2500 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	past, err := trends.ReadPast(filepath.Join(dataDir, trendsDir), trends.Levels[0], time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	n := int64(0)
	for _, p := range past.Series("shop").Points {
		n += p.N
	}
	if n != 2 {
		t.Errorf("%d requests recorded, want 2", n)
	}
	if s := past.Series("site"); len(s.Points) == 0 || s.Points[0].V == nil || *s.Points[0].Up != 1 {
		t.Errorf("site: %+v", s)
	}
	files, _ := filepath.Glob(filepath.Join(dataDir, "*", "*"))
	for _, f := range append(files, filepath.Join(dataDir, "state.json")) {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "203.0.113") || strings.Contains(string(b), "token") {
			t.Errorf("%s holds a visitor's address or a query", f)
		}
	}
}
