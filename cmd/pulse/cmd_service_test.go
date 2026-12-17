// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform/host"
)

// fakeService records what install and uninstall asked the platform to do.
type fakeService struct {
	platform.Platform
	installed   *host.InstallOptions
	uninstalled *host.UninstallOptions
	err         error
	reloaded    bool
	reloads     int
	healRights  [][]string // every list SetHealRights was given
	rights      bool       // Install reports the rights it gave, as on Linux, to a new account
}

func (f *fakeService) SetHealRights(_ context.Context, services []string) (host.HealRights, error) {
	f.healRights = append(f.healRights, services)
	return host.HealRights{}, nil
}

func (f *fakeService) ReloadService(context.Context) (bool, error) {
	f.reloads++
	return f.reloaded, nil
}

func (f *fakeService) Install(_ context.Context, o host.InstallOptions) (host.InstallResult, error) {
	f.installed = &o
	res := host.InstallResult{Service: host.ServiceName, Steps: []string{"did it"}, Next: []string{"pulse status"}}
	if f.rights {
		res.Rights = &host.Rights{Docker: o.Docker.Grant(true, true, false), Journal: o.Journal.Grant(true, true, false),
			Logs: o.Logs == host.AccessAllow}
	}
	return res, f.err
}

func (f *fakeService) Uninstall(_ context.Context, o host.UninstallOptions) (host.UninstallResult, error) {
	f.uninstalled = &o
	return host.UninstallResult{Steps: []string{"removed"}}, f.err
}

func useFake(t *testing.T, err error) *fakeService {
	f := &fakeService{Platform: platform.Current(), err: err}
	platformFor = func() platform.Platform { return f }
	t.Cleanup(func() { platformFor = platform.Current })
	return f
}

func TestUninstallFlags(t *testing.T) {
	if code, _, _ := runCmd("uninstall", "--yes"); code != exitUsage {
		t.Error("--yes without --purge should be a usage error")
	}
	if code, _, _ := runCmd("uninstall", "extra"); code != exitUsage {
		t.Error("extra arguments should be a usage error")
	}
}

func TestPurgeNeedsConfirmation(t *testing.T) {
	f := useFake(t, nil)
	cfg := filepath.Join(t.TempDir(), "cfg")
	if code, _, errOut := runCmd("init", "--config", cfg); code != exitOK {
		t.Fatal(errOut)
	}

	code, out, _ := runCmd("uninstall", "--purge", "--json", "--config", cfg, "--data", t.TempDir())
	var v struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(out), &v) != nil || v.OK || !strings.Contains(v.Error, "--yes") || code != exitInvalid {
		t.Fatalf("--json purge without --yes: exit %d, %s", code, out)
	}

	stdin = strings.NewReader("no\n")
	defer func() { stdin = os.Stdin }()
	code, out, errOut := runCmd("uninstall", "--purge", "--config", cfg, "--data", t.TempDir())
	if code != exitInvalid || !strings.Contains(out, "Type delete") || !strings.Contains(errOut, "not confirmed") {
		t.Fatalf("exit %d, out %q, err %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(cfg, "pulse.yaml")); err != nil || f.uninstalled != nil {
		t.Fatal("an unconfirmed purge must not change anything")
	}
}

