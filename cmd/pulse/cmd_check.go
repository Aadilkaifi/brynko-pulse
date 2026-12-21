// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/alert"
	"github.com/Aadilkaifi/brynko-pulse/internal/channel"
	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/fsutil"
	"github.com/Aadilkaifi/brynko-pulse/internal/monitor"
	"github.com/Aadilkaifi/brynko-pulse/internal/notify"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
	"github.com/Aadilkaifi/brynko-pulse/internal/runner"
)

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

const testDetails = `  pulse test channel <name>           sends a test alert through one channel
  pulse test channel <name> --check   checks an email channel without sending anything: connects,
                                      logs in and has the server accept every recipient
  pulse test monitor <id>             runs one monitor once and shows what it measures`

func cmdTest(args []string, stdout, stderr io.Writer) int {
	p := platformFor()
	fs := newFlags("test", stderr)
	cfgDir := fs.String("config", p.ConfigDir(), "configuration directory")
	dataDir := fs.String("data", p.DataDir(), "where state and alert history are kept")
	asJSON := fs.Bool("json", false, "print JSON")
	check := fs.Bool("check", false, "channel: check it would deliver without sending anything (email only)")
	if fs.Parse(reorderFlags(args)) != nil {
		return exitUsage
	}
	if fs.NArg() != 2 || (fs.Arg(0) != "channel" && fs.Arg(0) != "monitor") {
		fs.Usage()
		return exitUsage
	}
	cfg, err := runner.Load(runner.Options{ConfigDir: *cfgDir, Platform: p})
	if err != nil {
		return fail(stdout, stderr, *asJSON, "test", err)
	}
	if fs.Arg(0) == "channel" {
		return testChannel(cfg, fs.Arg(1), *check, stdout, stderr, *asJSON)
	}
	return testMonitor(cfg, fs.Arg(1), *dataDir, p, stdout, stderr, *asJSON)
}

func fail(stdout, stderr io.Writer, asJSON bool, command string, err error) int {
	if asJSON {
		return finishJSON(stdout, stderr, newEnvelope(command, err), err)
	}
	fmt.Fprintln(stderr, err)
	return exitInvalid
}

