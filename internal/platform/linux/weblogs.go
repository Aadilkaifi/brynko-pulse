// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package linux

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/Aadilkaifi/brynko-pulse/internal/platform/host"
)

// webLogGroup owns the logs of every web server on Debian and Ubuntu.
const webLogGroup = "adm"

// webLogFolders are where the distributions' web servers write their logs.
var webLogFolders = []string{"/var/log/nginx", "/var/log/apache2", "/var/log/httpd"}

// webLogs says how the service account can be let in to the web server logs of this machine.
type webLogs struct {
	groups []string // joining these does it
	closed []string // folders no group can be joined for: root's, or closed to their group
	open   bool     // at least one folder is open to everyone
}

func findWebLogs(root string) webLogs {
	if _, err := os.Stat(filepath.Join(root, "/etc/debian_version")); err == nil {
		if _, err := user.LookupGroup(webLogGroup); err == nil {
			return webLogs{groups: []string{webLogGroup}}
		}
	}
	var out webLogs
	for _, folder := range webLogFolders {
		fi, err := os.Stat(filepath.Join(root, folder))
		if err != nil || !fi.IsDir() {
			continue
		}
		perm := fi.Mode().Perm()
		st, ok := fi.Sys().(*syscall.Stat_t)
		switch {
		case perm&0o005 == 0o005:
			out.open = true
		case ok && st.Gid != 0 && perm&0o050 == 0o050:
			g, err := user.LookupGroupId(strconv.Itoa(int(st.Gid)))
			if err != nil {
				out.closed = append(out.closed, folder)
			} else if !slices.Contains(out.groups, g.Name) {
				out.groups = append(out.groups, g.Name)
			}
		default:
			out.closed = append(out.closed, folder)
		}
	}
	return out
}

// setWebLogAccess does what was asked about the web server logs. Nothing is changed unless it
// was asked for: an administrator may have put the account in such a group by hand.
func setWebLogAccess(ctx context.Context, u *user.User, o host.InstallOptions, journal bool) (steps, warnings []string, err error) {
	if o.Logs == host.AccessKeep {
		return nil, nil, nil
	}
	want, found := o.Logs == host.AccessAllow, findWebLogs("/")
	for _, g := range found.groups {
		added := "Let " + serviceUser + " read the web server logs (group " + g + ")"
		if g == webLogGroup {
			added = "Let " + serviceUser + " read the web server logs (group " + g + ", which can read the other system logs too)"
		}
		msg, err := setGroup(ctx, u, g, want, added, "Removed access to the web server logs from "+serviceUser+" (group "+g+")")
		if err != nil {
			return steps, warnings, err
		}
		if msg != "" {
			steps = append(steps, msg)
		}
	}
	if !want {
		return steps, nil, nil
	}
	for _, folder := range found.closed {
		warnings = append(warnings, fmt.Sprintf("pulse cannot be let in to %s: it belongs to the group root, or its group may not read it. "+
			"Nothing was changed there. Give a group of your own the right to read that folder and its logs, and add %s to it", folder, serviceUser))
	}
	if len(found.groups) == 0 && len(found.closed) == 0 && !found.open {
		warnings = append(warnings, "no web server logs were found in "+strings.Join(webLogFolders, ", ")+
			". Run sudo pulse install --logs again once a web server is installed")
	}
	if slices.Contains(found.groups, webLogGroup) && !journal {
		warnings = append(warnings, "the group "+webLogGroup+" can read the system journal too, so with --logs pulse is able to read it although it has no journal access of its own")
	}
	return steps, warnings, nil
}

// Rights are what this process can really read now, whoever gave it that.
func (Platform) Rights() *host.Rights {
	logs, closed := canReadWebLogs("/")
	return &host.Rights{Docker: syscall.Access(dockerSocket, 6) == nil, // read and write
		Journal: canReadOne("/var/log/journal/*/system.journal", "/run/log/journal/*/system.journal"),
		Logs:    logs, LogsClosed: closed}
}

const dockerSocket = "/var/run/docker.sock"

func canReadOne(patterns ...string) bool {
	for _, p := range patterns {
		files, _ := filepath.Glob(p)
		for _, f := range files {
			if canRead(f) {
				return true
			}
		}
	}
	return false
}

func canRead(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// closedLimit is how many closed logs are named at most.
const closedLimit = 50

// canReadWebLogs tries the logs themselves and names those that do not open. Without any there, it
// goes by the groups.
func canReadWebLogs(root string) (ok bool, closed []string) {
	found := false
	shut := func(path string) {
		if len(closed) < closedLimit {
			closed = append(closed, path)
		}
	}
	for _, folder := range webLogFolders {
		folder = filepath.Join(root, folder)
		entries, err := os.ReadDir(folder)
		if err != nil {
			if !os.IsNotExist(err) {
				shut(folder)
			}
			continue
		}
		for _, e := range entries {
			if e.Type()&fs.ModeType == 0 && strings.HasSuffix(e.Name(), "log") {
				if path := filepath.Join(folder, e.Name()); canRead(path) {
					found = true
				} else {
					shut(path)
				}
			}
		}
	}
	if found || len(closed) > 0 {
		return found, closed
	}
	mine, _ := os.Getgroups()
	for _, name := range findWebLogs(root).groups {
		if g, err := user.LookupGroup(name); err == nil {
			if id, err := strconv.Atoi(g.Gid); err == nil && slices.Contains(mine, id) {
				return true, nil
			}
		}
	}
	return os.Geteuid() == 0, nil
}
