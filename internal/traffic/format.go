// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

// Package traffic reads web access logs by one written set of rules: which field is the
// time, the request, the result and the response time, how a path becomes a page, and how
// response times are counted. Other programs read the same logs by the same rules, and the
// sample logs in testdata (with their expected answers) keep them all alike.
//
// Text is handled as bytes, so a page name in any alphabet passes through unchanged.
package traffic

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Version is the version of the rules this package reads by.
const Version = 1

// Format describes where the fields of one log are.
type Format struct {
	V    int    `json:"v"`
	Kind string `json:"kind"` // fields, json or w3c
	// Sep separates the fields (kind fields); empty means a space.
	Sep string `json:"sep,omitempty"`
	// Base is where positions count from: "start", or "bracket" for the first [field].
	Base string `json:"base,omitempty"`
	// Columns are the names in order (kind w3c). A "#Fields: " line in the log replaces them.
	Columns []string `json:"columns,omitempty"`

	Time    *Field `json:"time,omitempty"`
	Request *Field `json:"request,omitempty"` // "GET /x HTTP/1.1"; or Method and Path on their own
	Method  *Field `json:"method,omitempty"`
	Path    *Field `json:"path,omitempty"`
	Status  *Field `json:"status,omitempty"`
	Took    *Field `json:"took,omitempty"`
}

// Field is the place of one value in a line.
type Field struct {
	At  *int   `json:"at,omitempty"`  // counted from 0, or from the end when negative (kind fields)
	Key string `json:"key,omitempty"` // the name (kind json)

	As     string `json:"as,omitempty"`     // the time's form: clf, iso, epoch or epoch_ms
	Unit   string `json:"unit,omitempty"`   // the response time's unit: s, ms, us or ns
	Prefix string `json:"prefix,omitempty"` // must be there, and is cut off
	Split  string `json:"split,omitempty"`  // then the value is cut here
	Part   int    `json:"part,omitempty"`   // and this part is used, from the end when negative
}

const (
	kindFields = "fields"
	kindJSON   = "json"
	kindW3C    = "w3c"
)

var w3cColumn = regexp.MustCompile(`^[A-Za-z0-9_()\-]{1,60}$`)

// Validate says what is wrong with a description, in words for the person who wrote it.
func (f Format) Validate() error {
	if f.V != Version {
		return fmt.Errorf("v must be %d, the version of the log rules this pulse knows", Version)
	}
	if !slices.Contains([]string{kindFields, kindJSON, kindW3C}, f.Kind) {
		return errors.New("kind must be fields, json or w3c")
	}
	if f.Kind != kindFields && (f.Sep != "" || f.Base != "") {
		return fmt.Errorf("sep and base are only for kind fields, not %s", f.Kind)
	}
	if f.Kind == kindW3C {
		return f.validateW3C()
	}
	if len(f.Columns) > 0 {
		return fmt.Errorf("columns is only for kind w3c, not %s", f.Kind)
	}
	if !slices.Contains([]string{"", " ", "\t", "|", ",", ";"}, f.Sep) {
		return errors.New("sep must be a space, a tab, | , or ;")
	}
	if !slices.Contains([]string{"", "start", "bracket"}, f.Base) {
		return errors.New("base must be start or bracket")
	}
	for _, x := range f.named() {
		if x.field == nil {
			continue
		}
		if err := x.field.validate(f.Kind); err != nil {
			return fmt.Errorf("%s: %w", x.name, err)
		}
	}
	if f.Time == nil || f.Status == nil {
		return errors.New("the log needs at least a time and a status (the result code)")
	}
	return nil
}

func (f Format) validateW3C() error {
	for _, x := range f.named() {
		if x.field != nil {
			return fmt.Errorf("%s is not used with kind w3c, where the column names say it", x.name)
		}
	}
	for _, c := range f.Columns {
		if !w3cColumn.MatchString(c) {
			return fmt.Errorf("%q is not a column name", c)
		}
	}
	for _, need := range []string{"date", "time", "sc-status"} {
		if !slices.Contains(f.Columns, need) {
			return fmt.Errorf("columns needs at least date, time and sc-status; %s is missing", need)
		}
	}
	return nil
}

func (f Field) validate(kind string) error {
	switch {
	case kind == kindJSON && f.Key == "":
		return errors.New("key is missing: the field's name in the log")
	case kind == kindJSON && f.At != nil:
		return errors.New("at is only for kind fields; use key")
	case kind == kindFields && f.At == nil:
		return errors.New("at is missing: the field's place, counted from 0")
	case kind == kindFields && f.Key != "":
		return errors.New("key is only for kind json; use at")
	case !slices.Contains([]string{"", "clf", "iso", "epoch", "epoch_ms"}, f.As):
		return errors.New("as must be clf, iso, epoch or epoch_ms")
	case !slices.Contains([]string{"", "s", "ms", "us", "ns"}, f.Unit):
		return errors.New("unit must be s, ms, us or ns")
	}
	return nil
}

type namedField struct {
	name  string
	field *Field
}

func (f Format) named() []namedField {
	return []namedField{{"time", f.Time}, {"request", f.Request}, {"method", f.Method}, {"path", f.Path},
		{"status", f.Status}, {"took", f.Took}}
}

// Timed reports whether the description gives response times.
func (f Format) Timed() bool {
	if f.Kind == kindW3C {
		return slices.Contains(f.Columns, "time-taken")
	}
	return f.Took != nil
}

// Ignored reports whether a path is left out: "/health" is that path only, and
// "/images/*" is everything that starts with "/images/".
func Ignored(path string, patterns []string) bool {
	for _, p := range patterns {
		if start, all := strings.CutSuffix(p, "*"); all && strings.HasPrefix(path, start) || path == p {
			return true
		}
	}
	return false
}
