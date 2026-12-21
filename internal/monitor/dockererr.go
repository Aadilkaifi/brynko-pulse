// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
)

// dockerError is a failed request to the Docker engine, worded by its cause. The
// message leaves out the request itself; the cause stays reachable for logs.
type dockerError struct {
	msg string
	err error
}

func (e *dockerError) Error() string { return e.msg }
func (e *dockerError) Unwrap() error { return e.err }

// DockerError words a request to the Docker engine that got no answer, by its cause:
// too slow, not allowed, or nothing listening. A slow engine is not a missing right,
// so only a refused connection points to the install command.
func DockerError(err error) error {
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &ne) && ne.Timeout():
		return &dockerError{"Docker did not answer in time; it may be restarting or busy", err}
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return &dockerError{"pulse is not allowed to use Docker. To allow it, run: sudo pulse install --docker", err}
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return &dockerError{"Docker is not running (nothing answers at " + DockerSocket + ")", err}
	}
	return &dockerError{"cannot reach Docker: " + err.Error(), err}
}
