// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/channel"
	"github.com/Aadilkaifi/brynko-pulse/internal/config"
	"github.com/Aadilkaifi/brynko-pulse/internal/fsutil"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform"
	"github.com/Aadilkaifi/brynko-pulse/internal/platform/host"
	"github.com/Aadilkaifi/brynko-pulse/internal/runner"
	"github.com/Aadilkaifi/brynko-pulse/internal/setup"
	"github.com/Aadilkaifi/brynko-pulse/internal/version"
	"github.com/Aadilkaifi/brynko-pulse/internal/watchdog"
)

// Replaced in tests, so they never touch the real service manager.
var (
	stdin       io.Reader = os.Stdin
	platformFor           = platform.Current
)

const installTimeout = 3 * time.Minute

func cmdInstall(args []string, stdout, stderr io.Writer) int {
	p := platformFor()
	fs := newFlags("install", stderr)
	cfgDir := fs.String("config", p.ConfigDir(), "configuration directory (created with a starter setup if missing)")
	dataDir := fs.String("data", p.DataDir(), "where state and alert history are kept")
	docker := fs.Bool("docker", false, "let the service use Docker again after --no-docker (Linux)")
	noDocker := fs.Bool("no-docker", false, "do not let the service use Docker; container monitors will not work. Kept by later installs and upgrades (Linux)")
	journal := fs.Bool("journal", false, "let the service read the system journal again after --no-journal (Linux)")
	noJournal := fs.Bool("no-journal", false, "do not let the service read the system journal; the change timeline will miss sudo commands and sign-ins. Kept by later installs and upgrades (Linux)")
	logs := fs.Bool("logs", false, "let the service read the web server logs, for traffic monitors. Off unless asked for; kept by later installs and upgrades (Linux)")
	noLogs := fs.Bool("no-logs", false, "take that access away again (Linux)")
	noDiscover := fs.Bool("no-discover", false, "on a first install, do not add monitors for what discover finds")
	asJSON := fs.Bool("json", false, "print JSON")
	if fs.Parse(reorderFlags(args)) != nil {
		return exitUsage
	}
	if fs.NArg() != 0 || *docker && *noDocker || *journal && *noJournal || *logs && *noLogs {
		fs.Usage()
		return exitUsage
	}

	access := serviceAccess{Docker: accessFlag(*docker, *noDocker), Journal: accessFlag(*journal, *noJournal),
		Logs: accessFlag(*logs, *noLogs)}
	res, initRes, added, err := install(p, *cfgDir, *dataDir, access, !*noDiscover)
	if *asJSON {
		return finishJSON(stdout, stderr, struct {
			envelope
			ConfigCreated bool     `json:"config_created"`
			Discovered    []string `json:"discovered"`
			host.InstallResult
		}{newEnvelope("install", err), len(initRes.Created) > 0, added, res}, err)
	}
	if len(initRes.Created) > 0 {
		fmt.Fprintf(stdout, "Created the starter configuration in %s\n", initRes.Dir)
	}
	if len(added) > 0 {
		fmt.Fprintf(stdout, "Added %d monitor(s) for what runs here: %s\n", len(added), strings.Join(added, ", "))
	}
	printSteps(stdout, res.Steps)
	for _, w := range res.Warnings {
		fmt.Fprintln(stdout, "warning  "+w)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitInvalid
	}
	fmt.Fprintf(stdout, "\npulse is running as the %s service.\n", res.Service)
	for _, n := range res.Next {
		fmt.Fprintln(stdout, "  "+n)
	}
	return exitOK
}

// install checks everything it can before changing the system, so a bad
// configuration never leaves a half-installed service behind.
// serviceAccess is what the service may read beyond its own files.
type serviceAccess struct {
	Docker  host.Access // the Docker engine, for container monitors and the change timeline
	Journal host.Access // the whole system journal, for the change timeline and journal log monitors
	Logs    host.Access // the web server logs, for traffic monitors
}

// rightsFile, in the configuration directory, records the rights the last install left the service
// with, so an upgrade (which runs install without options) does not give back a right taken away.
// The service can read that directory but not write it, so it cannot grant itself a right.
const rightsFile = "install.json"

func accessFlag(allow, deny bool) host.Access {
	switch {
	case allow:
		return host.AccessAllow
	case deny:
		return host.AccessDeny
	}
	return host.AccessKeep
}