func TestInstallCreatesConfigFirst(t *testing.T) {
	f := useFake(t, nil)
	cfg, data := filepath.Join(t.TempDir(), "cfg"), t.TempDir()
	code, out, errOut := runCmd("install", "--config", cfg, "--data", data)
	if code != exitOK {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if !strings.Contains(out, "Created the starter configuration") || !strings.Contains(out, "pulse status") {
		t.Errorf("output: %q", out)
	}
	if f.installed == nil || f.installed.ConfigDir != cfg || f.installed.DataDir != data || f.installed.Source == "" {
		t.Fatalf("install options: %+v", f.installed)
	}
}

// An upgrade runs install without options: it must not give back a right taken away.
func TestInstallKeepsTheRightsChosenBefore(t *testing.T) {
	f := useFake(t, nil)
	f.rights = true
	cfg, data := filepath.Join(t.TempDir(), "cfg"), t.TempDir()
	install := func(args ...string) host.InstallOptions {
		t.Helper()
		args = append([]string{"install", "--config", cfg, "--data", data, "--no-discover"}, args...)
		if code, out, errOut := runCmd(args...); code != exitOK {
			t.Fatalf("%v: exit %d: %s %s", args, code, out, errOut)
		}
		return *f.installed
	}
	recorded := func() host.Rights {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(cfg, rightsFile))
		var r host.Rights
		if err != nil || json.Unmarshal(b, &r) != nil {
			t.Fatalf("no record: %v %s", err, b)
		}
		return r
	}

	if o := install(); o.Docker != host.AccessKeep || o.Journal != host.AccessKeep {
		t.Fatalf("first install with no record: %+v", o)
	}
	if r := recorded(); !r.Docker || !r.Journal {
		t.Fatalf("a new account gets both rights: %+v", r)
	}
	install("--no-docker")
	if r := recorded(); r.Docker || !r.Journal {
		t.Fatalf("after --no-docker: %+v", r)
	}
	if o := install(); o.Docker != host.AccessDeny || o.Journal != host.AccessAllow {
		t.Fatalf("a plain install (an upgrade) must keep the choice: %+v", o)
	}
	install("--no-journal")
	if o := install(); o.Docker != host.AccessDeny || o.Journal != host.AccessDeny {
		t.Fatalf("both taken away: %+v", o)
	}
	if o := install("--docker"); o.Docker != host.AccessAllow || o.Journal != host.AccessDeny {
		t.Fatalf("--docker gives Docker back only: %+v", o)
	}
	if r := recorded(); !r.Docker || r.Journal {
		t.Fatalf("after --docker: %+v", r)
	}

	// A broken record is ignored: the platform keeps what the account has.
	if err := os.WriteFile(filepath.Join(cfg, rightsFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if o := install(); o.Docker != host.AccessKeep || o.Journal != host.AccessKeep {
		t.Fatalf("with a broken record: %+v", o)
	}
}

// Reading web logs is given only when asked for, and an account put in the group by hand stays
// in it: without a choice of ours there is nothing to take away.
func TestInstallLetsPulseReadWebLogsOnlyWhenAsked(t *testing.T) {
	f := useFake(t, nil)
	f.rights = true
	cfg, data := filepath.Join(t.TempDir(), "cfg"), t.TempDir()
	install := func(args ...string) host.Access {
		t.Helper()
		args = append([]string{"install", "--config", cfg, "--data", data, "--no-discover"}, args...)
		if code, out, errOut := runCmd(args...); code != exitOK {
			t.Fatalf("%v: exit %d: %s %s", args, code, out, errOut)
		}
		return f.installed.Logs
	}
	for i, step := range []struct {
		args []string
		want host.Access
	}{
		{nil, host.AccessKeep}, {nil, host.AccessKeep}, {[]string{"--logs"}, host.AccessAllow}, {nil, host.AccessAllow},
		{[]string{"--no-logs"}, host.AccessDeny}, {nil, host.AccessKeep},
	} {
		if got := install(step.args...); got != step.want {
			t.Errorf("install %d %v: %v, want %v", i, step.args, got, step.want)
		}
	}
	// The record of version 0.3 has no word about logs.
	if err := os.WriteFile(filepath.Join(cfg, rightsFile), []byte(`{"docker": true, "journal": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := install(); got != host.AccessKeep || f.installed.Docker != host.AccessAllow || f.installed.Journal != host.AccessDeny {
		t.Errorf("after a 0.3 record: %+v", f.installed)
	}
}

func TestInstallRefusesBothWaysAtOnce(t *testing.T) {
	f := useFake(t, nil)
	for _, pair := range [][]string{{"--docker", "--no-docker"}, {"--journal", "--no-journal"}, {"--logs", "--no-logs"}} {
		args := append([]string{"install", "--config", filepath.Join(t.TempDir(), "cfg"), "--data", t.TempDir()}, pair...)
		if code, _, _ := runCmd(args...); code != exitUsage {
			t.Errorf("%v: exit %d, want usage", pair, code)
		}
	}
	if f.installed != nil {
		t.Fatal("nothing may be installed")
	}
}

// A platform without these rights (Windows) leaves no record.
func TestInstallRecordsNothingWithoutRights(t *testing.T) {
	useFake(t, nil)
	cfg := filepath.Join(t.TempDir(), "cfg")
	if code, out, errOut := runCmd("install", "--config", cfg, "--data", t.TempDir(), "--no-discover"); code != exitOK {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(cfg, rightsFile)); !os.IsNotExist(err) {
		t.Fatalf("record written: %v", err)
	}
}

func TestInstallStopsOnBadConfig(t *testing.T) {
	f := useFake(t, nil)
	cfg := filepath.Join(t.TempDir(), "cfg")
	if code, _, errOut := runCmd("init", "--config", cfg); code != exitOK {
		t.Fatal(errOut)
	}
	if err := os.WriteFile(filepath.Join(cfg, "pulse.yaml"), []byte("version: 1\nnope: true\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCmd("install", "--config", cfg, "--data", t.TempDir()); code != exitInvalid || !strings.Contains(errOut, "errors") {
		t.Fatalf("exit %d, %q", code, errOut)
	}
	if f.installed != nil {
		t.Fatal("a bad configuration must stop install before the system is changed")
	}
}

func TestInstallReportsPlatformError(t *testing.T) {
	useFake(t, fmt.Errorf("install: %w", host.ErrNotAdmin))
	code, out, _ := runCmd("install", "--json", "--config", filepath.Join(t.TempDir(), "cfg"), "--data", t.TempDir())
	var v struct {
		OK      bool     `json:"ok"`
		Error   string   `json:"error"`
		Created bool     `json:"config_created"`
		Steps   []string `json:"steps"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.OK || !v.Created || !strings.Contains(v.Error, "Administrator") || code != exitInvalid {
		t.Fatalf("exit %d, %s", code, out)
	}
}

func TestPurgeDeletesAfterConfirmation(t *testing.T) {
	f := useFake(t, nil)
	cfg, data := filepath.Join(t.TempDir(), "cfg"), filepath.Join(t.TempDir(), "data")
	if code, _, errOut := runCmd("init", "--config", cfg); code != exitOK {
		t.Fatal(errOut)
	}
	if code, _, _ := runCmd("ping", "--data", data, "job"); code != exitOK {
		t.Fatal("ping")
	}
	stdin = strings.NewReader("delete\n")
	defer func() { stdin = os.Stdin }()
	if code, out, errOut := runCmd("uninstall", "--purge", "--config", cfg, "--data", data); code != exitOK {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if f.uninstalled == nil || !f.uninstalled.Purge {
		t.Fatal("platform uninstall not asked to purge")
	}
	for _, d := range []string{cfg, data} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s still exists", d)
		}
	}
}

func TestInstallRefusesRelativeRoot(t *testing.T) {
	root := string(filepath.Separator)
	if code, _, errOut := runCmd("install", "--config", root, "--data", t.TempDir()); code != exitInvalid || !strings.Contains(errOut, "root of a disk") {
		t.Fatalf("exit %d, %q", code, errOut)
	}
}

// The right to restart services follows the heal rules: granted for exactly the
// services that heal by restarting, changed when the configuration changes,
// and taken away on uninstall.
func TestHealRightsFollowTheConfiguration(t *testing.T) {
	f := useFake(t, nil)
	cfg, data := filepath.Join(t.TempDir(), "cfg"), t.TempDir()
	if code, _, errOut := runCmd("init", "--config", cfg); code != exitOK {
		t.Fatal(errOut)
	}
	writeMon := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfg, "monitors", "web.yaml"), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	writeMon("monitors:\n" +
		"  - id: web\n    type: service\n    service: nginx\n    heal:\n      steps:\n        - restart_service: [php8.3-fpm, nginx]\n" +
		"  - id: site\n    type: http\n    url: https://example.com\n    heal:\n      mode: auto\n      steps:\n        - restart_service: [nginx]\n" +
		"  - id: off\n    type: service\n    service: mysql\n    enabled: false\n    heal:\n      steps:\n        - restart_service: [mysql]\n" +
		"  - id: kept\n    type: service\n    service: redis\n    heal:\n      mode: \"off\"\n      steps:\n        - restart_service: [redis]\n" +
		"  - id: api\n    type: container\n    container: api\n    heal:\n      steps:\n        - restart_container: [api]\n")
	if code, out, errOut := runCmd("install", "--config", cfg, "--data", data, "--no-discover"); code != exitOK {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	if len(f.healRights) != 1 || strings.Join(f.healRights[0], ",") != "nginx,php8.3-fpm" {
		t.Fatalf("install granted %v, want nginx and php8.3-fpm once each (mysql's monitor is off, redis's fix is off, a container needs no right)", f.healRights)
	}

	stdin = strings.NewReader("monitors:\n  - id: web\n    type: service\n    service: nginx\n")
	defer func() { stdin = os.Stdin }()
	if code, out, errOut := runCmd("config", "set", "monitors/web.yaml", "--config", cfg); code != exitOK {
		t.Fatalf("config set: %d %s %s", code, out, errOut)
	}
	if last := f.healRights[len(f.healRights)-1]; len(last) != 0 {
		t.Fatalf("after removing the heal rule: %v, want no services", last)
	}

	if code, _, errOut := runCmd("uninstall", "--config", cfg, "--data", data); code != exitOK {
		t.Fatal(errOut)
	}
	if last := f.healRights[len(f.healRights)-1]; last != nil {
		t.Fatalf("uninstall left %v", last)
	}
}
