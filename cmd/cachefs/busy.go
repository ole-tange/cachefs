// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// busyUser is one process that holds something under the mount point.
type busyUser struct {
	pid   int
	user  string
	cmd   string
	holds []string // "cwd /mnt/x", "fd 3 /mnt/x/f", ...
}

// busyReport says why an unmount of mnt is busy: the processes whose
// working directory, root, executable, open files or memory maps are
// under mnt (like fuser -vm), and the mounts below mnt. It reads only
// /proc, so it never touches the mount itself. skipped is the number
// of processes whose /proc entries could not be read (not root).
func busyReport(mnt string) (users []busyUser, submounts []string, skipped int) {
	under := func(p string) bool {
		p = strings.TrimSuffix(p, " (deleted)")
		return p == mnt || strings.HasPrefix(p, mnt+"/")
	}
	self := os.Getpid()
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		dir := "/proc/" + e.Name()
		var holds []string
		denied := false
		for _, l := range []string{"cwd", "root", "exe"} {
			t, err := os.Readlink(dir + "/" + l)
			if os.IsPermission(err) {
				denied = true
			}
			// A root under mnt is a chroot into it; "/" never is.
			if err == nil && under(t) {
				holds = append(holds, l+" "+t)
			}
		}
		fds, err := os.ReadDir(dir + "/fd")
		if os.IsPermission(err) {
			denied = true
		}
		for _, fd := range fds {
			if t, err := os.Readlink(dir + "/fd/" + fd.Name()); err == nil && under(t) {
				holds = append(holds, "fd "+fd.Name()+" "+t)
			}
		}
		if f, err := os.Open(dir + "/maps"); err == nil {
			seen := map[string]bool{}
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				// addr perms offset dev inode path
				fs := strings.SplitN(sc.Text(), "/", 2)
				if len(fs) < 2 {
					continue
				}
				p := "/" + fs[1]
				if under(p) && !seen[p] {
					seen[p] = true
					holds = append(holds, "mmap "+p)
				}
			}
			f.Close()
		}
		if len(holds) == 0 {
			if denied {
				skipped++
			}
			continue
		}
		u := busyUser{pid: pid, holds: holds, user: "?"}
		if b, err := os.ReadFile(dir + "/cmdline"); err == nil && len(b) > 0 {
			u.cmd = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		} else if b, err := os.ReadFile(dir + "/comm"); err == nil {
			u.cmd = "[" + strings.TrimSpace(string(b)) + "]"
		}
		if b, err := os.ReadFile(dir + "/status"); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if f := strings.Fields(l); len(f) > 1 && f[0] == "Uid:" {
					u.user = f[1]
					if pw, err := user.LookupId(f[1]); err == nil {
						u.user = pw.Username
					}
				}
			}
		}
		users = append(users, u)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].pid < users[j].pid })

	if b, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			// id parent major:minor root mountpoint ...
			if f := strings.Fields(l); len(f) > 4 {
				p := unescapeMount(f[4])
				if strings.HasPrefix(p, mnt+"/") {
					submounts = append(submounts, p)
				}
			}
		}
	}
	return users, submounts, skipped
}

// unescapeMount undoes the octal escapes (\040 for space) of mountinfo.
func unescapeMount(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isBusy says if an unmount failed because the mount is in use: EBUSY
// from umount(2), or fusermount's "Device or resource busy".
func isBusy(err error) bool {
	return errors.Is(err, syscall.EBUSY) || strings.Contains(strings.ToLower(err.Error()), "resource busy")
}

// busyHint is the command that runs the control file "busy" as root.
// Without allow_other root cannot open files in the mount, but the
// user's shell can feed the script to a root perl.
func busyHint(mnt, ctlName string, allowOther bool) string {
	p := shellQuote(mnt + "/" + ctlName + "/busy")
	if allowOther {
		return "sudo " + p
	}
	return "sudo perl < " + p
}

// shellQuote quotes s for sh if it needs it.
func shellQuote(s string) string {
	if strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+,:@%=") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// logBusy logs who keeps mnt busy, one line per process and hold.
// Unless cachefs runs as root, it also logs hint: the command that
// lists the processes of all users.
func logBusy(logf func(string, ...any), mnt, hint string) {
	users, subs, skipped := busyReport(mnt)
	for _, u := range users {
		cmd := u.cmd
		if len(cmd) > 200 {
			cmd = cmd[:200] + "..."
		}
		logf("unmount: busy: pid %d (%s) user %s: %s", u.pid, cmd, u.user, strings.Join(u.holds, ", "))
	}
	for _, s := range subs {
		logf("unmount: busy: %s is mounted inside the mount point", s)
	}
	switch {
	case len(users) == 0 && len(subs) == 0 && skipped > 0:
		logf("unmount: busy, but no process of this user uses %s (%d other processes could not be checked)", mnt, skipped)
	case len(users) == 0 && len(subs) == 0:
		logf("unmount: busy, but no process found that uses %s", mnt)
	case skipped > 0:
		logf("unmount: %d other processes could not be checked (permission denied)", skipped)
	}
	if os.Geteuid() != 0 || skipped > 0 {
		logf("unmount: to see the processes of all users run: %s", hint)
	}
}

// absMount is mnt as an absolute path without symlinks, as /proc shows it.
func absMount(mnt string) string {
	if a, err := filepath.Abs(mnt); err == nil {
		mnt = a
	}
	if r, err := filepath.EvalSymlinks(mnt); err == nil {
		mnt = r
	}
	return filepath.Clean(mnt)
}
