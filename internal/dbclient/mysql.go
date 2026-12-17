// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package dbclient

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// mysqlScript starts read-only and limited. MySQL and MariaDB name the time limit
// differently; each reads its own part and skips the other's as a comment.
const mysqlScript = `SET SESSION TRANSACTION READ ONLY;
SET SESSION /*!50708 max_execution_time=%d, */ /*M!100101 max_statement_time=%d, */ wait_timeout=60;
SHOW GLOBAL STATUS LIKE 'Threads_connected';
SELECT 'max_connections', @@GLOBAL.max_connections;
`

// replicaScript asks both ways: new servers know the first, old ones the second.
const replicaScript = "SHOW REPLICA STATUS;\nSHOW SLAVE STATUS;\n"

func (l Login) mysqlArgs(more ...string) (args, env []string) {
	args = []string{"--no-defaults", "--batch", "--skip-column-names", "--protocol=TCP", "--host=" + l.Host,
		"--port=" + strconv.Itoa(l.Port), "--user=" + l.User, "--connect-timeout=" + strconv.Itoa(int(connectTimeout/time.Second)),
		"--default-character-set=utf8mb4"}
	if l.loopback() {
		// Newer MariaDB programs refuse a certificate made by the server itself. On this
		// same machine there is nobody in between to fear.
		args = append(args, "--loose-skip-ssl-verify-server-cert")
	}
	return append(args, more...), []string{"MYSQL_PWD=" + l.Password}
}

func readMySQL(ctx context.Context, l Login, skipReplica bool, run Runner) (Reading, error) {
	var more []string
	if l.Database != "" {
		more = append(more, "--database="+l.Database)
	}
	args, env := l.mysqlArgs(more...)
	script := fmt.Sprintf(mysqlScript, Limit.Milliseconds(), int(Limit/time.Second))
	if l.Query != "" {
		script += "SELECT '" + valueMark + "';\n" + limited(l.Query)
	}
	out, err := run(ctx, args, env, script)
	if err != nil {
		return Reading{}, err
	}
	if out.Code != 0 {
		return Reading{}, l.mysqlError(out)
	}
	own, value := after(splitLines(out.Stdout), valueMark)
	got := map[string]float64{}
	for _, line := range own {
		name, text, _ := strings.Cut(line, "\t")
		if v, ok := parseNumber(text); ok {
			got[name] = v
		}
	}
	var r Reading
	if used, ok := got["Threads_connected"]; ok {
		r.Connections = &used
		r.ConnectionsPct = percentOf(used, got["max_connections"])
	}
	var queryErr error
	if l.Query != "" {
		r.Value, queryErr = queryValue(value)
	}
	if !skipReplica {
		if r.Replication, err = l.mysqlReplication(ctx, run); err != nil {
			return Reading{}, err
		}
	}
	return r, queryErr
}

func (l Login) mysqlReplication(ctx context.Context, run Runner) (Replication, error) {
	// Read field by field, so this time the program must print their names.
	args, env := l.mysqlArgs("--vertical", "--column-names", "--force")
	out, err := run(ctx, args, env, replicaScript)
	if err != nil {
		return Replication{}, err
	}
	if strings.TrimSpace(out.Stdout) != "" {
		return parseReplicaStatus(out.Stdout), nil
	}
	// One of the two ways is unknown to most servers, which is not a reason.
	for _, line := range splitLines(out.Stderr) {
		if m := mysqlErrorCode.FindStringSubmatch(line); m != nil && m[1] != "1064" {
			if m[1] == "1227" || m[1] == "1045" {
				return Replication{Why: "the login may not see the replication state; it needs the right REPLICATION CLIENT (on MariaDB 10.5 and newer: SLAVE MONITOR)"}, nil
			}
			return Replication{Why: l.redact(line)}, nil
		}
	}
	return Replication{Known: true}, nil
}

// parseReplicaStatus reads SHOW REPLICA STATUS written one field a line. A server that
// follows several others is as good as the worst of them.
func parseReplicaStatus(text string) Replication {
	r := Replication{Known: true, Running: true}
	unknownDelay := false
	for _, line := range splitLines(text) {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if !ok {
			name, value = strings.TrimSuffix(strings.TrimSpace(line), ":"), ""
		}
		switch name {
		case "Replica_IO_Running", "Slave_IO_Running", "Replica_SQL_Running", "Slave_SQL_Running":
			r.Replica = true
			r.Running = r.Running && value == "Yes"
		case "Seconds_Behind_Source", "Seconds_Behind_Master":
			if v, ok := parseNumber(value); !ok {
				unknownDelay = true
			} else if r.DelayS == nil || v > *r.DelayS {
				r.DelayS = &v
			}
		}
	}
	if unknownDelay {
		r.DelayS = nil
	}
	if !r.Replica {
		return Replication{Known: true}
	}
	return r
}

var mysqlErrorCode = regexp.MustCompile(`ERROR ([0-9]+)`)

func (l Login) mysqlError(out Output) error {
	text := l.firstError(out.Stderr)
	if m := mysqlErrorCode.FindStringSubmatch(out.Stderr); m != nil {
		code, _ := strconv.Atoi(m[1])
		// 2000 and up come from the client program: it got no working connection. The others
		// are a server with no room left, or one that is stopping.
		if code >= 2000 && code < 3000 || code == 1040 || code == 1053 || code == 1203 {
			return &Unreachable{Reason: text}
		}
		return l.failed(out.Stderr)
	}
	return errors.New(text)
}
