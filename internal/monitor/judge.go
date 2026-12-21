// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"errors"
	"slices"

	"github.com/Aadilkaifi/brynko-pulse/internal/alert"
	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
)

// NotJudged is returned beside a check's values when some of them say nothing yet, such
// as the share of errors among three requests. A condition on one of them is not met.
type NotJudged struct {
	Metrics []string
	Why     string
}

func (e *NotJudged) Error() string { return "not judged: " + e.Why }

// Blind is an error of the check itself: pulse's own login, right or tool is missing, which
// says nothing about what is watched. People hear of it; nothing is restarted because of it.
type Blind struct{ Err error }

func (e *Blind) Error() string { return e.Err.Error() }
func (e *Blind) Unwrap() error { return e.Err }

// Problem is an answer that is itself the trouble, such as a missing file or container:
// a real problem, judged at once, never "could not check".
type Problem struct{ Err error }

func (e *Problem) Error() string { return e.Err.Error() }
func (e *Problem) Unwrap() error { return e.Err }

// Explainer is implemented by checkers that can add to an alert what a value alone does
// not say, such as which pages had the errors. It is asked right after a check.
type Explainer interface {
	Explain(metric string) string
}

// Tester is implemented by checkers that follow something while pulse runs, and can still
// say at once whether that will work.
type Tester interface {
	Test(ctx context.Context) error
}

// Verdict is what one check means for its monitor.
type Verdict struct {
	Bad    bool   // the alert condition is met, or the check could not run
	Failed bool   // the check could not run
	Blind  bool   // it could not run for a reason of pulse's own
	Clear  bool   // the clear condition, when there is one, is met
	Detail string // in words, for alerts and lists
}

// Judge compares what a check answered (never ErrNotReady) with the monitor's conditions.
func Judge(typ string, chk Checker, alertC rule.Condition, clearC *rule.Condition, v rule.Values, err error) Verdict {
	var open *NotJudged
	var problem *Problem
	if errors.As(err, &problem) {
		return Verdict{Bad: true, Detail: problem.Error()}
	}
	if err != nil && !errors.As(err, &open) {
		var blind *Blind
		return Verdict{Bad: true, Failed: true, Blind: errors.As(err, &blind), Detail: alert.CheckFailedPrefix + err.Error()}
	}
	if open != nil && slices.Contains(open.Metrics, alertC.Metric) {
		return Verdict{Clear: true, Detail: "Not judged: " + open.Why}
	}
	bad, err := alertC.Eval(v)
	if err != nil {
		return Verdict{Bad: true, Failed: true, Detail: err.Error()}
	}
	out := Verdict{Bad: bad, Detail: Describe(typ, alertC, v)}
	if e, ok := chk.(Explainer); ok && bad {
		if why := e.Explain(alertC.Metric); why != "" {
			out.Detail += " (" + why + ")"
		}
	}
	if clearC != nil {
		if open != nil && slices.Contains(open.Metrics, clearC.Metric) {
			out.Clear = !bad
		} else {
			ok, cerr := clearC.Eval(v)
			out.Clear = cerr == nil && ok
		}
	}
	return out
}
