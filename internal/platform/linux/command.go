// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package linux

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
)

// commandEnv is what a command check sees when pulse drops rights, so nothing
// from an administrator's shell (sudo variables, tokens) reaches it.
var commandEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"HOME=/",
	"LANG=C.UTF-8",
}

// PrepareCommand runs command checks as the service account whenever pulse
// itself has root rights, for example `sudo pulse test monitor`. A check then
// has exactly the rights it has in the service, and never root.
func (Platform) PrepareCommand(cmd *exec.Cmd) error {
	if os.Geteuid() != 0 {
		return nil
	}
	cred, err := accountCredential(serviceUser)
	if err != nil {
		return fmt.Errorf("pulse never runs programs as root, and the %s account is not set up (%v). Install pulse first with: sudo pulse install", serviceUser, err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	cmd.Env = commandEnv
	// The service's own folder. The administrator's may be closed to the account, and psql says
	// so before it says anything about the database.
	cmd.Dir = "/"
	return nil
}

// OpenLog needs nothing special: on Linux an open file can be renamed and removed.
func (Platform) OpenLog(path string) (*os.File, error) { return os.Open(path) }

// ProgramDirs are where the distributions and the engines' own packages put their programs.
func (Platform) ProgramDirs() []string {
	return []string{"/usr/local/bin", "/usr/bin", "/usr/lib/postgresql/*/bin", "/usr/pgsql-*/bin",
		"/usr/local/mysql/bin", "/usr/local/pgsql/bin"}
}

func accountCredential(name string) (*syscall.Credential, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, err
	}
	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	for _, g := range ids {
		if n, err := strconv.ParseUint(g, 10, 32); err == nil {
			cred.Groups = append(cred.Groups, uint32(n))
		}
	}
	return cred, nil
}
