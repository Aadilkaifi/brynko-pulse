// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package dbclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCheckQuery(t *testing.T) {
	for _, q := range []string{
		"SELECT count(*) FROM orders", " select 1 ; ", "WITH x AS (SELECT 1) SELECT * FROM x",
		"SELECT count(*)\nFROM orders\nWHERE state = 'a;b -- c'", `SELECT "into" FROM t`, "SELECT 'it''s'",
	} {
		for _, engine := range []string{Postgres, MySQL} {
			if err := CheckQuery(engine, q); err != nil {
				t.Errorf("%s %q: %v", engine, q, err)
			}
		}
	}
	for q, want := range map[string]string{
		"DELETE FROM orders":                   "start with SELECT",
		"SELECTED":                             "start with SELECT",
		"":                                     "start with SELECT",
		"SELECT 1; DROP TABLE orders":          "one statement",
		"SELECT 1;;":                           "one statement",
		"SELECT 1 -- hidden":                   "comment",
		"SELECT /* x */ 1":                     "comment",
		"SELECT * INTO copy FROM orders":       "INTO",
		"SELECT 1 into\noutfile '/tmp/x'":      "INTO",
		`SELECT 1 \! rm`:                       "backslash",
		`SELECT 1 \g /tmp/x`:                   "backslash",
		"SELECT 'open":                         "not closed",
		"SELECT $$'$$; DROP TABLE orders; --'": "$",
		"SELECT 1\x00":                         "cannot be typed",
		"SELECT " + strings.Repeat("1", 2000):  "longer than 2000",
	} {
		if err := CheckQuery(Postgres, q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", q, err, want)
		}
	}
	// A backtick quotes in MySQL only, and # starts a comment there only.
	if CheckQuery(MySQL, "SELECT `a;b` FROM t") != nil || CheckQuery(Postgres, "SELECT `a;b` FROM t") == nil {
		t.Error("backticks")
	}
	if CheckQuery(MySQL, "SELECT 1 # x") == nil || CheckQuery(Postgres, "SELECT count(*) FROM t WHERE a #> '{b}' IS NULL") != nil {
		t.Error("#")
	}
}

// answers plays a client program: one answer a run, keeping what it was given.
type answers struct {
	outs         []Output
	args, env    [][]string
	stdin        []string
	alwaysErrors error
}

func (a *answers) run(_ context.Context, args, env []string, stdin string) (Output, error) {
	a.args, a.env, a.stdin = append(a.args, args), append(a.env, env), append(a.stdin, stdin)
	if a.alwaysErrors != nil {
		return Output{}, a.alwaysErrors
	}
	out := a.outs[0]
	a.outs = a.outs[1:]
	return out, nil
}

