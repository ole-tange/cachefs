// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"strings"

	"ole.tange.dk/software/cachefs/scripts"
)

// ListOpenFilesFor is the program list-open-files (scripts/) with mnt
// as the default path when it is read from stdin: the control file
// "list-open-files". Run as a file without arguments it uses the file
// system it is on. cachefs
// itself can only see the processes of its own user; run as root it
// sees them all:
//
//	sudo MOUNT/.cachefs/list-open-files
//	sudo perl < MOUNT/.cachefs/list-open-files   (if the mount is not
//	                        -allow-other, root cannot open files in it)
//
// An empty mnt leaves no default.
func ListOpenFilesFor(mnt string) string {
	if mnt == "" {
		return scripts.ListOpenFiles
	}
	q := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(mnt)
	return strings.Replace(scripts.ListOpenFiles, "'@MOUNT@'", "'"+q+"'", 1)
}
