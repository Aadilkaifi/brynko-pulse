// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "Client.Timeout exceeded while awaiting headers" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func dial(err error) error {
	return &url.Error{Op: "Get", URL: "http://docker/containers/db/json",
		Err: &net.OpError{Op: "dial", Net: "unix", Err: &os.SyscallError{Syscall: "connect", Err: err}}}
}

func TestDockerErrorSaysWhatHappened(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"timeout", &url.Error{Op: "Get", URL: "http://docker/x", Err: timeoutErr{}}, "Docker is not responding (it may be restarting or overloaded)"},
		{"deadline", &url.Error{Op: "Get", URL: "http://docker/x", Err: context.DeadlineExceeded}, "Docker is not responding"},
		{"permission", dial(syscall.EACCES), "pulse is not allowed to use Docker (to allow it, run: sudo pulse install --docker)"},
		{"no socket", dial(syscall.ENOENT), "Docker is not running"},
		{"refused", dial(syscall.ECONNREFUSED), "Docker is not running"},
		{"other", errors.New("boom"), "cannot reach Docker: boom"},
	} {
		got := DockerError(c.err)
		if !strings.HasPrefix(got.Error(), c.want) {
			t.Errorf("%s: got %q, want it to start with %q", c.name, got, c.want)
		}
		if !errors.Is(got, c.err) {
			t.Errorf("%s: the cause is lost", c.name)
		}
		if c.name != "permission" && strings.Contains(got.Error(), "docker group") {
			t.Errorf("%s: blames the docker group: %q", c.name, got)
		}
	}
}

func TestDockerErrorKeepsTheRequestOutOfTheMessage(t *testing.T) {
	got := DockerError(&url.Error{Op: "Get", URL: "http://docker/containers/db/json", Err: timeoutErr{}}).Error()
	if strings.Contains(got, "http://docker") || strings.Contains(got, "Client.Timeout") {
		t.Errorf("raw request details in the message: %q", got)
	}
}
