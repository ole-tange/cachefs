// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/bits"
	"slices"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Each block of a file has a word in the meta file: its state in bits 0
// and 1, and its checksum in the others (DESIGN.md, "Checksums"). The sum
// covers the data, and which block of which file it is. Bits 2-31 are 0
// if the sum was not made yet. That never means that the data is wrong.

// Block states.
const (
	bNone    = 0 // 00: not cached, the whole word is 0
	bClean   = 1 // 01: cached, identical to backing
	bDirty   = 2 // 10: cached and modified, not yet written to backing
	bInvalid = 3 // 11: never written; one flipped bit does not make bClean of bDirty
)

const sumMask = ^uint32(3)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// dataCRC is the part of a block's checksum that only needs the data.
func dataCRC(data []byte) uint32 { return crc32.Checksum(data, castagnoli) }

// blockSum returns the checksum bits of the word of block b, with n bytes
// of data, in the file with generation gen. crc is the dataCRC of the data.
func blockSum(crc uint32, gen uint64, b, n int64) uint32 {
	var t [24]byte
	le := binary.LittleEndian
	le.PutUint64(t[0:], gen)
	le.PutUint64(t[8:], uint64(b))
	le.PutUint64(t[16:], uint64(n))
	if s := crc32.Update(crc, castagnoli, t[:]) & sumMask; s != 0 {
		return s
	}
	return 4 // 0 is "not made yet"
}

func wordState(w uint32) int { return int(w & 3) }

func hasSum(w uint32) bool { return w&sumMask != 0 }

func isCached(w uint32) bool { return w&3 == bClean || w&3 == bDirty }

// impossible reports whether cachefs never writes the word w.
func impossible(w uint32) bool { return w&3 == bInvalid || w&3 == bNone && w != 0 }

func wordAt(words []uint32, b int64) uint32 {
	if b >= int64(len(words)) {
		return 0
	}
	return words[b]
}

// hasState reports whether a block has state v.
func hasState(words []uint32, v int) bool {
	return slices.ContainsFunc(words, func(w uint32) bool { return wordState(w) == v })
}

// wordHash is what the word w of block b adds (xor) to the checksum of all
// words, which is in the header (metaHdr.wsum). So that can follow each
// change of a word without looking at the others. Any other w gives another
// hash, and 0 gives 0.
func wordHash(b int64, w uint32) uint32 {
	mix := func(x uint32) uint32 {
		x = (x ^ uint32(b)*0x9e3779b1) * 0x85ebca77
		return bits.RotateLeft32(x, 15) * 0xc2b2ae3d
	}
	return mix(w) ^ mix(0)
}

func hashWords(words []uint32) (h uint32) {
	for b, w := range words {
		if w != 0 {
			h ^= wordHash(int64(b), w)
		}
	}
	return h
}

// bitset is a set of block numbers.
type bitset []uint64

func (s bitset) has(b int64) bool { return b/64 < int64(len(s)) && s[b/64]>>(b%64)&1 != 0 }

func (s *bitset) add(b int64) {
	if n := b/64 + 1 - int64(len(*s)); n > 0 {
		*s = append(*s, make([]uint64, n)...)
	}
	(*s)[b/64] |= 1 << (b % 64)
}

func (s bitset) remove(b int64) {
	if b/64 < int64(len(s)) {
		s[b/64] &^= 1 << (b % 64)
	}
}

// blockLen returns the number of bytes of block b in a file of the given
// size.
func (fs *FS) blockLen(b, size int64) int64 { return max(min(fs.bs, size-b*fs.bs), 0) }

// changedLocked notes that a client changed the data of block b. Caller
// holds st.mu.
func (st *fileState) changedLocked(b int64) {
	st.setWord(b, bDirty)
	st.verSeq++
	st.blockVer[b] = st.verSeq
	st.checked.add(b)
	st.unsummed[b] = struct{}{}
}

// resetSumLocked forgets the checksum of block b, whose length changed.
// Caller holds st.mu, and has made sure that the data was right.
func (st *fileState) resetSumLocked(b int64) {
	if w := st.word(b); isCached(w) {
		st.setWord(b, w&3)
		st.checked.add(b)
		st.unsummed[b] = struct{}{}
	}
}

