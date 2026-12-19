# SPDX-FileCopyrightText: 2026 Ole Tange
#
# SPDX-License-Identifier: GPL-3.0-or-later

# cachefs

PREFIX ?= /usr/local
BINDIR ?= $(PREFIX)/bin
GO ?= go
# The version is the number in VERSION: YYYYMMDD of the day it was set,
# or the next free number if that is taken (20261300 is fine).
# "make bump" sets it; do that in every commit that changes the program.
VERSION ?= $(shell cat VERSION 2>/dev/null || echo 0)
LDFLAGS = -X ole.tange.dk/software/cachefs/internal/cfs.Version=$(VERSION)

.PHONY: bump all build test test-race test-long test-stress vet fmt reuse reuse-lint install uninstall clean

all: build

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o cachefs ./cmd/cachefs

# The tests mount FUSE file systems: run as root, or as a user who may
# use /dev/fuse and fusermount3. CFS_TEST_BACKING=/dir puts the backing
# directory on another file system (sshfs, NFS, ...).
test:
	$(GO) test -count=1 ./...

# Stress test of the flusher (test/stress-race.sh); also part of "test".
test-stress:
	$(GO) test -count=1 -v ./test/

test-race:
	$(GO) test -count=1 -race ./...

test-long:
	CFS_TEST_SEEDS=40 $(GO) test -count=1 -timeout 30m ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

# REUSE (https://reuse.software): give every tracked file that lacks one
# a copyright and GPL-3.0-or-later header (a .license file beside it if
# it can't hold comments), then check the whole tree. Needs "reuse"
# (pip install reuse).
REUSE ?= reuse
COPYRIGHT ?= Ole Tange
LICENSE_ID ?= GPL-3.0-or-later

reuse:
	$(REUSE) lint --lines | sed -n 's/: no \(license identifier\|copyright notice\)$$//p' | \
	  sort -u | tr '\n' '\0' | \
	  xargs -0 -r $(REUSE) annotate --fallback-dot-license \
	    --copyright="$(COPYRIGHT)" --year="$$(date +%Y)" --license="$(LICENSE_ID)"
	$(REUSE) lint

reuse-lint:
	$(REUSE) lint

install: build
	install -D -m 0755 cachefs $(DESTDIR)$(BINDIR)/cachefs
	install -D -m 0755 scripts/cachefs-ino $(DESTDIR)$(BINDIR)/cachefs-ino
	install -D -m 0755 scripts/list-open-files $(DESTDIR)$(BINDIR)/list-open-files

uninstall:
	rm -f $(DESTDIR)$(BINDIR)/cachefs $(DESTDIR)$(BINDIR)/cachefs-ino $(DESTDIR)$(BINDIR)/list-open-files

clean:
	rm -f cachefs

# Set VERSION to today's YYYYMMDD, or one more than the current number
# if that is not higher.
bump:
	@cur=$$(cat VERSION 2>/dev/null || echo 0); n=$$(date +%Y%m%d); \
	if [ $$n -le $$cur ]; then n=$$((cur+1)); fi; echo $$n > VERSION; echo "version $$n"
