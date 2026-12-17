// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/trends"
)

const (
	maxContainers    = 60 // more than this are not recorded over time
	containerReaders = 6  // how many are asked at the same time
	containersWithin = 20 * time.Second
)

// ContainerStats reads what the running containers use, for the history. It needs the same
// access to Docker as container monitors; without it, it reads nothing.
type ContainerStats struct {
	client *http.Client
	log    *slog.Logger
	before map[string]cpuTicks // by container ID, from the last look
	failed bool                // said in the log already
}

type cpuTicks struct{ container, machine uint64 }

// NewContainerStats returns a reader, or nil where pulse does not read containers.
func NewContainerStats(log *slog.Logger) *ContainerStats {
	if runtime.GOOS == "windows" {
		return nil
	}
	return &ContainerStats{client: DockerClient(0), log: log, before: map[string]cpuTicks{}}
}

// Read asks for every running container at once. CPU is measured since the last look, so the
// first one has none.
func (s *ContainerStats) Read(ctx context.Context) []trends.ContainerUse {
	if s == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, containersWithin)
	defer cancel()
	list, err := runningContainers(ctx, s.client)
	if err != nil {
		if !s.failed && ctx.Err() == nil && !errors.Is(err, fs.ErrNotExist) {
			s.log.Info("containers are not recorded over time", "reason", err.Error())
			s.failed = true
		}
		return nil
	}
	s.failed = false
	slices.SortFunc(list, func(a, b containerRef) int { return strings.Compare(a.Name, b.Name) })
	list = list[:min(len(list), maxContainers)]

	uses := make([]*trends.ContainerUse, len(list))
	ticks := make([]cpuTicks, len(list))
	var wg sync.WaitGroup
	turn := make(chan struct{}, containerReaders)
	for i, c := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			turn <- struct{}{}
			defer func() { <-turn }()
			use, now, err := s.one(ctx, c)
			if err != nil { // it stopped just now, or Docker was too slow; the next look may do better
				s.log.Debug("container not read", "container", c.Name, "error", err.Error())
				return
			}
			uses[i], ticks[i] = &use, now
		}()
	}
	wg.Wait()

	next := make(map[string]cpuTicks, len(list))
	var out []trends.ContainerUse
	for i, c := range list {
		if uses[i] == nil {
			continue
		}
		next[c.ID] = ticks[i]
		out = append(out, *uses[i])
	}
	s.before = next
	return out
}

func (s *ContainerStats) one(ctx context.Context, c containerRef) (trends.ContainerUse, cpuTicks, error) {
	var st struct {
		CPU struct {
			Usage struct {
				Total uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
			System uint64 `json:"system_cpu_usage"`
		} `json:"cpu_stats"`
		Memory struct {
			Usage uint64            `json:"usage"`
			Limit uint64            `json:"limit"`
			Stats map[string]uint64 `json:"stats"`
		} `json:"memory_stats"`
	}
	use := trends.ContainerUse{Name: c.Name}
	if err := dockerJSON(ctx, s.client, "/containers/"+urlPathEscape(c.ID)+"/stats?stream=false&one-shot=true", &st); err != nil {
		return use, cpuTicks{}, err
	}
	var info struct{ RestartCount int }
	if err := dockerJSON(ctx, s.client, "/containers/"+urlPathEscape(c.ID)+"/json", &info); err != nil {
		return use, cpuTicks{}, err
	}
	use.Restarts = info.RestartCount

	// The file cache is given back when memory runs short, so it does not count. cgroup v2
	// and v1 name it differently.
	cache, ok := st.Memory.Stats["inactive_file"]
	if v1, has := st.Memory.Stats["total_inactive_file"]; has || !ok {
		cache = v1
	}
	use.MemBytes = st.Memory.Usage - min(cache, st.Memory.Usage)
	if st.Memory.Limit > 0 {
		use.MemPct = min(100, percent(use.MemBytes, st.Memory.Limit))
	}
	now := cpuTicks{st.CPU.Usage.Total, st.CPU.System}
	if was, ok := s.before[c.ID]; ok && now.machine > was.machine && now.container >= was.container {
		pct := min(100, percent(now.container-was.container, now.machine-was.machine))
		use.CPU = &pct
	}
	return use, now, nil
}

type containerRef struct{ ID, Name string }

func runningContainers(ctx context.Context, client *http.Client) ([]containerRef, error) {
	if _, err := os.Stat(DockerSocket); err != nil {
		return nil, err
	}
	var list []struct {
		ID    string `json:"Id"`
		Names []string
	}
	if err := dockerJSON(ctx, client, "/containers/json", &list); err != nil {
		return nil, err
	}
	var out []containerRef
	for _, c := range list {
		if len(c.Names) > 0 {
			out = append(out, containerRef{ID: c.ID, Name: strings.TrimPrefix(c.Names[0], "/")})
		}
	}
	return out, nil
}

// dockerJSON asks the Docker engine one question.
func dockerJSON(ctx context.Context, client *http.Client, path string, answer any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach Docker (is this user in the docker group?): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &url.Error{Op: "GET", URL: path, Err: errStatus(resp.Status)}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(answer); err != nil {
		return fmt.Errorf("read Docker answer: %w", err)
	}
	return nil
}
