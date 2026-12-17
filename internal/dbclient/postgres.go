// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package dbclient

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// postgresScript starts read-only and limited, so everything after it is. A login that may
// not see the details of the WAL receiver still sees its row, with an empty status.
const postgresScript = `SET default_transaction_read_only = on;
SET statement_timeout = %d;
SELECT (SELECT sum(numbackends) FROM pg_stat_database), current_setting('max_connections'),
 pg_is_in_recovery(),
 (SELECT count(*) FROM pg_stat_wal_receiver WHERE status IS NULL OR status = 'streaming'),
 COALESCE(pg_last_wal_receive_lsn() <= pg_last_wal_replay_lsn(), false),
 EXTRACT(EPOCH FROM now() - pg_last_xact_replay_timestamp()),
 pg_last_wal_receive_lsn() IS NULL
  AND COALESCE((SELECT setting = '' FROM pg_settings WHERE name = 'primary_conninfo'), false);
`

func readPostgres(ctx context.Context, l Login, run Runner) (Reading, error) {
	db := l.Database
	if db == "" {
		db = "postgres"
	}
	args := []string{"--no-psqlrc", "--no-align", "--tuples-only", "--quiet", "--no-password", "--field-separator=\t",
		"--set=ON_ERROR_STOP=1", "--set=VERBOSITY=verbose",
		"--host=" + l.Host, "--port=" + strconv.Itoa(l.Port), "--username=" + l.User, "--dbname=" + conninfo(db)}
	env := []string{"PGPASSWORD=" + l.Password, "PGCONNECT_TIMEOUT=" + strconv.Itoa(int(connectTimeout/time.Second)),
		"PGAPPNAME=brynko-pulse", "PGCLIENTENCODING=UTF8"}
	script := fmt.Sprintf(postgresScript, Limit.Milliseconds())
	if l.Query != "" {
		script += "SELECT '" + valueMark + "';\n" + limited(l.Query)
	}
	out, err := run(ctx, args, env, script)
	if err != nil {
		return Reading{}, err
	}
	if out.Code != 0 {
		return Reading{}, l.postgresError(out)
	}
	own, value := after(splitLines(out.Stdout), valueMark)
	if len(own) != 1 {
		return Reading{}, errors.New("psql gave an answer pulse does not understand")
	}
	f := strings.Split(own[0], "\t")
	if len(f) != 7 {
		return Reading{}, errors.New("psql gave an answer pulse does not understand")
	}
	var r Reading
	if used, ok := parseNumber(f[0]); ok {
		r.Connections = &used
		if most, ok := parseNumber(f[1]); ok {
			r.ConnectionsPct = percentOf(used, most)
		}
	}
	r.Replication = Replication{Known: true, Replica: f[2] == "t"}
	if r.Replication.Replica {
		r.Replication.Running = f[3] != "0"
		if r.Replication.Running && f[4] == "t" {
			zero := 0.0 // everything received is replayed: a quiet primary, not a slow replica
			r.Replication.DelayS = &zero
		} else if !r.Replication.Running && f[6] == "t" {
			// Fed from archived logs: no connection to lose, and how old its last change is may
			// only mean that the primary had nothing to send.
			r.Replication.Known, r.Replication.Why = false, "this replica takes its changes from archived logs, so it cannot be said how far behind it is"
		} else if behind, ok := parseNumber(f[5]); ok {
			behind = max(0, behind)
			r.Replication.DelayS = &behind
		}
	}
	if l.Query != "" {
		r.Value, err = queryValue(value)
	}
	return r, err
}

// conninfo keeps a database name from being read as connection settings, which psql does
// when it holds a = or starts like an address.
func conninfo(db string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(db) + "'"
}

// refusals are answers of a server that works but does not let this login in.
var refusals = []string{"password authentication failed", "no password supplied", "no pg_hba.conf entry",
	"authentication failed", "is not permitted to log in", "does not exist", "permission denied for database",
	"not currently accepting connections"}

func (l Login) postgresError(out Output) error {
	if out.Code != 2 { // a statement failed
		return l.failed(out.Stderr)
	}
	text := strings.TrimPrefix(l.firstError(out.Stderr), "psql: error: ")
	for _, s := range refusals {
		if strings.Contains(text, s) {
			return errors.New(text)
		}
	}
	return &Unreachable{Reason: text}
}
