// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Aadilkaifi/brynko-pulse/internal/rule"
)

// A login that no longer works is pulse's own trouble: it is told, and nothing is restarted for it.
func TestAnErrorOfTheCheckItselfIsBlind(t *testing.T) {
	cond, err := rule.Parse("up == 0")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		err   error
		blind bool
	}{
		{&Blind{errors.New("password authentication failed")}, true},
		{fmt.Errorf("the database does not answer: %w", errors.New("connection refused")), false},
	} {
		v := Judge("database", nil, cond, nil, nil, tc.err)
		if !v.Bad || !v.Failed || v.Blind != tc.blind || v.Detail != "check failed: "+tc.err.Error() {
			t.Errorf("%v: %+v", tc.err, v)
		}
	}
}
