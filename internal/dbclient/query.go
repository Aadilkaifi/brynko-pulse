// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package dbclient

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// MaxQuery is the longest query, in characters.
const MaxQuery = 2000

var (
	queryStart = regexp.MustCompile(`(?i)^(SELECT|WITH)\b`)
	into       = regexp.MustCompile(`(?i)\bINTO\b`)
)

// CheckQuery says why a query cannot be used: it must be one statement that reads.
func CheckQuery(engine, query string) error {
	if len([]rune(query)) > MaxQuery {
		return fmt.Errorf("the query is longer than %d characters", MaxQuery)
	}
	q, err := clean(query)
	if err != nil {
		return err
	}
	if !queryStart.MatchString(q) {
		return errors.New("the query must start with SELECT or WITH")
	}
	open, err := unquoted(engine, q)
	if err != nil {
		return err
	}
	switch {
	case strings.Contains(open, ";"):
		return errors.New("the query must be one statement, without a ; inside")
	case strings.Contains(open, "--"), strings.Contains(open, "/*"),
		engine != Postgres && strings.Contains(open, "#"):
		return errors.New("the query must not hold a comment")
	case strings.Contains(open, "$"):
		return errors.New("the query must not hold $")
	case into.MatchString(open):
		return errors.New("the query must not use INTO, which writes")
	}
	return nil
}

// clean puts the query on one line and takes off its closing semicolon. Backslashes and
// control characters are refused: client programs take them for their own commands.
func clean(query string) (string, error) {
	q := strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(query))
	q = strings.TrimSpace(strings.TrimSuffix(q, ";"))
	for _, r := range q {
		if r == '\\' {
			return "", errors.New(`the query must not hold a backslash (\)`)
		}
		if r < 0x20 || r == 0x7f {
			return "", errors.New("the query holds a character that cannot be typed")
		}
	}
	return q, nil
}

// unquoted is the query with the insides of its quoted parts taken out.
func unquoted(engine, q string) (string, error) {
	marks := `'"`
	if engine != Postgres {
		marks += "`"
	}
	var b strings.Builder
	for i := 0; i < len(q); i++ {
		b.WriteByte(q[i])
		if strings.IndexByte(marks, q[i]) < 0 {
			continue
		}
		end := strings.IndexByte(q[i+1:], q[i])
		if end < 0 {
			return "", errors.New("the query has a quote that is not closed")
		}
		i += end + 1
		b.WriteByte(q[i])
	}
	return b.String(), nil
}
