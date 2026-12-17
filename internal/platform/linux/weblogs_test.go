// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package linux

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// someGroup is a group other than root this process may give a folder to.
func someGroup(t *testing.T) *user.Group {
	t.Helper()
	gids := []int{os.Getgid()}
	if os.Geteuid() == 0 {
		gids = []int{4, 1, 2} // adm, daemon, bin: root may use any
	}
	for _, gid := range gids {
		if g, err := user.LookupGroupId(strconv.Itoa(gid)); err == nil && gid != 0 {
			return g
		}
	}
	t.Skip("no group but root here")
	return nil
}

func TestFindWebLogs(t *testing.T) {
	g := someGroup(t)
	gid, _ := strconv.Atoi(g.Gid)
	make := func(mode os.FileMode, gid int) string {
		root := t.TempDir()
		dir := filepath.Join(root, "/var/log/nginx")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir, -1, gid); err != nil {
			t.Skip(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		return root
	}
	if got := findWebLogs(make(0o750, gid)); !slices.Equal(got.groups, []string{g.Name}) || got.closed != nil || got.open {
		t.Errorf("a group that may read: %+v", got)
	}
	if got := findWebLogs(make(0o700, gid)); got.groups != nil || !slices.Equal(got.closed, []string{"/var/log/nginx"}) {
		t.Errorf("a group that may not: %+v", got)
	}
	if got := findWebLogs(make(0o755, gid)); got.groups != nil || !got.open {
		t.Errorf("open to everyone: %+v", got)
	}
	if os.Geteuid() == 0 {
		if got := findWebLogs(make(0o750, 0)); got.groups != nil || got.closed == nil {
			t.Errorf("root's group is never joined: %+v", got)
		}
	}
	if got := findWebLogs(t.TempDir()); got.groups != nil || got.closed != nil || got.open {
		t.Errorf("no web server: %+v", got)
	}
	if _, err := user.LookupGroup(webLogGroup); err == nil {
		root := make(0o700, gid)
		if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "etc/debian_version"), []byte("12"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := findWebLogs(root); !slices.Equal(got.groups, []string{webLogGroup}) {
			t.Errorf("Debian: %+v", got)
		}
	}
}

func TestCanReadWebLogs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "/var/log/nginx")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "access.log")
	if err := os.WriteFile(log, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if ok, closed := canReadWebLogs(root); !ok || closed != nil {
		t.Error("a log that opens", ok, closed)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(log, 0); err != nil {
			t.Fatal(err)
		}
		if ok, closed := canReadWebLogs(root); ok || !slices.Equal(closed, []string{log}) {
			t.Error("a log that does not open", ok, closed)
		}
		// One of them opens: the access is there, and the closed one is still named.
		if err := os.WriteFile(filepath.Join(filepath.Dir(log), "shop.log"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if ok, closed := canReadWebLogs(root); !ok || !slices.Equal(closed, []string{log}) {
			t.Error("one open, one closed", ok, closed)
		}
	}
}

// A file open to everyone inside a folder that is not cannot be read either.
func TestUnreadableLooksAtTheFoldersToo(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	closed := filepath.Join(dir, "closed")
	if err := os.Mkdir(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(closed, "access.log")
	if err := os.WriteFile(log, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stranger := &user.User{Uid: "65534", Gid: "65534", Username: "nobody"}
	if got := unreadable([]string{log, filepath.Join(dir, "missing.log")}, stranger); !slices.Equal(got, []string{log}) {
		t.Errorf("unreadable: %v", got)
	}
}