func testChannel(cfg *config.Config, id string, check bool, stdout, stderr io.Writer, asJSON bool) int {
	d := notify.New(cfg, channel.NewHTTPClient(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if check {
		return checkChannel(d, id, stdout, stderr, asJSON)
	}
	a := alert.Alert{Server: cfg.ServerName, ServerAddress: cfg.ServerAddress, Monitor: "test", MonitorName: "test", MonitorType: "test",
		Kind: alert.KindTest, Severity: "info", At: time.Now(),
		Detail: fmt.Sprintf("This is a test alert from pulse on %s. If you can read it, the %s channel works.", cfg.ServerName, id)}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := d.SendNow(ctx, id, a)
	if err != nil {
		err = fmt.Errorf("the test alert through %s failed: %w", id, err)
	}
	if asJSON {
		return finishJSON(stdout, stderr, struct {
			envelope
			Channel string `json:"channel"`
		}{newEnvelope("test", err), id}, err)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitInvalid
	}
	fmt.Fprintf(stdout, "Sent a test alert through %s. Check that it arrived.\n", id)
	return exitOK
}

// checkChannel is `pulse test channel <name> --check`: everything short of sending.
func checkChannel(d *notify.Dispatcher, id string, stdout, stderr io.Writer, asJSON bool) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := d.CheckNow(ctx, id)
	if err != nil && !errors.Is(err, channel.ErrCannotCheck) {
		err = fmt.Errorf("checking %s failed: %w", id, err)
	}
	if asJSON {
		return finishJSON(stdout, stderr, struct {
			envelope
			Channel string `json:"channel"`
			Sent    bool   `json:"sent"`
		}{newEnvelope("test", err), id, false}, err)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitInvalid
	}
	fmt.Fprintf(stdout, "Checked %s: the mail server accepted the login and every recipient. Nothing was sent.\n", id)
	return exitOK
}

// monitorTest is what one check of a monitor found, as `pulse test` reports it.
type monitorTest struct {
	Monitor    string      `json:"monitor"`
	Type       string      `json:"type"`
	Values     rule.Values `json:"values"`
	Condition  string      `json:"condition"`
	WouldAlert bool        `json:"would_alert"`
	Detail     string      `json:"detail"`
}

func testMonitor(cfg *config.Config, id, dataDir string, p platform.Platform, stdout, stderr io.Writer, asJSON bool) int {
	var m *config.Monitor
	for i := range cfg.Monitors {
		if cfg.Monitors[i].ID == id {
			m = &cfg.Monitors[i]
		}
	}
	if m == nil {
		return fail(stdout, stderr, asJSON, "test", fmt.Errorf("there is no monitor with id %s", id))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	res, err := checkMonitor(ctx, cfg, *m, dataDir, p)
	if err != nil {
		return fail(stdout, stderr, asJSON, "test", err)
	}
	if asJSON {
		return writeJSON(stdout, stderr, struct {
			envelope
			monitorTest
		}{newEnvelope("test", nil), res})
	}
	printMonitorTest(stdout, res)
	return exitOK
}

// checkMonitor runs one monitor once with the configuration's defaults applied.
// An error means the monitor cannot be built; a failing check is a result.
func checkMonitor(ctx context.Context, cfg *config.Config, m config.Monitor, dataDir string, p platform.Platform) (monitorTest, error) {
	eff := m.Effective(cfg.Defaults)
	chk, defaultAlert, err := monitor.New(eff, monitor.Deps{Platform: p, DataDir: dataDir,
		OutputLimit: cfg.Limits.CommandOutputBytes, Started: time.Now(), Secrets: cfg.Secrets})
	if err != nil {
		return monitorTest{}, err
	}
	cond := eff.AlertWhen
	if cond == "" {
		cond = defaultAlert
	}
	alertC, err := rule.Parse(cond)
	if err != nil {
		return monitorTest{}, err
	}
	res := monitorTest{Monitor: eff.ID, Type: eff.Type, Values: rule.Values{}, Condition: alertC.Raw}
	if t, ok := chk.(monitor.Tester); ok {
		if err := t.Test(ctx); err != nil {
			res.WouldAlert, res.Detail = true, alert.CheckFailedPrefix+err.Error()
			return res, nil
		}
	}
	values, err := chk.Check(ctx)
	if errors.Is(err, monitor.ErrNotReady) { // measured between two samples, such as cpu
		time.Sleep(time.Second)
		values, err = chk.Check(ctx)
	}
	if values != nil {
		res.Values = values
	}
	if errors.Is(err, monitor.ErrNotReady) {
		res.Detail = "this monitor follows new events while pulse runs, so a one-off test has nothing to measure"
		return res, nil
	}
	verdict := monitor.Judge(eff.Type, chk, alertC, nil, values, err)
	res.WouldAlert, res.Detail = verdict.Bad, verdict.Detail
	return res, nil
}

func printMonitorTest(w io.Writer, res monitorTest) {
	for _, k := range rule.Names(res.Values) {
		fmt.Fprintf(w, "  %-22s %s\n", k, monitor.DescribeValue(res.Type, k, res.Values[k]))
	}
	verdict := "not met, no alert"
	if res.WouldAlert {
		verdict = "MET, this would alert"
	}
	fmt.Fprintf(w, "Alert rule: %s  ->  %s (%s)\n", res.Condition, verdict, res.Detail)
}

func cmdPing(args []string, stdout, stderr io.Writer) int {
	fs := newFlags("ping", stderr)
	dataDir := fs.String("data", platformFor().DataDir(), "where state and alert history are kept")
	if fs.Parse(reorderFlags(args)) != nil {
		return exitUsage
	}
	if fs.NArg() != 1 || !idRe.MatchString(fs.Arg(0)) {
		fmt.Fprintln(stderr, "Usage: pulse ping <heartbeat-monitor-id>")
		return exitUsage
	}
	path := monitor.HeartbeatFile(*dataDir, fs.Arg(0))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		fmt.Fprintln(stderr, "Cannot record the heartbeat:", err)
		return exitInvalid
	}
	// Replacing the file, rather than touching it, works for any user allowed to
	// write in the folder, whoever pinged last.
	if err := fsutil.WriteAtomic(path, nil, 0o660); err != nil {
		fmt.Fprintln(stderr, "Cannot record the heartbeat:", err)
		return exitInvalid
	}
	fmt.Fprintf(stdout, "Heartbeat recorded for %s.\n", fs.Arg(0))
	return exitOK
}
