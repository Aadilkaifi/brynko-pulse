// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
	"github.com/Aadilkaifi/brynko-pulse/internal/trends"
)

// Readings is what a check leaves in the history: whether the monitor was well, and its main
// value when it has one. A check that could not run counts against what is watched from the
// outside (a website, a service, a database); of the other types it says nothing.
func Readings(id, typ string, judged rule.Condition, verdict Verdict, v rule.Values) []trends.Reading {
	if verdict.Failed {
		switch typ {
		case "http", "port", "service", "container", "process", "database":
			return []trends.Reading{{ID: id, Type: typ}}
		}
		return nil
	}
	reading := func(id string, name string) trends.Reading {
		r := trends.Reading{ID: id, Type: typ, Well: !verdict.Bad}
		if name == "" {
			return r
		}
		vi, _ := valueInfo(infoOf(typ), name)
		r.Value, r.Unit = name, vi.Unit
		if vi.Kind == "duration" {
			r.Unit = "s"
		}
		if typ == "http" {
			r.Value = "response_ms"
		}
		if n, ok := number(v[name]); ok {
			r.V = &n
		}
		return r
	}
	switch typ {
	case "http":
		return []trends.Reading{reading(id, "latency_ms")}
	case "ssl":
		return []trends.Reading{reading(id, "days_left")}
	case "log":
		return []trends.Reading{reading(id, "matches")}
	case "file":
		if judged.Metric == "size_bytes" {
			return []trends.Reading{reading(id, "size_bytes")}
		}
		return []trends.Reading{reading(id, "age")}
	case "command":
		if _, ok := v["value"]; ok {
			return []trends.Reading{reading(id, "value")}
		}
	case "database":
		return databaseReadings(id, judged.Metric, v, reading)
	}
	return []trends.Reading{reading(id, "")}
}

// DatabaseExtras are the values of a database monitor kept as series of their own, named
// <id>:connections and <id>:replica_delay_s, unless one of them is its main value.
var DatabaseExtras = []string{"connections", "replica_delay_s"}

// databaseReadings has the same main value at every check of a monitor, also when it is not
// there: a history that became another one while replication stood still would lose its past.
func databaseReadings(id, judged string, v rule.Values, reading func(id, name string) trends.Reading) []trends.Reading {
	main := "connections"
	if _, ok := v["value"]; ok || judged == "value" {
		main = "value"
	} else if judged == "replica_delay_s" || judged == "replicating" {
		main = "replica_delay_s"
	}
	out := []trends.Reading{reading(id, main)}
	for _, name := range DatabaseExtras {
		if _, ok := v[name]; ok && name != main {
			out = append(out, reading(id+":"+name, name))
		}
	}
	return out
}

func infoOf(typ string) TypeInfo {
	info, _ := Info(typ)
	return info
}
