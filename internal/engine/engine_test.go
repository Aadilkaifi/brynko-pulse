// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type step struct {
	at     time.Duration
	bad    bool
	clear  bool
	failed bool      // the check could not run (counts as bad)
	want   EventKind // "" means no event
	state  Status
}

func run(t *testing.T, r Rule, steps []step) {
	t.Helper()
	e := New(nil)
	for i, s := range steps {
		ev := e.Observe("m", r, t0.Add(s.at), Observation{Bad: s.bad || s.failed, Clear: s.clear, Failed: s.failed})
		got := EventKind("")
		if ev != nil {
			got = ev.Kind
		}
		if got != s.want {
			t.Fatalf("step %d (t=%v): event %q, want %q", i, s.at, got, s.want)
		}
		if st := e.Snapshot()["m"].Status; st != s.state {
			t.Fatalf("step %d (t=%v): state %q, want %q", i, s.at, st, s.state)
		}
	}
}

func TestShortBlipNeverAlerts(t *testing.T) {
	run(t, Rule{For: time.Minute, Cooldown: time.Hour}, []step{
		{at: 0, bad: true, state: Pending},
		{at: 30 * time.Second, bad: true, state: Pending},
		{at: 45 * time.Second, bad: false, state: OK},
		{at: 60 * time.Second, bad: true, state: Pending},
	})
}

func TestFiresAfterForAndResolves(t *testing.T) {
	run(t, Rule{For: time.Minute, Cooldown: time.Hour}, []step{
		{at: 0, bad: true, state: Pending},
		{at: 60 * time.Second, bad: true, want: EventFiring, state: Firing},
		{at: 90 * time.Second, bad: true, state: Firing},
		{at: 2 * time.Minute, bad: false, want: EventResolved, state: OK},
	})
}

func TestNoForFiresImmediately(t *testing.T) {
	run(t, Rule{Cooldown: time.Hour}, []step{
		{at: 0, bad: true, want: EventFiring, state: Firing},
	})
}

// A check that cannot run alerts only when pulse still cannot check FailedFor after the first
// failure, with at least two checks: a Docker restart passes quietly.
func TestACheckThatCannotRunWaitsBeforeAlerting(t *testing.T) {
	r := Rule{Cooldown: time.Hour}
	run(t, r, []step{
		{at: 0, failed: true, state: Pending},
		{at: 30 * time.Second, state: OK},
	})
	run(t, r, []step{
		{at: 0, failed: true, state: Pending},
		{at: 30 * time.Second, failed: true, want: EventFiring, state: Firing},
		{at: time.Minute, want: EventResolved, state: OK},
	})
	// Checked every 10 seconds: the failures must last 30 seconds, not just come twice.
	run(t, r, []step{
		{at: 0, failed: true, state: Pending},
		{at: 10 * time.Second, failed: true, state: Pending},
		{at: 20 * time.Second, failed: true, state: Pending},
		{at: 30 * time.Second, failed: true, want: EventFiring, state: Firing},
	})
	// A check run right away by an event does not count as the second one either.
	run(t, r, []step{
		{at: 0, failed: true, state: Pending},
		{at: 250 * time.Millisecond, failed: true, state: Pending},
		{at: 30 * time.Second, state: OK},
	})
}

func TestARealProblemIsNotHeldBack(t *testing.T) {
	run(t, Rule{Cooldown: time.Hour}, []step{
		{at: 0, bad: true, want: EventFiring, state: Firing},
	})
	// Readings showed the problem for the whole of for: a check that cannot run at that
	// moment does not hold the alert back.
	run(t, Rule{For: time.Minute, Cooldown: time.Hour}, []step{
		{at: 0, bad: true, state: Pending},
		{at: time.Minute, failed: true, want: EventFiring, state: Firing},
	})
}

