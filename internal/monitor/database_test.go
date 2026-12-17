// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
)

// The test program plays psql when it is started under that name, so the checks run a real
// program: its arguments, its environment and what it prints.
func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), "psql") {
		playPsql()
	}
	os.Exit(m.Run())
}

func playPsql() {
	script, _ := io.ReadAll(os.Stdin)
	if strings.Contains(strings.Join(os.Args, " ")+string(script), "s3cret") || os.Getenv("PGPASSWORD") != "s3cret" ||
		os.Getenv("PULSE_OTHER_SECRET") != "" {
		fmt.Fprintln(os.Stderr, "ERROR:  the password or the environment is not as it should be")
		os.Exit(3)
	}
	for _, a := range os.Args {
		if a == "--port=1" {
			fmt.Fprintln(os.Stderr, "psql: error: connection to server failed: Connection refused")
			os.Exit(2)
		}
		if a == "--port=2" {
			fmt.Println("7\t100\tt\t1\tf\t42.5\tf")
			os.Exit(0)
		}
	}
	fmt.Println("7\t100\tf\t0\tf\t\tf")
	os.Exit(0)
}

type clientDirs struct {
	platform.Platform
	dirs []string
}

func (p clientDirs) ProgramDirs() []string        { return p.dirs }
func (clientDirs) PrepareCommand(*exec.Cmd) error { return nil }

func psqlFolder(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	name := "psql"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDatabaseMonitor(t *testing.T) {
	dir := psqlFolder(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PULSE_OTHER_SECRET", "x")
	check := func(port int, alert string, secrets config.Secrets, dirs ...string) (rule.Values, error) {
		chk, _, err := New(config.Monitor{ID: "db", Type: "database", Engine: "postgres", User: "u", Port: port,
			Password: "${PULSE_TEST_DB}", AlertWhen: alert}, Deps{Platform: clientDirs{dirs: dirs}, Secrets: secrets})
		if err != nil {
			t.Fatal(err)
		}
		return chk.Check(context.Background())
	}
	good := config.Secrets{"PULSE_TEST_DB": "s3cret"}

	if v, err := check(5432, "", good, dir); err != nil || v["up"] != true || v["connections"] != 7.0 || v["replicating"] != nil {
		t.Errorf("a primary: %v %v", v, err)
	}
	if v, err := check(2, "replica_delay_s > 60", good, dir); err != nil || v["replica_delay_s"] != 42.5 || v["replicating"] != true {
		t.Errorf("a replica: %v %v", v, err)
	}
	if v, err := check(1, "", good, dir); err != nil || v["up"] != false || !strings.Contains(v["error"].(string), "refused") {
		t.Errorf("nothing answers: %v %v", v, err)
	} else if c, _ := rule.Parse("up == 0"); Describe("database", c, v) != "Not answering (reason connection to server failed: Connection refused)" {
		t.Errorf("in words: %s", Describe("database", c, v))
	}
	for name, c := range map[string]struct {
		port    int
		alert   string
		secrets config.Secrets
		dirs    []string
		want    string
	}{
		"delay of a primary": {5432, "replica_delay_s > 60", good, []string{dir}, "not a replica"},
		"delay, unreachable": {1, "replica_delay_s > 60", good, []string{dir}, "does not answer"},
		"no client program":  {5432, "", good, nil, "Install the package postgresql-client"},
		"no password set":    {5432, "", config.Secrets{}, []string{dir}, "PULSE_TEST_DB is not set"},
	} {
		if _, err := check(c.port, c.alert, c.secrets, c.dirs...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
