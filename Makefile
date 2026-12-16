# cachefs

PREFIX ?= /usr/local
BINDIR ?= $(PREFIX)/bin
GO ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS = -X github.com/prosole/cachefs/internal/cfs.Version=$(VERSION)

.PHONY: all build test test-race test-long vet fmt install uninstall clean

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
