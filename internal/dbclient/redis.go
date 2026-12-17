// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package dbclient

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func readRedis(ctx context.Context, l Login, run Runner) (Reading, error) {
	args := []string{"-h", l.Host, "-p", strconv.Itoa(l.Port)}
	if l.User != "" {
		args = append(args, "--user", l.User)
	}
	if l.Database != "" {
		args = append(args, "-n", l.Database)
	}
	var env []string
	if l.Password != "" {
		env = []string{"REDISCLI_AUTH=" + l.Password}
	}
	script := "INFO\n"
	if l.Key != "" {
		script += "LLEN " + redisWord(l.Key) + "\nXLEN " + redisWord(l.Key) + "\n"
	}
	out, err := run(ctx, args, env, script)
	if err != nil {
		return Reading{}, err
	}
	lines := splitLines(out.Stdout)
	info := map[string]string{}
	for _, line := range lines {
		if name, value, ok := strings.Cut(line, ":"); ok {
			if _, have := info[name]; !have {
				info[name] = strings.TrimSpace(value)
			}
		}
	}
	if info["redis_version"] == "" {
		return Reading{}, l.redisError(out)
	}
	var r Reading
	if used, ok := parseNumber(info["connected_clients"]); ok {
		r.Connections = &used
		if most, ok := parseNumber(info["maxclients"]); ok {
			r.ConnectionsPct = percentOf(used, most)
		}
	}
	r.Replication = redisReplication(info)
	if l.Key == "" {
		return r, nil
	}
	for _, line := range lines[max(0, len(lines)-2):] {
		if n, err := strconv.ParseUint(strings.TrimSpace(line), 10, 63); err == nil {
			v := float64(n)
			r.Value = &v
			return r, nil // the second is an error when the key is a list, and 0 when there is no key
		}
	}
	return r, fmt.Errorf("the length of %s cannot be read: it is not a list or a stream, or the login may not read it", l.Key)
}

func redisReplication(info map[string]string) Replication {
	r := Replication{Known: info["role"] != "", Replica: info["role"] == "slave"}
	if !r.Replica {
		return r
	}
	r.Running = info["master_link_status"] == "up"
	if r.Running {
		zero := 0.0
		r.DelayS = &zero
	} else if down, ok := parseNumber(info["master_link_down_since_seconds"]); ok && down >= 0 {
		r.DelayS = &down
	}
	return r
}

// redisWord writes a key so redis-cli reads it as one word, whatever it holds.
func redisWord(key string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := range len(key) {
		c := key[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(":_-.{}/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (l Login) redisError(out Output) error {
	all := out.Stderr + "\n" + out.Stdout
	switch {
	case strings.Contains(all, "NOAUTH"), strings.Contains(all, "WRONGPASS"), strings.Contains(all, "invalid password"):
		return errors.New("redis refused the login: the password (or user) is missing or wrong")
	case strings.Contains(all, "NOPERM"):
		return errors.New("the login may not run INFO, which pulse needs")
	}
	for _, line := range splitLines(all) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "Warning") {
			return &Unreachable{Reason: l.redact(line)}
		}
	}
	return &Unreachable{Reason: "redis gave no answer"}
}