func val(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestPostgres(t *testing.T) {
	login := Login{Engine: Postgres, Host: "127.0.0.1", Port: 5432, User: "pulse_read", Password: "s3cret", Database: "shop"}
	for name, c := range map[string]struct {
		line     string
		replica  bool
		running  bool
		delay    any
		conn     any
		connsPct any
	}{
		"a primary":                  {"7\t100\tf\t0\tf\t\tf", false, false, nil, 7.0, 7.0},
		"a quiet, healthy replica":   {"2\t100\tt\t1\tt\t86400.5\tf", true, true, 0.0, 2.0, 2.0},
		"a replica that is behind":   {"2\t100\tt\t1\tf\t42.5\tf", true, true, 42.5, 2.0, 2.0},
		"a replica without primary":  {"2\t100\tt\t0\tt\t900\tf", true, false, 900.0, 2.0, 2.0},
		"a replica without a change": {"2\t100\tt\t1\tf\t\tf", true, true, nil, 2.0, 2.0},
	} {
		a := &answers{outs: []Output{{Stdout: c.line + "\n"}}}
		r, err := Read(context.Background(), login, false, a.run)
		rep := r.Replication
		if err != nil || !rep.Known || rep.Replica != c.replica || rep.Running != c.running || val(rep.DelayS) != c.delay ||
			val(r.Connections) != c.conn || val(r.ConnectionsPct) != c.connsPct {
			t.Errorf("%s: %+v delay %v, %v", name, rep, val(rep.DelayS), err)
		}
		if strings.Contains(strings.Join(a.args[0], " ")+a.stdin[0], "s3cret") || !strings.Contains(strings.Join(a.env[0], " "), "PGPASSWORD=s3cret") {
			t.Errorf("%s: the password belongs in the environment only", name)
		}
		if !strings.HasPrefix(a.stdin[0], "SET default_transaction_read_only = on;") {
			t.Errorf("%s: not read-only first: %s", name, a.stdin[0])
		}
	}
}

func TestQueryValue(t *testing.T) {
	login := Login{Engine: Postgres, Host: "h", Port: 1, User: "u", Query: "SELECT count(*)\nFROM orders;"}
	const own = "7\t100\tf\t0\tf\t\tf\npulse_value\n"
	for out, want := range map[string]string{
		"12\n": "", "12.5\n": "", "-3\n": "", "1\n2\n": "more than one", "1\t2\n": "more than one",
		"\n": "no rows", "": "no rows", "jane@example.com\n": "gave text", "NaN\n": "gave text",
	} {
		a := &answers{outs: []Output{{Stdout: own + out}}}
		r, err := Read(context.Background(), login, false, a.run)
		if want == "" {
			if err != nil || r.Value == nil {
				t.Errorf("%q: %v", out, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "jane") {
			t.Errorf("%q: %v, want %q", out, err, want)
		}
		if !strings.Contains(a.stdin[0], "SELECT * FROM (SELECT count(*) FROM orders) AS pulse_query LIMIT 2;") {
			t.Errorf("script %s", a.stdin[0])
		}
	}
}

func TestErrorsSayWhyAndNeverThePassword(t *testing.T) {
	pg := Login{Engine: Postgres, Host: "127.0.0.1", Port: 5432, User: "u", Password: "s3cret", Query: "SELECT 1"}
	my := Login{Engine: MySQL, Host: "127.0.0.1", Port: 3306, User: "u", Password: "s3cret"}
	rd := Login{Engine: Redis, Host: "127.0.0.1", Port: 6379, Password: "s3cret"}
	for _, c := range []struct {
		l           Login
		out         Output
		unreachable bool
		want        string
	}{
		{pg, Output{Code: 2, Stderr: "psql: error: connection to server at \"127.0.0.1\", port 5432 failed: Connection refused\n\tIs the server running?"}, true, "Connection refused"},
		{pg, Output{Code: 2, Stderr: "psql: error: FATAL:  password authentication failed for user \"u\" s3cret"}, false, "password authentication failed"},
		{pg, Output{Code: 2, Stderr: "psql: error: FATAL:  sorry, too many clients already"}, true, "too many clients"},
		{pg, Output{Code: 3, Stderr: "ERROR:  42P01: relation \"orders\" does not exist\nLINE 1: SELECT"}, false, "relation \"orders\" does not exist"},
		{pg, Output{Code: 3, Stderr: "ERROR:  22P02: invalid input syntax for type integer: \"jane@example.com\""}, false, "failed on the data it read (SQL state 22P02)"},
		{my, Output{Code: 1, Stderr: "mysql: Deprecated program name.\nERROR 2003 (HY000): Can't connect to MySQL server on '127.0.0.1:3306' (111)"}, true, "Can't connect"},
		{my, Output{Code: 1, Stderr: "ERROR 1045 (28000): Access denied for user 'u'@'localhost' (using password: YES)"}, false, "Access denied"},
		{my, Output{Code: 1, Stderr: "ERROR 1040 (HY000): Too many connections"}, true, "Too many connections"},
		{rd, Output{Code: 1, Stderr: "Could not connect to Redis at 127.0.0.1:6379: Connection refused"}, true, "Connection refused"},
		{rd, Output{Stderr: "AUTH failed: WRONGPASS invalid username-password pair", Stdout: "NOAUTH Authentication required."}, false, "redis refused the login"},
	} {
		_, err := Read(context.Background(), c.l, true, (&answers{outs: []Output{c.out}}).run)
		var down *Unreachable
		if err == nil || !strings.Contains(err.Error(), c.want) || errors.As(err, &down) != c.unreachable {
			t.Errorf("%s: %v (unreachable %v), want %q", c.l.Engine, err, down != nil, c.want)
		} else if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "jane") {
			t.Errorf("%v gives away what it must not", err)
		}
	}
	if _, err := Read(context.Background(), pg, false, (&answers{alwaysErrors: context.DeadlineExceeded}).run); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("no answer in time: %v", err)
	}
}

func TestMySQL(t *testing.T) {
	login := Login{Engine: MySQL, Host: "127.0.0.1", Port: 3306, User: "u", Password: "s3cret", Database: "shop", Query: "SELECT 5"}
	own := Output{Stdout: "Threads_connected\t3\nmax_connections\t150\npulse_value\n5\n"}
	status := func(io, sql, behind string) Output {
		return Output{Code: 1, Stderr: "ERROR 1064 (42000) at line 1: You have an error in your SQL syntax",
			Stdout: "*************************** 1. row ***************************\n" +
				"               Slave_IO_State: Waiting for source to send event\n                  Master_Host: db-1\n" +
				"             Slave_IO_Running: " + io + "\n            Slave_SQL_Running: " + sql + "\n" +
				"        Seconds_Behind_Master: " + behind + "\n                   Last_Error: \n"}
	}
	for name, c := range map[string]struct {
		out     Output
		known   bool
		replica bool
		running bool
		delay   any
	}{
		"running":        {status("Yes", "Yes", "7"), true, true, true, 7.0},
		"not connected":  {status("Connecting", "Yes", "NULL"), true, true, false, nil},
		"applier broken": {status("Yes", "No", "NULL"), true, true, false, nil},
		"not a replica":  {Output{}, true, false, false, nil},
		"may not see it": {Output{Code: 1, Stderr: "ERROR 1227 (42000) at line 1: Access denied; you need (at least one of) the SUPER"}, false, false, false, nil},
	} {
		a := &answers{outs: []Output{own, c.out}}
		r, err := Read(context.Background(), login, false, a.run)
		rep := r.Replication
		if err != nil || rep.Known != c.known || rep.Replica != c.replica || rep.Running != c.running || val(rep.DelayS) != c.delay {
			t.Errorf("%s: %+v, %v", name, rep, err)
		}
		if val(r.Value) != 5.0 || val(r.Connections) != 3.0 || val(r.ConnectionsPct) != 2.0 {
			t.Errorf("%s: %v of %v%%, value %v", name, val(r.Connections), val(r.ConnectionsPct), val(r.Value))
		}
		if a.args[0][0] != "--no-defaults" || !strings.HasPrefix(a.stdin[0], "SET SESSION TRANSACTION READ ONLY;") {
			t.Errorf("%s: %v %s", name, a.args[0], a.stdin[0])
		}
		// The later of the two wins; without the names there is nothing to find the fields by.
		if i := slices.Index(a.args[1], "--column-names"); i < slices.Index(a.args[1], "--skip-column-names") {
			t.Errorf("%s: field names are not asked for: %v", name, a.args[1])
		}
		if strings.Contains(strings.Join(append(a.args[0], a.args[1]...), " ")+a.stdin[0], "s3cret") {
			t.Errorf("%s: the password is in the arguments or the script", name)
		}
	}
	a := &answers{outs: []Output{own}}
	if r, err := Read(context.Background(), login, true, a.run); err != nil || r.Replication.Known || len(a.args) != 1 {
		t.Errorf("replication left out: %+v %v", r, err)
	}
	if r := parseReplicaStatus("Replica_IO_Running: Yes\nReplica_SQL_Running: Yes\nSeconds_Behind_Source: 3\n" +
		"Replica_IO_Running: Yes\nReplica_SQL_Running: No\nSeconds_Behind_Source: NULL\n"); r.Running || r.DelayS != nil {
		t.Errorf("two sources, one broken: %+v", r)
	}
}

func TestRedis(t *testing.T) {
	login := Login{Engine: Redis, Host: "127.0.0.1", Port: 6379, User: "pulse", Password: "s3cret", Database: "2", Key: `my "queue"`}
	info := "# Server\r\nredis_version:7.2.4\r\n# Clients\r\nconnected_clients:5\r\nmaxclients:10000\r\n"
	for name, c := range map[string]struct {
		tail    string
		value   any
		replica bool
		running bool
		delay   any
	}{
		"a list":        {"role:master\r\n\r\n12\nWRONGTYPE Operation against a key\n", 12.0, false, false, nil},
		"a stream":      {"role:master\r\n\r\nWRONGTYPE Operation against a key\n7\n", 7.0, false, false, nil},
		"no such key":   {"role:master\r\n\r\n0\n0\n", 0.0, false, false, nil},
		"a replica":     {"role:slave\r\nmaster_link_status:up\r\n\r\n0\n0\n", 0.0, true, true, 0.0},
		"a lost master": {"role:slave\r\nmaster_link_status:down\r\nmaster_link_down_since_seconds:33\r\n\r\n0\n0\n", 0.0, true, false, 33.0},
	} {
		a := &answers{outs: []Output{{Stdout: info + c.tail}}}
		r, err := Read(context.Background(), login, false, a.run)
		rep := r.Replication
		if err != nil || val(r.Value) != c.value || rep.Replica != c.replica || rep.Running != c.running || val(rep.DelayS) != c.delay || val(r.Connections) != 5.0 {
			t.Errorf("%s: %+v value %v, %v", name, rep, val(r.Value), err)
		}
		if want := `LLEN "my\x20\x22queue\x22"`; !strings.Contains(a.stdin[0], want) {
			t.Errorf("the key is not one word: %s", a.stdin[0])
		}
		if strings.Contains(strings.Join(a.args[0], " "), "s3cret") {
			t.Errorf("%s: the password is in the arguments", name)
		}
	}
	a := &answers{outs: []Output{{Stdout: info + "role:master\r\n\r\nWRONGTYPE x\nWRONGTYPE x\n"}}}
	if _, err := Read(context.Background(), login, false, a.run); err == nil || !strings.Contains(err.Error(), "not a list or a stream") {
		t.Errorf("a string key: %v", err)
	}
}

// A replica fed from archived logs has no connection to lose, and a quiet primary sends it
// nothing: neither is a delay, so nothing is claimed.
func TestPostgresFromArchivedLogs(t *testing.T) {
	a := &answers{outs: []Output{{Stdout: "2\t100\tt\t0\tf\t86400\tt\n"}}}
	r, err := Read(context.Background(), Login{Engine: Postgres, Host: "h", Port: 5432, User: "u", Password: "p"}, false, a.run)
	rep := r.Replication
	if err != nil || rep.Known || !rep.Replica || rep.DelayS != nil || !strings.Contains(rep.Why, "archived logs") {
		t.Errorf("%+v, %v", rep, err)
	}
}
