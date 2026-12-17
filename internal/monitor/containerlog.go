// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// dockerTime is how Docker writes the time before each log line. Always the same length,
	// so two of them compare as text.
	dockerTime = "2006-01-02T15:04:05.000000000Z"

	containerAlive  = 10 * time.Second // how often a quiet stream is reported as still open
	containerRetry  = 10 * time.Second // the longest wait between two tries
	containerSteady = 30 * time.Second // open this long, the next try is soon again
)

// containerLog is a place in a container's log, kept while the container stops, starts or
// is replaced by a new one with the same name.
type containerLog struct {
	name string
	last string // the time of the newest line read
}

// errContainerStopped is how a log stream ends when its container stops.
var errContainerStopped = errors.New("not running")

// errNoContainer is a container that is not there.
var errNoContainer = errors.New("does not exist")

// follow reads the log until ctx ends, from the moment it is first called. onState hears
// nil while the log is open, and otherwise why it is not.
func (l *containerLog) follow(ctx context.Context, client *http.Client, onLine func(string), onState func(error)) {
	if l.last == "" {
		l.last = time.Now().UTC().Format(dockerTime)
	}
	wait := time.Second
	for {
		opened := time.Now()
		err := l.stream(ctx, client, onLine, func() { onState(nil) })
		if ctx.Err() != nil {
			return
		}
		onState(err)
		if time.Since(opened) > containerSteady {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, containerRetry)
	}
}

func (l *containerLog) get(ctx context.Context, client *http.Client, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+urlPathEscape(l.name)+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Docker. To let pulse use it, run: sudo pulse install --docker (%w)", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp, nil
	case http.StatusNotFound:
		err = fmt.Errorf("container %s %w", l.name, errNoContainer)
	default:
		err = fmt.Errorf("the log of container %s cannot be read: %w", l.name, errStatus(resp.Status))
	}
	resp.Body.Close()
	return nil, err
}

// inspect says whether the container has a terminal, which changes how its log is sent.
// A container that does not run is an error.
func (l *containerLog) inspect(ctx context.Context, client *http.Client) (tty bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := l.get(ctx, client, "/json")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var info struct {
		Config struct{ Tty bool }
		State  struct{ Running bool }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&info); err != nil {
		return false, fmt.Errorf("read Docker answer: %w", err)
	}
	if !info.State.Running {
		return false, fmt.Errorf("container %s is %w", l.name, errContainerStopped)
	}
	return info.Config.Tty, nil
}

// stream reads the log from the last known line until the container stops.
func (l *containerLog) stream(ctx context.Context, client *http.Client, onLine func(string), alive func()) error {
	tty, err := l.inspect(ctx, client)
	if err != nil {
		return err
	}
	from := l.last
	since, err := time.Parse(dockerTime, from)
	if err != nil {
		return err
	}
	resp, err := l.get(ctx, client, fmt.Sprintf("/logs?follow=1&stdout=1&stderr=1&timestamps=1&since=%d.%09d",
		since.Unix(), since.Nanosecond()))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	done := make(chan struct{})
	var reporting sync.WaitGroup
	reporting.Add(1)
	go func() {
		defer reporting.Done()
		t := time.NewTicker(containerAlive)
		defer t.Stop()
		for {
			alive()
			select {
			case <-done:
				return
			case <-t.C:
			}
		}
	}()
	defer func() { close(done); reporting.Wait() }()

	err = readContainerLog(resp.Body, tty, func(line string) {
		at, text, ok := strings.Cut(line, " ")
		if !ok || len(at) != len(dockerTime) {
			return
		}
		if at <= from { // Docker gives the last line again
			return
		}
		l.last = max(l.last, at)
		onLine(text)
	})
	if err == nil {
		err = fmt.Errorf("container %s is %w", l.name, errContainerStopped)
	}
	return err
}

// readContainerLog gives the lines of a log as Docker sends it: plain for a container with
// a terminal, else in frames that say whether each piece is normal output or errors.
func readContainerLog(r io.Reader, tty bool, onLine func(string)) error {
	in := bufio.NewReaderSize(r, 64<<10)
	buf := make([]byte, 32<<10)
	if tty {
		var lines lineSplitter
		for {
			n, err := in.Read(buf)
			lines.write(buf[:n], onLine)
			if err != nil {
				return ended(err)
			}
		}
	}
	var lines [2]lineSplitter // normal output and errors, each with its own unfinished line
	var head [8]byte
	for {
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return ended(err)
		}
		if head[0] > 2 {
			return errors.New("the container's log came in a form pulse does not know")
		}
		out := &lines[head[0]/2]
		for left := int(binary.BigEndian.Uint32(head[4:])); left > 0; {
			n, err := in.Read(buf[:min(left, len(buf))])
			out.write(buf[:n], onLine)
			left -= n
			if err != nil {
				return ended(err)
			}
		}
	}
}

func ended(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return err
}