func TestForStillAppliesToChecksThatCannotRun(t *testing.T) {
	run(t, Rule{For: 2 * time.Minute, Cooldown: time.Hour}, []step{
		{at: 0, failed: true, state: Pending},
		{at: 30 * time.Second, failed: true, state: Pending},
		{at: 2 * time.Minute, failed: true, want: EventFiring, state: Firing},
	})
}

func TestEventsSayWhenTheCheckCouldNotRun(t *testing.T) {
	e := New(nil)
	r := Rule{Cooldown: time.Hour}
	fail := Observation{Bad: true, Failed: true, Detail: "check failed: Docker did not answer in time"}
	if ev := e.Observe("m", r, t0, fail); ev != nil {
		t.Fatalf("first failure alerted: %+v", ev)
	}
	if ev := e.Observe("m", r, t0.Add(30*time.Second), fail); ev == nil || !ev.CheckFailed || !ev.Since.Equal(t0) {
		t.Fatalf("second failure = %+v, want a firing event that could not check, since the first", ev)
	}
	if ev := e.Remind("m", t0.Add(40*time.Second)); ev == nil || !ev.CheckFailed {
		t.Fatalf("reminder = %+v", ev)
	}
	// The check runs again and finds the container stopped: people hear at once, cooldown or not.
	if ev := e.Observe("m", r, t0.Add(time.Minute), Observation{Bad: true, Detail: "Not running"}); ev == nil ||
		ev.Kind != EventFiring || ev.CheckFailed || ev.Detail != "Not running" {
		t.Fatalf("real problem after cannot check = %+v", ev)
	}
	if ev := e.Observe("m", r, t0.Add(90*time.Second), Observation{Bad: true}); ev != nil {
		t.Fatalf("the cooldown applies again after that: %+v", ev)
	}
	if ev := e.Observe("m", r, t0.Add(3*time.Minute), Observation{Detail: "Running"}); ev == nil || ev.CheckFailed {
		t.Fatalf("resolved after a real problem = %+v, want CheckFailed false", ev)
	}

	e.Observe("n", r, t0, fail)
	e.Observe("n", r, t0.Add(30*time.Second), fail)
	if ev := e.Observe("n", r, t0.Add(time.Minute), Observation{Detail: "Running"}); ev == nil ||
		ev.Kind != EventResolved || !ev.CheckFailed {
		t.Fatalf("resolved after only failed checks = %+v, want CheckFailed", ev)
	}
}

// After a restart (a reboot, often with a slow Docker) the count starts again, so a
// failure saved long before cannot make the first check alert.
func TestARestartStartsTheCountAgain(t *testing.T) {
	e := New(nil)
	r := Rule{Cooldown: time.Hour}
	fail := Observation{Bad: true, Failed: true}
	e.Observe("m", r, t0, fail)
	again := New(e.Snapshot())
	if ev := again.Observe("m", r, t0.Add(10*time.Minute), fail); ev != nil {
		t.Fatalf("alerted on the first check after a restart: %+v", ev)
	}
	if ev := again.Observe("m", r, t0.Add(10*time.Minute+30*time.Second), fail); ev == nil {
		t.Fatal("no alert once it still cannot check 30 s later")
	}
}

func TestSettledSaysWhenItStillCannotCheck(t *testing.T) {
	e := New(nil)
	r := Rule{Cooldown: time.Hour, FlapChanges: 2, FlapWindow: 10 * time.Minute}
	fail := Observation{Bad: true, Failed: true}
	at := t0
	for range 2 { // fire and resolve: the second change marks it flapping
		e.Observe("m", r, at, fail)
		e.Observe("m", r, at.Add(30*time.Second), fail)
		e.Observe("m", r, at.Add(time.Minute), Observation{})
		at = at.Add(2 * time.Minute)
	}
	e.Observe("m", r, at, fail)
	e.Observe("m", r, at.Add(30*time.Second), fail)
	ev := e.Observe("m", r, at.Add(10*time.Minute), fail)
	if ev == nil || ev.Kind != EventSettled || !strings.Contains(ev.Detail, "It still cannot be checked.") {
		t.Fatalf("settled = %+v", ev)
	}
}