// withRecorded fills what the options left open from the last install's record. Without a record,
// the platform keeps what the service account already has.
func (a serviceAccess) withRecorded(cfgDir string) serviceAccess {
	b, err := os.ReadFile(filepath.Join(cfgDir, rightsFile))
	if err != nil {
		return a
	}
	var r host.Rights
	if json.Unmarshal(b, &r) != nil {
		return a
	}
	pick := func(cur host.Access, had bool) host.Access {
		if cur != host.AccessKeep {
			return cur
		}
		return accessFlag(had, !had)
	}
	if a.Logs == host.AccessKeep && r.Logs { // never asked for: leave the account as it is
		a.Logs = host.AccessAllow
	}
	return serviceAccess{Docker: pick(a.Docker, r.Docker), Journal: pick(a.Journal, r.Journal), Logs: a.Logs}
}

func recordRights(cfgDir string, r host.Rights) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(filepath.Join(cfgDir, rightsFile), append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("record the service's rights: %w", err)
	}
	return nil
}

func install(p platform.Platform, cfgDir, dataDir string, access serviceAccess, discoverNew bool) (host.InstallResult, config.InitResult, []string, error) {
	var initRes config.InitResult
	var added []string
	cfgDir, dataDir, err := absDirs(cfgDir, dataDir)
	if err != nil {
		return host.InstallResult{}, initRes, nil, err
	}
	if _, err := os.Stat(filepath.Join(cfgDir, config.PulseFile)); errors.Is(err, os.ErrNotExist) {
		hostname, _ := os.Hostname()
		if initRes, err = initConfig(p, cfgDir, hostname); err != nil {
			return host.InstallResult{}, initRes, nil, err
		}
		// A first install watches what already runs here, so nobody has to
		// list every service by hand. Later installs never add monitors.
		if discoverNew {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			list, _, derr := suggestMonitors(ctx, p, cfgDir)
			cancel()
			if derr == nil && len(list) > 0 && saveSuggestions(cfgDir, list) == nil {
				for _, s := range list {
					added = append(added, s.ID)
				}
			}
		}
	}
	cfg, err := runner.Load(runner.Options{ConfigDir: cfgDir, Platform: p})
	if err != nil {
		return host.InstallResult{}, initRes, added, err
	}
	access = access.withRecorded(cfgDir)
	opts := host.InstallOptions{ConfigDir: cfgDir, DataDir: dataDir, Docker: access.Docker, Journal: access.Journal, Logs: access.Logs}
	for _, m := range cfg.Monitors {
		switch {
		case !m.IsEnabled():
		case m.Type == "container", m.Type == "traffic" && m.Source != nil && m.Source.Container != "":
			opts.ContainerMonitors++
		case m.Type == "log" && m.Source != nil && m.Source.Journal != nil:
			opts.JournalMonitors++
		case (m.Type == "log" || m.Type == "traffic") && m.Source != nil && m.Source.File != "":
			opts.LogFiles = append(opts.LogFiles, m.Source.File)
		}
	}
	src, err := os.Executable()
	if err == nil {
		src, err = filepath.EvalSymlinks(src)
	}
	if err != nil {
		return host.InstallResult{}, initRes, added, fmt.Errorf("cannot find the running pulse binary: %w", err)
	}

	ctx, cancel := signalContext(installTimeout)
	defer cancel()
	opts.Source = src
	res, err := p.Install(ctx, opts)
	if err == nil && res.Rights != nil {
		// Without the record the next install keeps what the account has, which is still safe.
		if rerr := recordRights(cfgDir, *res.Rights); rerr != nil {
			res.Warnings = append(res.Warnings, rerr.Error())
		}
	}
	if err == nil {
		hr := setHealRights(ctx, p, cfg)
		res.Steps = append(res.Steps, hr.Steps...)
		res.Warnings = append(res.Warnings, hr.Warnings...)
	}
	return res, initRes, added, err
}