// uncheckedLocked reports whether block b has a checksum that its data was
// not compared with since the file was loaded. Caller holds st.mu.
func (st *fileState) uncheckedLocked(b int64) bool {
	w := st.word(b)
	return isCached(w) && hasSum(w) && !st.checked.has(b)
}

// sumRun is how many bytes are compared with their checksums at a time, or
// one block if that is more.
const sumRun = 1 << 20

func (fs *FS) runBlocks() int64 { return max(sumRun/fs.bs, 1) }

// sumPiece is how much is read at a time to make a checksum: with pieces
// that fit in the cache of the CPU it takes half the time.
const sumPiece = 128 << 10

var sumBufs = sync.Pool{New: func() any { return new([sumPiece]byte) }}

// blockCRCs reads the blocks [b0, b1) of a file of the given size. It
// returns the dataCRC of each, and which could be read in full.
func (st *fileState) blockCRCs(b0, b1, size int64) (crcs []uint32, ok []bool) {
	fs := st.fs
	buf := sumBufs.Get().(*[sumPiece]byte)
	defer sumBufs.Put(buf)
	crcs, ok = make([]uint32, b1-b0), make([]bool, b1-b0)
	end := min(b1*fs.bs, size)
	var data []byte // read, but not in a sum yet
	var at int64    // the offset of data
	for i := range crcs {
		off := (b0 + int64(i)) * fs.bs
		left := fs.blockLen(b0+int64(i), size)
		if off != at {
			data, at = nil, off // the block before it could not be read
		}
		for left > 0 {
			if len(data) == 0 {
				n, err := unix.Pread(st.fd, buf[:min(sumPiece, end-at)], at)
				if err != nil || n == 0 {
					break
				}
				data = buf[:n]
			}
			n := min(left, int64(len(data)))
			crcs[i] = crc32.Update(crcs[i], castagnoli, data[:n])
			data, at, left = data[n:], at+n, left-n
		}
		ok[i] = left == 0
	}
	return crcs, ok
}

// makeSums makes the checksums of the blocks that were written since the
// file was loaded. Without all it leaves out those written since the last
// call: they may well be written again soon. The data is read without
// st.mu, so writers do not wait.
func (st *fileState) makeSums(all bool) {
	fs := st.fs
	type block struct {
		b   int64
		ver uint64
	}
	st.mu.Lock()
	quiet := st.quietSeq
	st.quietSeq = st.verSeq
	if len(st.unsummed) == 0 || st.removed || st.gonePend {
		st.mu.Unlock()
		return
	}
	var todo []block
	for b := range st.unsummed {
		if v := st.blockVer[b]; all || v <= quiet {
			todo = append(todo, block{b, v})
		}
	}
	size, evicted := st.sizeLocked(), st.evictGen
	st.mu.Unlock()
	slices.SortFunc(todo, func(x, y block) int { return int(x.b - y.b) })
	for len(todo) > 0 {
		n := 1
		for n < len(todo) && todo[n].b == todo[0].b+int64(n) && int64(n) < fs.runBlocks() {
			n++
		}
		run := todo[:n]
		todo = todo[n:]
		crcs, ok := st.blockCRCs(run[0].b, run[0].b+int64(n), size)
		st.mu.Lock()
		now := st.sizeLocked()
		for i, x := range run {
			w, l := st.word(x.b), fs.blockLen(x.b, size)
			switch {
			case !isCached(w) || hasSum(w):
				delete(st.unsummed, x.b)
			case st.blockVer[x.b] != x.ver || st.evictGen != evicted || fs.blockLen(x.b, now) != l:
				// Changed meanwhile: next time.
			case !ok[i]:
				fs.log.Printf("the cached data of inode %d cannot be read at %d: no checksum", st.ino, x.b*fs.bs)
				delete(st.unsummed, x.b)
			default:
				st.setWord(x.b, w|blockSum(crcs[i], st.gen, x.b, l))
				st.checked.add(x.b)
				delete(st.unsummed, x.b)
			}
		}
		st.mu.Unlock()
	}
}

