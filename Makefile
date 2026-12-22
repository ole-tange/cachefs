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

.PHONY: bump all build test test-race test-long test-stress vet fmt reuse reuse-lint install uninstall clean packages deb rpm archlinux apk man install-man FORCE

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

# The man pages. pod2man comes with perl (Fedora: perl-podlators).
MANDIR ?= $(PREFIX)/share/man
POD2MAN ?= pod2man
MANPAGES = cachefs.1 cachefs-ino.1 list-open-files.1

man: $(MANPAGES)

cachefs.1 cachefs-ino.1: %.1: man/%.pod VERSION
	$(POD2MAN) --center=cachefs --release=$(VERSION) $< $@

list-open-files.1: scripts/list-open-files VERSION
	$(POD2MAN) --center=cachefs --release=$(VERSION) $< $@

install-man: man
	install -d $(DESTDIR)$(MANDIR)/man1
	install -m 0644 $(MANPAGES) $(DESTDIR)$(MANDIR)/man1/

uninstall:
	rm -f $(DESTDIR)$(BINDIR)/cachefs $(DESTDIR)$(BINDIR)/cachefs-ino $(DESTDIR)$(BINDIR)/list-open-files
	rm -f $(MANPAGES:%=$(DESTDIR)$(MANDIR)/man1/%)

# Packages for Linux distributions, in dist/. "make packages" builds all
# of them, "make deb" only the .deb, etc. The program in them is linked
# statically, so one package fits all versions of a distribution. nfpm
# builds the packages without the tools of the distributions; Go fetches
# it, or set NFPM to one that is installed.
ARCHES ?= amd64 arm64
NFPM_VERSION ?= v2.49.2
NFPM ?= $(GO) run github.com/goreleaser/nfpm/v2/cmd/nfpm@$(NFPM_VERSION)
# The time stamp of the files in the packages, so that the same commit
# gives the same packages.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || date -r VERSION +%s)

packages: deb rpm archlinux apk

deb rpm archlinux apk: $(ARCHES:%=dist/bin/%/cachefs)
	for arch in $(ARCHES); do \
	  ARCH=$$arch VERSION=$(VERSION) SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) \
	    $(NFPM) package -f packaging/nfpm.yaml -p $@ -t dist/ || exit 1; \
	done

dist/bin/%/cachefs: FORCE
	CGO_ENABLED=0 GOOS=linux GOARCH=$* $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS)" -o $@ ./cmd/cachefs

clean:
	rm -f cachefs $(MANPAGES)
	rm -rf dist

# Set VERSION to today's YYYYMMDD, or one more than the current number
# if that is not higher.
bump:
	@cur=$$(cat VERSION 2>/dev/null || echo 0); n=$$(date +%Y%m%d); \
	if [ $$n -le $$cur ]; then n=$$((cur+1)); fi; echo $$n > VERSION; echo "version $$n"
