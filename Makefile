# cachefs

PREFIX ?= /usr/local
BINDIR ?= $(PREFIX)/bin
GO ?= go
# Releases are numbered YYYYMMDD; if that number is taken, it is
# incremented until it is free (make release). A build that is not the
# release commit gets +<commit> appended.
RELEASE := $(shell cat VERSION 2>/dev/null || echo 0)
COMMIT := $(shell git describe --always --dirty --exclude '*' 2>/dev/null)
VERSION ?= $(shell if [ "$$(git describe --tags --exact-match --dirty 2>/dev/null)" = "$(RELEASE)" ]; then echo $(RELEASE); else echo $(RELEASE)+$(COMMIT); fi)
LDFLAGS = -X github.com/prosole/cachefs/internal/cfs.Version=$(VERSION)

.PHONY: release all build test test-race test-long vet fmt install uninstall clean

all: build

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o cachefs ./cmd/cachefs

# The tests mount FUSE file systems: run as root, or as a user who may
# use /dev/fuse and fusermount3. CFS_TEST_BACKING=/dir puts the backing
# directory on another file system (sshfs, NFS, ...).
test:
	$(GO) test -count=1 ./...

test-race:
	$(GO) test -count=1 -race ./...

test-long:
	CFS_TEST_SEEDS=40 $(GO) test -count=1 -timeout 30m ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

install: build
	install -D -m 0755 cachefs $(DESTDIR)$(BINDIR)/cachefs

uninstall:
	rm -f $(DESTDIR)$(BINDIR)/cachefs

clean:
	rm -f cachefs

# Make a release: write the next free YYYYMMDD to VERSION, commit and tag.
release:
	@test -z "$$(git status --porcelain)" || { echo "commit your changes first" >&2; exit 1; }
	@git fetch -q --tags 2>/dev/null; n=$$(date +%Y%m%d); while git rev-parse -q --verify "refs/tags/$$n" >/dev/null; do n=$$((n+1)); done; \
	echo $$n > VERSION; git add VERSION; git commit -q -m "Release $$n"; git tag -a $$n -m "cachefs $$n"; \
	echo "released $$n (push with: git push && git push origin $$n)"
