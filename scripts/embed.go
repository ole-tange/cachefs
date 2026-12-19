// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

// Package scripts holds the helper programs that cachefs serves too.
package scripts

import _ "embed"

// ListOpenFiles is the Perl program list-open-files: it lists what
// keeps the file system of a path busy. "@MOUNT@" in it is the default
// path, for a copy that knows its mount point.
//
//go:embed list-open-files
var ListOpenFiles string