func TestCooldownRepeats(t *testing.T) {
	run(t, Rule{Cooldown: 10 * time.Minute}, []step{
		{at: 0, bad: true, want: EventFiring, state: Firing},
		{at: 5 * time.Minute, bad: true, state: Firing},
		{at: 10 * time.Minute, bad: true, want: EventRepeat, state: Firing},
		{at: 15 * time.Minute, bad: true, state: Firing},
		{at: 20 * time.Minute, bad: true, want: EventRepeat, state: Firing},
	})
}

func TestHysteresisHoldsUntilClear(t *testing.T) {
	// alert > 85, clear < 80: a reading of 82 is neither.
	run(t, Rule{HasClear: true, Cooldown: time.Hour}, []step{
		{at: 0, bad: true, want: EventFiring, state: Firing},
		{at: time.Minute, bad: false, clear: false, state: Firing},
		{at: 2 * time.Minute, bad: true, state: Firing},
		{at: 3 * time.Minute, bad: false, clear: true, want: EventResolved, state: OK},
	})
}

func TestAChangedRuleIsJudgedByTheNewOne(t *testing.T) {
	// alert > 85, clear < 80, failing at 87; the alert limit is raised to 98 (clear_when left at 80).
	// 87 is not a problem under the new rule: it recovers now, not when it drops below 80.
	e := New(nil)
	old := Rule{HasClear: true, Cooldown: time.Hour, Key: "used_percent > 85 | used_percent < 80"}
	if ev := e.Observe("m", old, t0, Observation{Bad: true}); ev == nil || ev.Kind != EventFiring {
		t.Fatalf("first: %+v", ev)
	}
	if ev := e.Observe("m", old, t0.Add(time.Minute), Observation{}); ev != nil {
		t.Fatalf("same rule, between the limits: held, got %+v", ev)
	}
	raised := Rule{HasClear: true, Cooldown: time.Hour, Key: "used_percent > 98 | used_percent < 80"}
	ev := e.Observe("m", raised, t0.Add(2*time.Minute), Observation{})
	if ev == nil || ev.Kind != EventResolved {
		t.Fatalf("changed rule, not bad under it: want resolved, got %+v", ev)
	}
	if st := e.Snapshot()["m"]; st.Status != OK || st.Rule != "" {
		t.Fatalf("state after: %+v", st)
	}
}

func TestAChangedRuleThatStillFailsKeepsFailing(t *testing.T) {
	e := New(nil)
	r := Rule{HasClear: true, Cooldown: time.Hour, Key: "a > 85 | a < 80"}
	e.Observe("m", r, t0, Observation{Bad: true})
	r2 := Rule{HasClear: true, Cooldown: time.Hour, Key: "a > 90 | a < 80"}
	if ev := e.Observe("m", r2, t0.Add(time.Minute), Observation{Bad: true}); ev != nil {
		t.Fatalf("still bad: no new alert inside the cooldown, got %+v", ev)
	}
	if ev := e.Observe("m", r2, t0.Add(2*time.Minute), Observation{}); ev != nil {
		t.Fatalf("the new rule is now the one it fails under: held between its limits, got %+v", ev)
	}
}

func TestStateFromAnOlderPulseKeepsItsHysteresis(t *testing.T) {
	e := New(map[string]State{"m": {Status: Firing, ProblemSince: t0, LastNotified: t0}})
	r := Rule{HasClear: true, Cooldown: time.Hour, Key: "a > 98 | a < 80"}
	if ev := e.Observe("m", r, t0.Add(time.Minute), Observation{}); ev != nil {
		t.Fatalf("no rule recorded: judged by the current one, held, got %+v", ev)
	}
}

