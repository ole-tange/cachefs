// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build race

package cfs

// raceEnabled: the race detector slows everything down, so tests do
// not judge throughput.
const raceEnabled = true
