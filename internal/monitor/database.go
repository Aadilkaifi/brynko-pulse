// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/dbclient"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
)

const (
	// databaseTimeout covers connecting and every statement, each limited on its own too.
	databaseTimeout = dbclient.Limit + 5*time.Second
	databaseOutput  = 256 << 10
	// notReplicaFor is how long a MySQL server that was not a replica is not asked again,
	// since the question costs a second connection.
	notReplicaFor = 10 * time.Minute
)

// database asks a database how it is through the engine's own client program.
type database struct {
	login    dbclient.Login
	password string // the ${NAME} reference
	secrets  config.Secrets
	judged   []string // the values the conditions compare
	p        platform.Platform

	notReplica time.Time // when it last was not one
}

func newDatabase(m config.Monitor, d Deps) (Checker, error) {
	if m.Engine == "" {
		return nil, errors.New("a database monitor needs an engine")
	}
	if m.Query != "" {
		if err := dbclient.CheckQuery(m.Engine, m.Query); err != nil {
			return nil, err
		}
	}
	c := &database{password: m.Password, secrets: d.Secrets, p: d.Platform,
		login: dbclient.Login{Engine: m.Engine, Host: or(m.Host, "127.0.0.1"), Port: m.Port, User: m.User,
			Database: m.Database, Query: m.Query, Key: m.Key}}
	if c.login.Port == 0 {
		c.login.Port = dbclient.Port(m.Engine)
	}
	for _, text := range []string{or(m.AlertWhen, defaultCondition("database")), m.ClearWhen} {
		if cond, err := rule.Parse(text); err == nil {
			c.judged = append(c.judged, cond.Metric)
		}
	}
	return c, nil
}

func (c *database) judges(metrics ...string) bool {
	return slices.ContainsFunc(metrics, func(m string) bool { return slices.Contains(c.judged, m) })
}

func (c *database) Check(ctx context.Context) (rule.Values, error) {
	login := c.login
	var err error
	if login.Password, err = c.secrets.Require(c.password); err != nil {
		return nil, &Blind{err}
	}
	program, err := c.program()
	if err != nil {
		return nil, &Blind{err}
	}
	wantsReplica := c.judges("replicating", "replica_delay_s")
	skip := !wantsReplica && time.Since(c.notReplica) < notReplicaFor
	r, err := dbclient.Read(ctx, login, skip, func(ctx context.Context, args, env []string, stdin string) (dbclient.Output, error) {
		return c.run(ctx, program, args, env, stdin)
	})
	var down *dbclient.Unreachable
	if errors.As(err, &down) {
		if c.judges("up") {
			return rule.Values{"up": false, "error": down.Reason}, nil
		}
		return nil, fmt.Errorf("the database does not answer: %w", err)
	}
	if err != nil { // it answers, and refuses the login or what it asks
		return nil, &Blind{err}
	}
	v := rule.Values{"up": true}
	add := func(name string, n *float64) {
		if n != nil {
			v[name] = *n
		}
	}
	add("connections", r.Connections)
	add("connections_pct", r.ConnectionsPct)
	add("value", r.Value)
	rep := r.Replication
	if !skip && !rep.Replica {
		c.notReplica = time.Now()
	}
	if rep.Replica {
		v["replicating"] = rep.Running
		add("replica_delay_s", rep.DelayS)
	}
	if !wantsReplica {
		return v, nil
	}
	_, delay := v["replica_delay_s"]
	switch {
	case !rep.Known:
		return nil, &Blind{errors.New(or(rep.Why, "the database does not say whether it is a replica"))}
	case !rep.Replica:
		return nil, &Blind{errors.New("this database is not a replica (any more), so it has no replication to judge")}
	case !delay && c.judges("replica_delay_s"):
		if !rep.Running {
			return nil, &Problem{errors.New("replication has stopped, so this replica falls behind")}
		}
		return nil, &Blind{errors.New("the database does not say how far behind this replica is")}
	}
	return v, nil
}

// program finds the engine's client: on the PATH, or where its packages put it.
func (c *database) program() (string, error) {
	var dirs []string
	if c.p != nil {
		for _, pattern := range c.p.ProgramDirs() {
			found, _ := filepath.Glob(pattern)
			sort.Sort(sort.Reverse(sort.StringSlice(found))) // the newest version first
			dirs = append(dirs, found...)
		}
	}
	for _, name := range dbclient.Programs(c.login.Engine) {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
		for _, dir := range dirs {
			if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return path, nil
			}
		}
	}
	return "", dbclient.Missing(c.login.Engine)
}

// clientEnv are the variables a client program gets from pulse's own environment. The rest,
// such as settings that point it at another server, is left out.
var clientEnv = []string{"PATH", "HOME", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "TEMP", "TMP"}

func (c *database) run(ctx context.Context, program string, args, env []string, stdin string) (dbclient.Output, error) {
	var prepare func(*exec.Cmd) error
	if c.p != nil {
		prepare = c.p.PrepareCommand
	}
	stdout, stderr := &limitedBuffer{n: databaseOutput}, &limitedBuffer{n: databaseOutput}
	code, err := runCommand(ctx, prepare, append([]string{program}, args...), databaseTimeout, func(cmd *exec.Cmd) {
		if cmd.Env == nil {
			for _, name := range clientEnv {
				if v, ok := os.LookupEnv(name); ok {
					cmd.Env = append(cmd.Env, name+"="+v)
				}
			}
		}
		cmd.Env = append(append(slices.Clip(cmd.Env), "LC_ALL=C"), env...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), stdout, stderr
	})
	return dbclient.Output{Code: code, Stdout: stdout.buf.String(), Stderr: stderr.buf.String()}, err
}