// healServices lists the services monitors' fixes restart, each once, sorted.
func healServices(cfg *config.Config) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range cfg.Monitors {
		for _, s := range m.HealServices() {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}

// setHealRights lets the service restart exactly the services the configuration
// heals, and no others. A failure is a warning: monitoring works without it.
func setHealRights(ctx context.Context, p platform.Platform, cfg *config.Config) host.HealRights {
	services := healServices(cfg)
	hr, err := p.SetHealRights(ctx, services)
	if err != nil && len(services) > 0 {
		hr.Warnings = append(hr.Warnings, fmt.Sprintf(
			"self-healing cannot restart %s yet: %v. Run this again as root or Administrator.", strings.Join(services, ", "), err))
	}
	return hr
}

func cmdUninstall(args []string, stdout, stderr io.Writer) int {
	p := platformFor()
	fs := newFlags("uninstall", stderr)
	cfgDir := fs.String("config", p.ConfigDir(), "configuration directory")
	dataDir := fs.String("data", p.DataDir(), "where state and alert history are kept")
	purge := fs.Bool("purge", false, "also delete the configuration, secrets and alert history")
	yes := fs.Bool("yes", false, "with --purge: do not ask for confirmation")
	asJSON := fs.Bool("json", false, "print JSON")
	if fs.Parse(reorderFlags(args)) != nil {
		return exitUsage
	}
	if fs.NArg() != 0 || (*yes && !*purge) {
		fs.Usage()
		return exitUsage
	}

	steps, err := uninstall(p, *cfgDir, *dataDir, *purge, *yes, *asJSON, stdout)
	if *asJSON {
		return finishJSON(stdout, stderr, struct {
			envelope
			Purged bool     `json:"purged"`
			Steps  []string `json:"steps"`
		}{newEnvelope("uninstall", err), *purge && err == nil, steps}, err)
	}
	printSteps(stdout, steps)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitInvalid
	}
	switch {
	case *purge:
		fmt.Fprintln(stdout, "pulse is removed, with its configuration and history.")
	case len(steps) == 0:
		fmt.Fprintln(stdout, "pulse was not installed as a service. Nothing was changed.")
	default:
		fmt.Fprintf(stdout, "pulse is removed. The configuration in %s and the history in %s were kept;\nrun pulse uninstall --purge to delete them too.\n", *cfgDir, *dataDir)
	}
	return exitOK
}

func uninstall(p platform.Platform, cfgDir, dataDir string, purge, yes, asJSON bool, stdout io.Writer) ([]string, error) {
	steps := []string{}
	cfgDir, dataDir, err := absDirs(cfgDir, dataDir)
	if err != nil {
		return steps, err
	}
	if purge && !yes {
		if asJSON {
			return steps, errors.New("--purge deletes the configuration and history; add --yes to confirm when using --json")
		}
		fmt.Fprintf(stdout, "This deletes %s and %s, including secrets and alert history.\nType delete to confirm: ", cfgDir, dataDir)
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(line) != "delete" {
			return steps, errors.New("not confirmed. Nothing was changed")
		}
	}

	ctx, cancel := signalContext(installTimeout)
	defer cancel()
	// A server whose pulse is removed on purpose is not a dead server: tell the relay first.
	if step := watchdogGoodbye(ctx, cfgDir); step != "" {
		steps = append(steps, step)
	}
	// The right to restart services goes with the service.
	if hr, err := p.SetHealRights(ctx, nil); err == nil {
		steps = append(steps, hr.Steps...)
	}
	res, err := p.Uninstall(ctx, host.UninstallOptions{ConfigDir: cfgDir, DataDir: dataDir, Purge: purge})
	steps = append(steps, res.Steps...)
	if err != nil || !purge {
		return steps, err
	}
	purged, err := setup.Purge(cfgDir, dataDir)
	return append(steps, purged...), err
}

// watchdogClient makes the HTTP client for the goodbye; tests replace it.
var watchdogClient = channel.NewHTTPClient

// watchdogGoodbye tells the brynko relay to stop watching this server, when the
// watchdog is on. Best effort: the step says how it went; it never stops an uninstall.
func watchdogGoodbye(ctx context.Context, cfgDir string) string {
	cfg, _ := config.Load(cfgDir)
	if cfg == nil || cfg.Watchdog == nil {
		return ""
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := watchdog.Send(sctx, watchdogClient(), cfg.Watchdog.Endpoint(), cfg.Secrets.Resolve(cfg.Watchdog.Key),
		watchdog.Checkin{Server: cfg.ServerName, Address: cfg.ServerAddress, Version: version.Version, Email: []string{},
			WhatsApp: []string{}, Goodbye: true})
	if err != nil {
		return "Could not tell the brynko relay that pulse is removed (" + err.Error() + "); turn the dead-server alert off in the app"
	}
	return "Told the brynko relay to stop watching this server"
}

func absDirs(cfgDir, dataDir string) (string, string, error) {
	var err error
	if cfgDir, err = filepath.Abs(cfgDir); err != nil {
		return "", "", err
	}
	if dataDir, err = filepath.Abs(dataDir); err != nil {
		return "", "", err
	}
	if err := setup.CheckDir("configuration", cfgDir); err != nil {
		return "", "", err
	}
	return cfgDir, dataDir, setup.CheckDir("data", dataDir)
}

func signalContext(limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	ctx, cancel := context.WithTimeout(ctx, limit)
	return ctx, func() { cancel(); stop() }
}

func printSteps(w io.Writer, steps []string) {
	for _, s := range steps {
		fmt.Fprintln(w, "  done  "+s)
	}
}
