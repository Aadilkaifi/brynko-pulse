// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package traffic

import (
	"strconv"
	"strings"
)

// Row is one request of the log.
type Row struct {
	At     int64 // seconds since 1970, UTC
	Status int
	Method string
	Path   string // without the query, not yet shortened to a page
	Took   float64
	Timed  bool // Took is known, in ms
}

// Outcome is what a line turned out to be.
type Outcome int

// Outcomes of Parser.Line.
const (
	Skipped Outcome = iota // empty, or a comment: not counted
	Unknown                // read, but without a time or a result code
	Understood
)

// Parser reads the lines of one log. It is not safe for use by several goroutines.
type Parser struct {
	f       Format
	columns []string // w3c: the names in force
	w3c     w3cIndex
	fields  []string // reused for every line

	// Zone is the server's offset from UTC in seconds, for times written without one.
	Zone int
}

// NewParser returns a parser for the description, which Validate has checked.
func NewParser(f Format) *Parser {
	p := &Parser{f: f}
	p.setColumns(f.Columns)
	return p
}

const fieldsLine = "#Fields: "

// Line reads one line, given without its newline.
func (p *Parser) Line(line string) (Row, Outcome) {
	if p.f.Kind == kindW3C && strings.HasPrefix(line, "#") {
		if names, ok := strings.CutPrefix(line, fieldsLine); ok {
			p.setColumns(strings.Split(strings.TrimRight(names, "\r "), " "))
		}
		return Row{}, Skipped
	}
	if strings.Trim(line, "\r \t") == "" {
		return Row{}, Skipped
	}
	row, ok := p.parse(strings.TrimRight(line, "\r"))
	if !ok {
		return Row{}, Unknown
	}
	return row, Understood
}

// Columns are the w3c column names in force: the description's, or the last "#Fields: " line's.
func (p *Parser) Columns() []string { return p.columns }

// values are the texts of one line, before they are understood.
type values struct {
	time, status, method, path, took string
	hasTook                          bool
}

func (p *Parser) parse(line string) (Row, bool) {
	var v values
	as, unit, zone := "clf", "s", int64(p.Zone)
	switch p.f.Kind {
	case kindJSON:
		as = "iso"
		v = read(p.f, func(f *Field) (string, bool) {
			if f == nil {
				return "", false
			}
			return jsonValue(line, f.Key)
		})
	case kindW3C:
		var ok bool
		if v, ok = p.w3cValues(line); !ok {
			return Row{}, false
		}
		as, unit, zone = "iso", "ms", 0 // always UTC
	default:
		p.fields = cut(p.fields[:0], line, p.f.Sep)
		base := 0
		if p.f.Base == "bracket" {
			if base = bracketAt(line); base < 0 {
				return Row{}, false
			}
		}
		v = read(p.f, func(f *Field) (string, bool) { return pick(p.fields, f, base) })
	}
	if p.f.Time != nil && p.f.Time.As != "" {
		as = p.f.Time.As
	}
	if p.f.Took != nil && p.f.Took.Unit != "" {
		unit = p.f.Took.Unit
	}

	at, ok := epoch(v.time, as, zone)
	if !ok || !isStatus(v.status) {
		return Row{}, false
	}
	row := Row{At: at, Status: int(v.status[0]-'0')*100 + int(v.status[1]-'0')*10 + int(v.status[2]-'0'),
		Path: barePath(v.path)}
	if isMethod(v.method) {
		row.Method = v.method
	}
	// 101 is a web socket: open for as long as it is used, which is not a response time.
	if v.hasTook && row.Status != 101 {
		if n, ok := leadingNumber(v.took); ok {
			row.Took, row.Timed = toMS(n, unit), true
		}
	}
	return row, true
}

// read takes the texts a description names, with get giving one field.
func read(f Format, get func(*Field) (string, bool)) values {
	var v values
	v.time, _ = get(f.Time)
	v.status, _ = get(f.Status)
	if f.Request != nil {
		// The method and the path; a request of one word (a broken one) has no path.
		req, _ := get(f.Request)
		if method, rest, two := strings.Cut(req, " "); two {
			v.method = method
			v.path, _, _ = strings.Cut(rest, " ")
		}
	} else {
		v.method, _ = get(f.Method)
		v.path, _ = get(f.Path)
	}
	if f.Took != nil {
		v.took, v.hasTook = get(f.Took)
	}
	return v
}

// cut splits a line into its fields. With a space, "quoted" and [bracketed] fields count as
// one and lose their marks; with another separator the line is simply cut there.
func cut(out []string, line, sep string) []string {
	if sep != "" && sep != " " {
		for {
			field, rest, more := strings.Cut(line, sep)
			out = append(out, strings.Trim(field, " "))
			if !more {
				return out
			}
			line = rest
		}
	}
	for i, n := 0, len(line); i < n; {
		switch line[i] {
		case ' ':
			i++
			continue
		case '"':
			j := quoteEnd(line, i+1)
			out = append(out, line[i+1:min(j, n)])
			i = j + 1
		case '[':
			j := strings.IndexByte(line[i:], ']')
			if j < 0 {
				j = n
			} else {
				j += i
			}
			out = append(out, line[i+1:j])
			i = j + 1
		default:
			j, quoted := i, false
			for j < n && (quoted || line[j] != ' ') {
				if line[j] == '"' {
					quoted = !quoted
				}
				j++
			}
			out = append(out, line[i:j])
			i = j
			continue
		}
		for i < n && line[i] != ' ' { // anything glued on after the closing mark is dropped
			i++
		}
	}
	return out
}

