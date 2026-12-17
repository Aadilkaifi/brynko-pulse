// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

//go:build windows

package windows

import (
	"os"
	"os/exec"
	"path/filepath"
)

// PrepareCommand leaves the command as it is. The service runs checks as its
// virtual account; `pulse test` runs them as whoever started it.
func (Platform) PrepareCommand(*exec.Cmd) error { return nil }

// ProgramDirs are where the installers of the database engines put their programs.
func (Platform) ProgramDirs() []string {
	var out []string
	for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if root == "" {
			continue
		}
		for _, dir := range []string{`PostgreSQL\*\bin`, `MySQL\*\bin`, `MariaDB*\bin`, `Redis*`} {
			out = append(out, filepath.Join(root, dir))
		}
	}
	return out
}