// checkRange compares the cached blocks of [off, end) with their checksums,
// if that was not done since the file was loaded. Clean blocks that are
// wrong are dropped, so they are fetched again: evictedSinceLocked tells.
// A changed block that is wrong is an error, and holds all pending changes.
func (st *fileState) checkRange(off, end int64) syscall.Errno {
	return st.checkBlocks(off/st.fs.bs, (end-1)/st.fs.bs+1, false)
}

// sumAhead is how far ahead of a sequential reader the checksums are
// compared.
const sumAhead = 4 * sumRun

// checkAhead is called after a client read of [off, end). If the file is
// read sequentially, the blocks after it are compared with their checksums
// in the background, so that the reader does not wait for that.
func (st *fileState) checkAhead(off, end int64) {
	fs := st.fs
	b := (end-1)/fs.bs + 1
	st.mu.Lock()
	// The kernel sends the parts of its readahead in any order.
	if d := off - st.readTo; d < -sumRun || d > sumRun {
		st.readTo, st.readSeq = end, 0
	}
	st.readTo = max(st.readTo, end)
	st.readSeq += end - off
	start := st.readSeq >= sumRun && !st.ahead &&
		(st.uncheckedLocked(b) || st.uncheckedLocked(b+sumAhead/2/fs.bs))
	st.ahead = st.ahead || start
	st.mu.Unlock()
	if !start {
		return
	}
	done := func() {
		st.mu.Lock()
		st.ahead = false
		st.mu.Unlock()
	}
	if !fs.acquire(st) {
		done()
		return
	}
	if !fs.pf.addWorker() {
		done()
		fs.putState(st)
		return
	}
	go func() {
		defer fs.wg.Done()
		// The client read that needs a wrong block gets the error.
		st.checkBlocks(b, b+max(sumAhead/fs.bs, 1), false)
		done()
		fs.putState(st)
	}()
}

// checkBlocks is checkRange for the blocks [b0, b1). With accept, only
// changed blocks are looked at, and those that are wrong lose their sum: the
// user wants them as they are.
func (st *fileState) checkBlocks(b0, b1 int64, accept bool) (errno syscall.Errno) {
	fs := st.fs
	todo := func(b int64) bool {
		return st.uncheckedLocked(b) && (!accept || wordState(st.word(b)) == bDirty)
	}
	fits := func(crc uint32, ok bool, b, size int64) bool {
		return ok && blockSum(crc, st.gen, b, fs.blockLen(b, size)) == st.word(b)&sumMask
	}
	for {
		st.mu.Lock()
		b1 = min(b1, int64(len(st.words)))
		for b0 < b1 && !todo(b0) {
			b0++
		}
		if b0 >= b1 || st.removed {
			st.mu.Unlock()
			return errno
		}
		if c := st.checking[b0]; c != nil {
			st.mu.Unlock()
			<-c // another reader does it
			continue
		}
		c := make(chan struct{})
		n := b0
		for ; n < b1 && n < b0+fs.runBlocks() && todo(n) && st.checking[n] == nil; n++ {
			st.checking[n] = c
		}
		size := st.sizeLocked()
		st.mu.Unlock()

		crcs, ok := st.blockCRCs(b0, n, size)

		var dropped, bad []int64
		known := true // the bad ones were logged before
		st.mu.Lock()
		for i, crc := range crcs {
			b := b0 + int64(i)
			delete(st.checking, b)
			if st.removed || !todo(b) {
				continue // evicted or written
			}
			good := fits(crc, ok[i], b, size)
			if !good {
				// It may have changed while it was read.
				now := st.sizeLocked()
				crcs, ok := st.blockCRCs(b, b+1, now)
				good = fits(crcs[0], ok[0], b, now)
			}
			switch {
			case good:
				st.checked.add(b)
			case accept:
				st.resetSumLocked(b)
				delete(st.bad, b)
				bad = append(bad, b)
			case wordState(st.word(b)) == bClean && b*fs.bs < st.backingSize:
				dropped = append(dropped, b)
			default:
				known = known && st.bad[b]
				st.bad[b] = true
				bad = append(bad, b)
			}
		}
		if len(dropped) > 0 {
			st.dropLocked(dropped)
		}
		close(c)
		st.mu.Unlock()
		if len(dropped) > 0 {
			st.logSums("dropped, it is fetched again", dropped)
		}
		switch {
		case len(bad) == 0:
		case accept:
			st.logSums("written to backing as it is", bad)
		default:
			st.badChange(bad[0], known)
			errno = syscall.EIO
		}
		b0 = n
	}
}

