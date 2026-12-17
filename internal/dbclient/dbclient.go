// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

// Package dbclient asks a database how it is, through the engine's own client program
// (psql, mysql or mariadb, redis-cli). Sessions are read-only and limited in time. The
// password goes to the program in its environment, never in its arguments.
package dbclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Engines pulse can ask.
const (
	Postgres = "postgres"
	MySQL    = "mysql"
	MariaDB  = "mariadb"
	Redis    = "redis"
)

const (
	// Limit is the longest one statement may run.
	Limit          = 10 * time.Second
	connectTimeout = 5 * time.Second
	maxErrorChars  = 300
)

// Port is the engine's usual port.
func Port(engine string) int {
	switch engine {
	case Postgres:
		return 5432
	case Redis:
		return 6379
	}
	return 3306
}

// Login says which database to ask and what.
type Login struct {
	Engine, Host   string
	Port           int
	User, Password string
	Database       string
	Query          string // one read-only statement giving one number; checked by CheckQuery
	Key            string // redis: a list or stream whose length is the value
}

// Reading is what the database answered. A nil number is one it did not give.
type Reading struct {
	Connections    *float64
	ConnectionsPct *float64
	Replication    Replication
	Value          *float64
}

// Replication is the database's place as a replica.
type Replication struct {
	// Known is false when the login may not see it, and Why says so.
	Known   bool
	Why     string
	Replica bool
	Running bool
	DelayS  *float64 // how far behind its primary it is; nil when that cannot be said
}

// Runner runs the client program with the arguments, the extra environment and the text on
// its standard input, and gives what it printed and its exit code. An error means it
// could not be run, or did not finish in time.
type Runner func(ctx context.Context, args, env []string, stdin string) (Output, error)

// Output is what a client program printed.
type Output struct {
	Code           int
	Stdout, Stderr string
}

// Unreachable means there is no working connection: nothing answers, or it answers that it
// cannot take one now.
type Unreachable struct{ Reason string }

func (e *Unreachable) Error() string { return e.Reason }

// Programs are the names the engine's client may have, best first.
func Programs(engine string) []string {
	switch engine {
	case Postgres:
		return []string{"psql"}
	case MySQL:
		return []string{"mysql", "mariadb"}
	case MariaDB:
		return []string{"mariadb", "mysql"}
	}
	return []string{"redis-cli", "valkey-cli"}
}

// Missing says what to install when none of the programs is there.
func Missing(engine string) error {
	pkg := map[string]string{Postgres: "postgresql-client (or postgresql)", MySQL: "mysql-client (or mysql)",
		MariaDB: "mariadb-client (or mariadb)", Redis: "redis-tools (or redis)"}[engine]
	return fmt.Errorf("the program %s is not on this server, and pulse needs it to ask the database. Install the package %s",
		Programs(engine)[0], pkg)
}

// Read asks the database. skipReplica leaves out the replication question where it costs a
// second run of the client (MySQL and MariaDB).
func Read(ctx context.Context, l Login, skipReplica bool, run Runner) (Reading, error) {
	switch l.Engine {
	case Postgres:
		return readPostgres(ctx, l, run)
	case MySQL, MariaDB:
		return readMySQL(ctx, l, skipReplica, run)
	case Redis:
		return readRedis(ctx, l, run)
	}
	return Reading{}, fmt.Errorf("unknown engine %q", l.Engine)
}

// valueMark is printed before the answer to the query, so that answer is never mistaken
// for one of pulse's own.
const valueMark = "pulse_value"

// limited is the query as one part of a bigger one, so it can return little and change nothing.
func limited(query string) string {
	q, _ := clean(query)
	return "SELECT * FROM (" + q + ") AS pulse_query LIMIT 2;\n"
}

// queryValue reads the one number the query gave. What it gave instead is not repeated: it
// may be someone's data.
func queryValue(lines []string) (*float64, error) {
	if len(lines) == 0 {
		return nil, errors.New("the query gave no rows; it must give one number")
	}
	if len(lines) > 1 || strings.Contains(lines[0], "\t") {
		return nil, errors.New("the query gave more than one value; it must give one number")
	}
	text := strings.TrimSpace(lines[0])
	if text == "" || text == "NULL" {
		return nil, errors.New("the query gave an empty value; it must give one number")
	}
	v, ok := parseNumber(text)
	if !ok {
		return nil, errors.New("the query gave text; it must give one number")
	}
	return &v, nil
}

func parseNumber(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v, err == nil && v-v == 0 // not infinite, not NaN
}

func percentOf(part, whole float64) *float64 {
	if whole <= 0 {
		return nil
	}
	p := part * 100 / whole
	return &p
}

func splitLines(s string) []string {
	s = strings.Trim(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// after splits the lines at the mark.
func after(lines []string, mark string) (before, rest []string) {
	for i, l := range lines {
		if l == mark {
			return lines[:i], lines[i+1:]
		}
	}
	return lines, nil
}

// firstError is the first line of the program's errors that says something, without the
// password in case a program repeats it.
func (l Login) firstError(stderr string) string {
	for _, line := range splitLines(stderr) {
		line = strings.TrimSpace(line)
		low := strings.ToLower(line)
		if line == "" || strings.Contains(low, "warning") || strings.Contains(low, "deprecated") {
			continue
		}
		return l.redact(line)
	}
	return "no reason given"
}

func (l Login) redact(s string) string {
	if l.Password != "" {
		s = strings.ReplaceAll(s, l.Password, "***")
	}
	if len(s) > maxErrorChars {
		s = strings.ToValidUTF8(s[:maxErrorChars], "") + "..."
	}
	return s
}

// dataError is an SQL state that says the data itself could not be used. Such a message can
// repeat a value from the data.
var dataError = regexp.MustCompile(`\b(2[23][0-9A-Z]{3})\b`)

// failed words an error the database gave for one of the statements.
func (l Login) failed(stderr string) error {
	text := l.firstError(stderr)
	if m := dataError.FindString(text); m != "" && strings.Contains(text, "ERROR") {
		return fmt.Errorf("the query failed on the data it read (SQL state %s)", m)
	}
	return errors.New(text)
}

func (l Login) loopback() bool {
	ip := net.ParseIP(l.Host)
	return l.Host == "localhost" || ip != nil && ip.IsLoopback()
}
