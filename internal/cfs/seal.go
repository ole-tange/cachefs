// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Checksums of the journal and what belongs to it (DESIGN.md, "Journal").
//
// Each line of the journal ends with a field "ck" of 16 hex digits: the
// checksum of the line before (0 in the first line), and its own, which
// covers the line without "ck" and the first 8 digits. So a line that was
// changed is told from lines that are missing or in another order.

// lineSum returns the checksum of a line without its "ck" that follows a
// line with checksum link.
func lineSum(line []byte, link uint32) uint32 {
	c := crc32.Checksum(binary.LittleEndian.AppendUint32(nil, link), castagnoli)
	return crc32.Update(c, castagnoli, line)
}

const (
	ckHead = `,"ck":"`
	ckTail = `"}`
)

// sealLine adds "ck" to line, a JSON object. It returns the new line, with
// a newline, and its checksum.
func sealLine(line []byte, link uint32) ([]byte, uint32) {
	own := lineSum(line, link)
	out := append([]byte(nil), line[:len(line)-1]...)
	return fmt.Appendf(out, "%s%08x%08x%s\n", ckHead, link, own, ckTail), own
}

// lineCk is what openLine finds in a line.
type lineCk struct {
	sealed    bool // it has a "ck"
	link, own uint32
	good      bool // own is right
}

// openLine takes "ck" out of line (without the newline).
func openLine(line []byte) ([]byte, lineCk) {
	n := len(line) - len(ckHead) - 16 - len(ckTail)
	if n < 0 || string(line[n:n+len(ckHead)]) != ckHead || string(line[len(line)-len(ckTail):]) != ckTail {
		return line, lineCk{}
	}
	digits := line[n+len(ckHead) : len(line)-len(ckTail)]
	var b [8]byte
	if _, err := hex.Decode(b[:], digits); err != nil || hex.EncodeToString(b[:]) != string(digits) {
		return line, lineCk{}
	}
	ck := lineCk{sealed: true, link: binary.BigEndian.Uint32(b[:]), own: binary.BigEndian.Uint32(b[4:])}
	body := append(append([]byte(nil), line[:n]...), '}')
	ck.good = lineSum(body, ck.link) == ck.own
	return body, ck
}

// sealNum returns n and its checksum, with sep between them, as they are in
// journal.pos (a space) and journal.done (a colon).
func sealNum(n uint64, sep string) string {
	s := strconv.FormatUint(n, 10)
	return fmt.Sprintf("%s%s%08x", s, sep, dataCRC([]byte(s)))
}

// openNum reads what sealNum returned. Older versions wrote no checksum.
func openNum(s, sep string) (n uint64, sealed bool, err error) {
	num, _, sealed := strings.Cut(s, sep)
	if n, err = strconv.ParseUint(num, 10, 64); err != nil {
		return 0, sealed, fmt.Errorf("%q is not a number", num)
	}
	if sealed && sealNum(n, sep) != s {
		return 0, true, fmt.Errorf("%q does not fit its checksum", s)
	}
	return n, sealed, nil
}

// manifest is the file CACHE/manifest: what the journal was like at a clean
// unmount. Only it can tell that the end of the journal is lost, or a whole
// file. It is a line of JSON with a "ck" like those in the journal. It says
// nothing after the next mount began, which removes it.
type manifest struct {
	Session string  `json:"session"` // as in CACHE/identity and the clean markers
	Journal fileSum `json:"journal"`
	Pos     fileSum `json:"journal.pos"`
	Done    fileSum `json:"journal.done"`
	Paused  bool    `json:"paused"` // CACHE/paused was there
}

type fileSum struct {
	Size int64  `json:"size"` // -1: no such file
	CRC  uint32 `json:"crc"`
}

func sumFile(p string) (fileSum, error) {
	f, err := openRead(p, 0)
	if os.IsNotExist(err) {
		return fileSum{Size: -1}, nil
	} else if err != nil {
		return fileSum{}, err
	}
	defer f.Close()
	h := crc32.New(castagnoli)
	n, err := io.Copy(h, f)
	return fileSum{n, h.Sum32()}, err
}

func (s fileSum) String() string {
	if s.Size < 0 {
		return "missing"
	}
	return fmt.Sprintf("%d bytes with checksum %08x", s.Size, s.CRC)
}

func (fs *FS) manifestPath() string { return filepath.Join(fs.cfg.CacheDir, "manifest") }

// writeManifest is called at a clean unmount, when the journal is closed.
func (fs *FS) writeManifest() error {
	m := manifest{Session: fs.ident.Session, Paused: fs.paused.Load()}
	for name, s := range map[string]*fileSum{"journal": &m.Journal, "journal.pos": &m.Pos, "journal.done": &m.Done} {
		p := filepath.Join(fs.cfg.CacheDir, name)
		// The manifest must not be on disk before what it describes.
		f, err := os.Open(p)
		if err == nil {
			err = f.Sync()
			f.Close()
		} else if os.IsNotExist(err) {
			err = nil
		}
		if err != nil {
			return err
		}
		if *s, err = sumFile(p); err != nil {
			return err
		}
	}
	if err := syncDir(fs.cfg.CacheDir); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	line, _ := sealLine(b, 0)
	return writeFileSync(fs.manifestPath(), line)
}

// parseManifest returns nil if b is not what writeManifest wrote.
func parseManifest(b []byte) *manifest {
	body, ck := openLine(bytes.TrimSuffix(b, []byte("\n")))
	m := &manifest{}
	if !ck.good || json.Unmarshal(body, m) != nil {
		return nil
	}
	return m
}

// readManifest returns the manifest of the last session, nil if there is
// none that says something about the journal now: the unmount was not
// clean, or the cache was copied or restored since. Then the files can be
// of several moments, and the rekey sorts that out.
func (fs *FS) readManifest() *manifest {
	b, err := readSmall(fs.manifestPath())
	if err != nil {
		return nil
	}
	m := parseManifest(b)
	if m == nil {
		fs.log.Printf("the manifest is damaged: not used")
		return nil
	}
	id := fs.readIdentity()
	if id == nil || id.Session != m.Session {
		return nil
	}
	if why, err := fs.movedReason(id); err != nil || why != "" {
		return nil
	}
	for _, p := range []string{fs.cleanPath(), fs.lateCleanPath()} {
		if b, err := readSmall(p); err != nil || strings.TrimSpace(string(b)) != m.Session {
			return nil
		}
	}
	return m
}

// check compares the journal with the manifest. It returns what is wrong.
func (m *manifest) check(dir string) (bad []string, err error) {
	for _, f := range []struct {
		name string
		was  fileSum
	}{{"journal", m.Journal}, {"journal.pos", m.Pos}, {"journal.done", m.Done}} {
		p := filepath.Join(dir, f.name)
		// Damage can make it any size.
		if fi, err := os.Lstat(p); err == nil && f.was.Size >= 0 && fi.Size() != f.was.Size {
			bad = append(bad, fmt.Sprintf("%s was %d bytes at the last unmount, and is %d", f.name, f.was.Size, fi.Size()))
			continue
		}
		now, err := sumFile(p)
		if err != nil {
			return nil, err
		}
		// Each line of journal.done has a checksum, and a record that is
		// not in it is applied again. But not if they all are gone.
		if now == f.was || f.name == "journal.done" && now.Size == f.was.Size {
			continue
		}
		bad = append(bad, fmt.Sprintf("%s was %v at the last unmount, and is %v", f.name, f.was, now))
	}
	return bad, nil
}
