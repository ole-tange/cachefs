# SPDX-FileCopyrightText: 2026 Ole Tange
#
# SPDX-License-Identifier: GPL-3.0-or-later

# "make srpm" fills in the version and the date.

Name:           cachefs
Version:        @VERSION@
Release:        1%{?dist}
Summary:        FUSE file system that caches a slow directory on a fast disk

# cachefs is GPL-3.0-or-later. The libraries that are compiled into it,
# go-fuse and golang.org/x/sys, are BSD-3-Clause.
License:        GPL-3.0-or-later AND BSD-3-Clause
URL:            https://github.com/ole-tange/cachefs
Source0:        %{url}/archive/%{version}/%{name}-%{version}.tar.gz
# The libraries, which Fedora does not have: "make srpm" makes it with
# "go mod vendor".
Source1:        %{name}-%{version}-vendor.tar.gz

# cachefs does not support 32-bit machines.
%{?golang_arches_future:ExclusiveArch: %{golang_arches_future}}

BuildRequires:  go-rpm-macros
BuildRequires:  golang >= 1.26
BuildRequires:  make
BuildRequires:  perl-generators
BuildRequires:  /usr/bin/pod2man
Requires:       findutils
Requires:       fuse3
# list-open-files uses these for %%! and glob, which rpm does not see.
Requires:       perl(Errno)
Requires:       perl(File::Glob)

%description
cachefs caches a slow directory (NFS, sshfs, USB disk, ...) in a fast
local directory. It fetches only the blocks that are read, writes changes
back in the background, and can be paused, e.g. on an expensive connection.

%prep
%autosetup -a 1

%build
export GO111MODULE=on
export GO_LDFLAGS="-X ole.tange.dk/software/cachefs/internal/cfs.Version=%{version}"
%gobuild -o cachefs ./cmd/cachefs
%make_build man

%install
# "-o build": do not build again.
%make_install -o build install-man PREFIX=%{_prefix} MANDIR=%{_mandir}

%check
# The tests mount FUSE file systems, which build machines do not allow.
./cachefs --version | grep -F %{version}

%files
%license LICENSES/GPL-3.0-or-later.txt packaging/copyright vendor/modules.txt
%doc README.md DESIGN.md
%{_bindir}/cachefs
%{_bindir}/cachefs-ino
%{_bindir}/list-open-files
%{_mandir}/man1/cachefs.1*
%{_mandir}/man1/cachefs-ino.1*
%{_mandir}/man1/list-open-files.1*

%changelog
* @DATE@ Ole Tange <github.com@tange.dk> - @VERSION@-1
- New version