// dropLocked removes the clean blocks from the cache because their data is
// wrong. Caller holds st.mu.
func (st *fileState) dropLocked(blocks []int64) {
	fs := st.fs
	for _, b := range blocks {
		st.setWord(b, 0)
	}
	st.evictGen++
	for _, b := range blocks {
		st.evictedAt[b/fs.lru.extBlocks] = st.evictGen
	}
	// As in evictExtent.
	if err := st.beginPunchLocked(); err != nil {
		fs.log.Printf("drop damaged blocks of ino %d: %v", st.ino, err)
	}
	defer st.endPunchLocked()
	defer st.keepMtimeLocked()()
	for _, b := range blocks {
		if testHookPunch != nil {
			testHookPunch(st, b)
		}
		st.zeroLocked(b)
	}
	st.metaDirty = true // it notes the ctime of the data
}

// zeroLocked makes block b read as zeros. What lies beyond backingSize is
// not fetched again. Caller holds st.mu.
func (st *fileState) zeroLocked(b int64) {
	bs := st.fs.bs
	if unix.Fallocate(st.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, b*bs, bs) == nil {
		return
	}
	if _, err := unix.Pwrite(st.fd, make([]byte, st.fs.blockLen(b, st.sizeLocked())), b*bs); err != nil {
		st.fs.log.Printf("clear ino %d block %d: %v", st.ino, b, err)
	}
}

// logSums logs blocks that do not fit their checksum, and what is done.
func (st *fileState) logSums(what string, blocks []int64) {
	fs := st.fs
	k := int64(len(blocks))
	switch n := fs.sumErrors.Add(k); {
	case n <= maxLogged:
		fs.log.Printf("checksum: the cached data at %s is wrong: %s: %s", fs.blockList(blocks), what, st.nameForLog())
	case n-k <= maxLogged:
		fs.log.Printf("checksum: more blocks are wrong, they are not logged any more (checksum_errors in the status has the number)")
	}
}

// blockList names blocks by their offset, for a message.
func (fs *FS) blockList(blocks []int64) string {
	s := fmt.Sprint(blocks[0] * fs.bs)
	if n := len(blocks) - 1; n > 0 {
		s += fmt.Sprintf(" (and %d more blocks)", n)
	}
	return s
}

func (st *fileState) nameForLog() string {
	if p, ok := st.rel(); ok {
		return logName(p)
	}
	return fmt.Sprintf("inode %d", st.ino)
}

// badChange notes that changed block b is wrong, unless that is known, and
// holds all pending changes.
func (st *fileState) badChange(b int64, known bool) {
	if !known {
		st.logSums("it is a change, and the cache is damaged", []int64{b})
	}
	st.fs.badMu.Lock()
	st.fs.badFiles[st.ino] = true
	st.fs.badMu.Unlock()
	st.fs.holdNow(fmt.Sprintf("changed data does not fit its checksum (at %d of %s)", b*st.fs.bs, st.nameForLog()))
}

// acceptDamage is called when the user wants the pending changes to be
// written although some are damaged.
func (fs *FS) acceptDamage() {
	accept := func(ino, gen uint64) {
		if st := fs.stateByIno(ino, gen); st != nil {
			st.mu.Lock()
			n := int64(len(st.words))
			st.mu.Unlock()
			st.checkBlocks(0, n, true)
			// Or the next mount finds the old sums if we are killed.
			st.mu.Lock()
			if err := st.persistLocked(true); err != nil {
				fs.log.Printf("persist meta of ino %d: %v", st.ino, err)
			}
			st.mu.Unlock()
			fs.putState(st)
		}
	}
	for _, r := range fs.j.dataRecords() {
		accept(r.Ino, r.Gen)
	}
	// And changes without a record: their backing file was gone.
	fs.badMu.Lock()
	inos := fs.badFiles
	fs.badFiles = map[uint64]bool{}
	fs.badMu.Unlock()
	for ino := range inos {
		accept(ino, 0)
	}
}