// quoteEnd is the place of the quote that ends a string starting at i. A backslash protects
// the character after it. Without an end it is the line's length or one more.
func quoteEnd(line string, i int) int {
	for i < len(line) && line[i] != '"' {
		if line[i] == '\\' {
			i++
		}
		i++
	}
	return i
}

// bracketAt counts the words before the first one that starts with [, or gives -1. It lets
// a description count from there when the start of the line varies, as syslog's does.
func bracketAt(line string) int {
	at := 0
	for i, n := 0, len(line); i < n; {
		if line[i] == ' ' {
			i++
			continue
		}
		if line[i] == '[' {
			return at
		}
		for i < n && line[i] != ' ' {
			i++
		}
		at++
	}
	return -1
}

func pick(fields []string, f *Field, base int) (string, bool) {
	if f == nil || f.At == nil {
		return "", false
	}
	i := base + *f.At
	if *f.At < 0 {
		i = len(fields) + *f.At
	}
	if i < 0 || i >= len(fields) {
		return "", false
	}
	v, ok := strings.CutPrefix(fields[i], f.Prefix)
	if !ok {
		return "", false
	}
	if f.Split == "" {
		return v, true
	}
	parts := strings.Split(v, f.Split)
	part := f.Part
	if part < 0 {
		part += len(parts)
	}
	if part < 0 || part >= len(parts) {
		return "", false
	}
	return parts[part], true
}

// jsonValue is the text after the first "key": in the line. It is read as text, not parsed:
// the same simple rule works in every language that reads these logs.
func jsonValue(line, key string) (string, bool) {
	name := `"` + key + `"`
	for from := 0; ; {
		i := strings.Index(line[from:], name)
		if i < 0 {
			return "", false
		}
		from += i + 1
		rest := strings.TrimLeft(line[from-1+len(name):], " \t")
		rest, ok := strings.CutPrefix(rest, ":")
		if !ok {
			continue // the name as a value, or part of one
		}
		rest = strings.TrimLeft(rest, " \t")
		if strings.HasPrefix(rest, `"`) {
			end := min(quoteEnd(rest, 1), len(rest))
			return strings.ReplaceAll(rest[1:end], `\/`, "/"), true
		}
		if end := strings.IndexAny(rest, ",}] \t"); end >= 0 {
			rest = rest[:end]
		}
		return rest, true
	}
}

// w3cIndex is where the columns used here are, or -1.
type w3cIndex struct{ date, time, method, path, status, took int }

func (p *Parser) setColumns(names []string) {
	p.columns = names
	at := func(name string) int {
		for i := len(names) - 1; i >= 0; i-- {
			if names[i] == name {
				return i
			}
		}
		return -1
	}
	p.w3c = w3cIndex{date: at("date"), time: at("time"), method: at("cs-method"), path: at("cs-uri-stem"),
		status: at("sc-status"), took: at("time-taken")}
}

func (p *Parser) w3cValues(line string) (values, bool) {
	p.fields = cutSpaces(p.fields[:0], line)
	if len(p.fields) != len(p.columns) {
		return values{}, false
	}
	get := func(i int) string {
		if i < 0 {
			return ""
		}
		return p.fields[i]
	}
	return values{time: get(p.w3c.date) + "T" + get(p.w3c.time) + "Z", status: get(p.w3c.status),
		method: get(p.w3c.method), path: get(p.w3c.path), took: get(p.w3c.took), hasTook: p.w3c.took >= 0}, true
}

func cutSpaces(out []string, line string) []string {
	for {
		field, rest, more := strings.Cut(line, " ")
		out = append(out, field)
		if !more {
			return out
		}
		line = rest
	}
}

func isStatus(s string) bool {
	return len(s) == 3 && s[0] >= '1' && s[0] <= '5' && digit(s[1]) && digit(s[2])
}

func isMethod(s string) bool {
	if len(s) < 1 || len(s) > 10 {
		return false
	}
	for i := range len(s) {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

// leadingNumber is the number a text starts with, such as 0.42 in "0.42, 0.10". "-" has none.
func leadingNumber(s string) (float64, bool) {
	i := digits(s, 0)
	if i == 0 {
		return 0, false
	}
	if i < len(s) && s[i] == '.' {
		if j := digits(s, i+1); j > i+1 {
			i = j
		}
	}
	n, err := strconv.ParseFloat(s[:i], 64)
	return n, err == nil
}

// digits is the first place from i on that is not a digit.
func digits(s string, i int) int {
	for i < len(s) && digit(s[i]) {
		i++
	}
	return i
}

// toMS divides whole units and never multiplies by a fraction, so every program that
// follows these rules lands on the same side of a bucket's edge.
func toMS(v float64, unit string) float64 {
	switch unit {
	case "ms":
		return v
	case "us":
		return v / 1000
	case "ns":
		return v / 1000000
	}
	return v * 1000
}