func TestResolvedDurationAndSince(t *testing.T) {
	e := New(nil)
	r := Rule{For: time.Minute, Cooldown: time.Hour}
	e.Observe("m", r, t0, Observation{Bad: true})
	e.Observe("m", r, t0.Add(time.Minute), Observation{Bad: true})
	ev := e.Observe("m", r, t0.Add(14*time.Minute), Observation{})
	if ev == nil || ev.Kind != EventResolved || ev.Duration != 14*time.Minute || !ev.Since.Equal(t0) {
		t.Fatalf("resolved event = %+v", ev)
	}
}

func TestRestartKeepsFiringWithoutResending(t *testing.T) {
	e := New(map[string]State{"m": {Status: Firing, ProblemSince: t0, LastNotified: t0}})
	if ev := e.Observe("m", Rule{Cooldown: time.Hour}, t0.Add(time.Minute), Observation{Bad: true}); ev != nil {
		t.Fatalf("restart re-sent %+v", ev)
	}
}

func TestRetain(t *testing.T) {
	e := New(map[string]State{"a": {Status: OK}, "b": {Status: OK}})
	e.Retain(map[string]bool{"a": true})
	if _, ok := e.Snapshot()["b"]; ok {
		t.Fatal("b should be dropped")
	}
}

func TestRemind(t *testing.T) {
	e := New(nil)
	now := time.Now()
	r := Rule{Cooldown: time.Hour}
	if e.Remind("m", now) != nil {
		t.Fatal("unknown monitor must not remind")
	}
	e.Observe("m", r, now, Observation{Bad: true, Detail: "down"})
	ev := e.Remind("m", now.Add(time.Minute))
	if ev == nil || ev.Kind != EventFiring || ev.Detail != "down" || !ev.Since.Equal(now) {
		t.Fatalf("Remind = %+v", ev)
	}
	if e.Observe("m", r, now.Add(2*time.Minute), Observation{Bad: true}) != nil {
		t.Fatal("a reminder restarts the cooldown")
	}
	e.Observe("m", r, now.Add(3*time.Minute), Observation{})
	if e.Remind("m", now.Add(4*time.Minute)) != nil {
		t.Fatal("a recovered monitor must not remind")
	}
}

func TestFlapping(t *testing.T) {
	e := New(nil)
	r := Rule{Cooldown: time.Hour, FlapChanges: 4, FlapWindow: 10 * time.Minute}
	now := time.Now()
	var kinds []EventKind
	step := func(bad bool) {
		now = now.Add(30 * time.Second)
		if ev := e.Observe("m", r, now, Observation{Bad: bad, Detail: "d"}); ev != nil {
			kinds = append(kinds, ev.Kind)
		}
	}
	for i := 0; i < 6; i++ { // firing, resolved, firing, resolved, then flapping, then quiet
		step(i%2 == 0)
	}
	want := []EventKind{EventFiring, EventResolved, EventFiring, EventFlapping}
	if len(kinds) != len(want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds = %v, want %v", kinds, want)
		}
	}
	// Still failing and quiet for half the window: one settled event, then normal repeats.
	kinds = nil
	for i := 0; i < 12; i++ {
		step(true)
	}
	if len(kinds) != 1 || kinds[0] != EventSettled {
		t.Fatalf("after settling: %v", kinds)
	}
	if st := e.Snapshot()["m"]; st.Status != Firing || st.Flapping {
		t.Fatalf("state after settling: %+v", st)
	}
}

func TestFlappingOff(t *testing.T) {
	e := New(nil)
	r := Rule{Cooldown: time.Hour}
	now := time.Now()
	n := 0
	for i := 0; i < 20; i++ {
		now = now.Add(time.Second)
		if e.Observe("m", r, now, Observation{Bad: i%2 == 0}) != nil {
			n++
		}
	}
	if n != 20 {
		t.Fatalf("with flapping off every change is sent, got %d of 20", n)
	}
}
