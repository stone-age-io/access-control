// Package logstore keeps key-value records in one append-only file, with an
// index in memory. It is the controller's credential and user store: on the
// board the file is in LittleFS in internal flash.
//
// Every put or delete appends a record; nothing is rewritten in place, so a
// write never erases more than the flash it needs. Opening the store reads
// the file from the start and rebuilds the index. A record cut short by a
// power cut, or one that fails its checksum, ends the log: Open truncates the
// file there, and the records before it stand.
//
// A record on disk is:
//
//	crc32 (4 bytes, IEEE, over everything after it)
//	key length (2 bytes, little endian)
//	value length (2 bytes; 0xFFFF marks a delete, with no value)
//	key, value
//
// A changed or deleted key leaves its old record behind as dead bytes. Compact
// copies the live records to a second file and has the host rename it over
// the log.
package logstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
)

const (
	header   = 8
	deleted  = 0xFFFF
	MaxKey   = 255
	MaxValue = 4096
)

// File is the log file. The board's host provides it through WASM imports; a
// test can keep it in a byte slice.
type File interface {
	Size() (int64, error)
	ReadAt(p []byte, off int64) (int, error) // a short count means the log ended
	Append(p []byte) error
	Truncate(size int64) error
}

// ErrTooBig is returned for a key or value over MaxKey or MaxValue bytes.
var ErrTooBig = errors.New("logstore: key or value too big")

// ErrFull is returned for a new key when the store holds as many as it was
// opened for. Deleted keys count until the log is compacted.
var ErrFull = errors.New("logstore: full")

var errTorn = errors.New("logstore: record cut short or corrupt")

// slot is one index entry: a key's hash and where its latest record starts.
// off is the offset plus one, so the zero slot is empty.
type slot struct {
	hash, off uint32
}

// pageSlots is how many slots one page of the index holds: 4 KB.
//
// The index is many small allocations, not one of 1 MB, because of TinyGo's
// collector. It takes any word of static data that looks like a heap address
// for a pointer (the Unicode and timezone tables are full of them), and
// finds the object it points into by walking back to its start. In a 1 MB
// object that walk is up to 16,384 steps, for each such word, on every
// collection: 8 seconds on the board. In a page it is at most 64.
const pageSlots = 512

type page [pageSlots]slot

// Store is an open log and its index.
type Store struct {
	f     File
	size  int64   // the log's length: where the next record goes
	pages []*page // the slots, by page: open addressing, at most half full
	mask  int     // how many slots there are, less one; a power of two less one
	used  int     // slots in use, deleted keys included
	max   int     // the most slots that may be used
	live  int     // keys whose latest record is not a delete
	dead  int64   // bytes of records that a later record replaced
	rec   []byte  // the last record read; Get's result points into it
	out   []byte  // the record being appended

	compact *compaction // the compaction under way, if there is one
}

// Open reads the log and builds an index for up to maxKeys keys. The index is
// allocated once, here, and never grows: a store has a stated capacity, and a
// put past it fails with ErrFull rather than running the device out of memory.
//
// Open calls each, if it is not nil, for every record in the log, in order,
// replaced ones and deletes included, so a caller can rebuild what it keeps in
// memory. value is only good during the call. It returns how many bytes of torn or
// corrupt tail it cut off the file, which is 0 after a clean shutdown.
func Open(f File, maxKeys int, each func(key string, value []byte, deleted bool)) (*Store, int64, error) {
	size, err := f.Size()
	if err != nil {
		return nil, 0, err
	}
	n := 1
	for n < 2*maxKeys {
		n *= 2 // a power of two, at least twice maxKeys, so lookups stay short
	}
	s := &Store{f: f, pages: make([]*page, (n+pageSlots-1)/pageSlots), mask: n - 1, max: maxKeys}
	for i := range s.pages {
		s.pages[i] = new(page)
	}
	cut, err := s.load(size, each)
	if err != nil {
		return nil, 0, err
	}
	return s, cut, nil
}

// load reads a log of size bytes into an empty index, as Open describes, and
// returns how many bytes of torn tail it cut.
//
// It reads the log in windows, not record by record: on the board every read is
// a call out of the module and a seek in LittleFS, which costs far more than
// the bytes.
func (s *Store) load(size int64, each func(key string, value []byte, deleted bool)) (int64, error) {
	w := window{f: s.f, buf: make([]byte, windowSize)}
	for s.size < size {
		rec, err := w.record(s.size)
		if err == errTorn {
			break
		}
		if err != nil {
			return 0, err
		}
		n := int64(len(rec))
		k, v, del := parse(rec)
		key := string(k)
		if each != nil {
			each(key, v, del)
		}
		if err := s.index(key, uint32(s.size), del, n); err != nil {
			return 0, err
		}
		s.size += n
	}
	cut := size - s.size
	if cut > 0 {
		if err := s.f.Truncate(s.size); err != nil {
			return 0, err
		}
	}
	return cut, nil
}

// Get returns the value stored under key. The value is only good until the
// next call on the store.
func (s *Store) Get(key string) ([]byte, bool, error) {
	_, found, err := s.lookup(key, hash(key))
	if err != nil || !found {
		return nil, false, err
	}
	_, v, del := s.parse()
	if del {
		return nil, false, nil
	}
	return v, true, nil
}

// Put stores value under key. It returns false, and writes nothing, when the
// key already holds exactly these bytes: a reconnect re-delivers every key,
// and rewriting them all would wear the flash for nothing.
func (s *Store) Put(key string, value []byte) (bool, error) {
	if len(key) == 0 || len(key) > MaxKey || len(value) > MaxValue {
		return false, ErrTooBig
	}
	h := hash(key)
	i, found, err := s.lookup(key, h)
	if err != nil {
		return false, err
	}
	if found {
		if _, v, del := s.parse(); !del && bytes.Equal(v, value) {
			return false, nil
		}
	}
	if !found && s.used >= s.max {
		return false, ErrFull
	}
	off, n, err := s.append(key, value, false)
	if err != nil {
		return false, err
	}
	s.set(i, h, off, found, false, n)
	return true, nil
}

// Delete removes key, if it is there.
func (s *Store) Delete(key string) error {
	h := hash(key)
	i, found, err := s.lookup(key, h)
	if err != nil || !found {
		return err
	}
	if _, _, del := s.parse(); del {
		return nil
	}
	off, n, err := s.append(key, nil, true)
	if err != nil {
		return err
	}
	s.set(i, h, off, true, true, n)
	return nil
}

// Len returns how many keys the store holds.
func (s *Store) Len() int { return s.live }

// Size returns the log's length in bytes.
func (s *Store) Size() int64 { return s.size }

// Dead returns how many bytes of the log are records a later one replaced:
// what compacting would win back.
func (s *Store) Dead() int64 { return s.dead }

// compactAt is how many dead bytes make compacting worth the flash it costs:
// at least 64 KB, and half what the live records take. So the log stays under
// 1.5 times its live records, and a compaction (which needs room for one more
// copy of them) under 2.5 times.
func (s *Store) compactAt() int64 { return max(64<<10, (s.size-s.dead)/2) }

// compaction is one under way: next is the new log, an ordinary store, and at
// is how far through the old log the copy has come.
type compaction struct {
	next *Store
	from window
	at   int64
}

// StartCompact begins copying the live records to next, which it empties
// first. CompactStep does the work. It returns false, and does nothing, when
// the dead bytes are under the threshold, unless force is set.
//
// Until the last step the old log is the store: reads and writes carry on as
// usual, and a power cut loses only the copy. It needs flash for a second
// copy of the live records, and memory for a second index.
func (s *Store) StartCompact(next File, force bool) (bool, error) {
	if !force && s.dead < s.compactAt() {
		return false, nil
	}
	if err := next.Truncate(0); err != nil {
		return false, err
	}
	n, _, err := Open(next, s.max, nil)
	if err != nil {
		return false, err
	}
	s.compact = &compaction{next: n, from: window{f: s.f, buf: make([]byte, windowSize)}}
	return true, nil
}

// CompactStep moves a compaction on by up to n records of the old log, and
// returns true when there is no more to do. It walks the log in order, so
// anything written since the start is still ahead of it and gets copied too.
//
// When it reaches the end it calls replace, which must make next the log in one
// atomic step (on LittleFS, an fsync and a rename), and the new store takes
// over. After an error the compaction is off and the old log stands.
func (s *Store) CompactStep(n int, replace func() error) (bool, error) {
	c := s.compact
	if c == nil {
		return true, nil
	}
	for ; n > 0 && c.at < s.size; n-- {
		size, err := s.copyRecord(c)
		if err != nil {
			s.compact = nil
			return false, err
		}
		c.at += size
	}
	if c.at < s.size {
		return false, nil
	}
	s.compact = nil
	if err := replace(); err != nil {
		return false, err
	}
	f := s.f
	*s = *c.next
	s.f = f // the file the new log now is
	return true, nil
}

// copyRecord copies the record at c.at to the new log, if it is still its
// key's latest, and returns its length.
func (s *Store) copyRecord(c *compaction) (int64, error) {
	rec, err := c.from.record(c.at)
	if err != nil {
		return 0, err
	}
	k, v, del := parse(rec)
	key := string(k)
	i, found, err := s.lookup(key, hash(key))
	if err != nil {
		return 0, err
	}
	latest := found && int64(s.slot(i).off-1) == c.at
	switch {
	case !latest:
	case del:
		err = c.next.Delete(key) // it may have been copied before it was deleted
	default:
		_, err = c.next.Put(key, v)
	}
	return int64(len(rec)), err
}

// index adds a record found while opening the log.
func (s *Store) index(key string, off uint32, del bool, n int64) error {
	h := hash(key)
	i, found, err := s.lookup(key, h)
	if err != nil {
		return err
	}
	if !found && del {
		s.dead += n // a delete of a key the log never held: nothing to point at
		return nil
	}
	if !found && s.used >= s.max {
		return ErrFull
	}
	s.set(i, h, off, found, del, n)
	return nil
}

// set points slot i at the record just written or read at off, which is n
// bytes long, and keeps the counts. found says whether i already held the key;
// if it did, the record it pointed at is now dead, and s.rec still holds it.
func (s *Store) set(i int, h, off uint32, found, del bool, n int64) {
	wasLive := false
	if found {
		_, _, oldDel := s.parse()
		wasLive = !oldDel
		if wasLive {
			s.dead += int64(len(s.rec)) // a delete record was counted when it landed
		}
	} else {
		s.used++
	}
	if del {
		s.dead += n // a delete record is dead the moment it lands
	}
	switch {
	case wasLive && del:
		s.live--
	case !wasLive && !del:
		s.live++
	}
	*s.slot(i) = slot{hash: h, off: off + 1}
}

// slot returns slot i.
func (s *Store) slot(i int) *slot { return &s.pages[i/pageSlots][i%pageSlots] }

// lookup finds key's slot. When found, s.rec holds the key's latest record.
// When not, i is the empty slot where the key would go.
func (s *Store) lookup(key string, h uint32) (i int, found bool, err error) {
	for i = int(h) & s.mask; ; i = (i + 1) & s.mask {
		sl := s.slot(i)
		if sl.off == 0 {
			return i, false, nil
		}
		if sl.hash != h {
			continue
		}
		k, _, _, _, err := s.read(int64(sl.off - 1))
		if err != nil {
			return i, false, err // the index points at it, so the log is broken
		}
		if string(k) == key {
			return i, true, nil
		}
	}
}

// read reads the record at off into s.rec and returns its parts and length.
// A short read or a bad checksum is errTorn.
func (s *Store) read(off int64) (key, value []byte, del bool, n int64, err error) {
	s.rec = grow(s.rec, header)
	if got, err := s.f.ReadAt(s.rec, off); err != nil {
		return nil, nil, false, 0, err
	} else if got < header {
		return nil, nil, false, 0, errTorn
	}
	size, err := recordSize(s.rec)
	if err != nil {
		return nil, nil, false, 0, err
	}
	s.rec = grow(s.rec, size)
	if got, err := s.f.ReadAt(s.rec[header:], off+header); err != nil {
		return nil, nil, false, 0, err
	} else if got < size-header {
		return nil, nil, false, 0, errTorn
	}
	if !intact(s.rec) {
		return nil, nil, false, 0, errTorn
	}
	key, value, del = s.parse()
	return key, value, del, int64(len(s.rec)), nil
}

// parse splits s.rec, which read has checked, into its parts.
func (s *Store) parse() (key, value []byte, del bool) { return parse(s.rec) }

// parse splits a whole, checked record into its parts.
func parse(rec []byte) (key, value []byte, del bool) {
	klen := int(binary.LittleEndian.Uint16(rec[4:]))
	del = binary.LittleEndian.Uint16(rec[6:]) == deleted
	return rec[header : header+klen], rec[header+klen:], del
}

// recordSize returns the length of the record that starts with head, or errTorn
// when head cannot start one.
func recordSize(head []byte) (int, error) {
	klen := int(binary.LittleEndian.Uint16(head[4:]))
	vlen := int(binary.LittleEndian.Uint16(head[6:]))
	if vlen == deleted {
		vlen = 0
	}
	if klen == 0 || klen > MaxKey || vlen > MaxValue {
		return 0, errTorn
	}
	return header + klen + vlen, nil
}

// intact reports whether a whole record matches its checksum.
func intact(rec []byte) bool {
	return crc32.ChecksumIEEE(rec[4:]) == binary.LittleEndian.Uint32(rec)
}

// windowSize is how much of the log load reads at a time. It must hold the
// biggest record, header+MaxKey+MaxValue.
const windowSize = 16 << 10

// window reads a file front to back, a large piece at a time.
type window struct {
	f   File
	buf []byte
	off int64 // where in the file buf starts
	n   int   // how many bytes of buf are the file's
}

// record returns the whole, checked record at off, or errTorn. The record is
// only good until the next call.
func (w *window) record(off int64) ([]byte, error) {
	head, err := w.at(off, header)
	if err != nil {
		return nil, err
	}
	size, err := recordSize(head)
	if err != nil {
		return nil, err
	}
	rec, err := w.at(off, size)
	if err != nil {
		return nil, err
	}
	if !intact(rec) {
		return nil, errTorn
	}
	return rec, nil
}

// at returns the n bytes at off, or errTorn when the file ends before them.
func (w *window) at(off int64, n int) ([]byte, error) {
	if off < w.off || off+int64(n) > w.off+int64(w.n) {
		got, err := w.f.ReadAt(w.buf, off)
		if err != nil {
			return nil, err
		}
		w.off, w.n = off, got
		if got < n {
			return nil, errTorn
		}
	}
	i := int(off - w.off)
	return w.buf[i : i+n : i+n], nil
}

// append writes one record at the end of the log and returns where it starts.
func (s *Store) append(key string, value []byte, del bool) (uint32, int64, error) {
	s.out = grow(s.out, header+len(key)+len(value))
	vlen := uint16(len(value))
	if del {
		vlen = deleted
	}
	binary.LittleEndian.PutUint16(s.out[4:], uint16(len(key)))
	binary.LittleEndian.PutUint16(s.out[6:], vlen)
	copy(s.out[header:], key)
	copy(s.out[header+len(key):], value)
	binary.LittleEndian.PutUint32(s.out, crc32.ChecksumIEEE(s.out[4:]))
	if err := s.f.Append(s.out); err != nil {
		return 0, 0, err
	}
	off := s.size
	s.size += int64(len(s.out))
	return uint32(off), int64(len(s.out)), nil
}

// grow returns b resized to n bytes, keeping its contents.
func grow(b []byte, n int) []byte {
	if cap(b) < n {
		nb := make([]byte, n)
		copy(nb, b)
		return nb
	}
	return b[:n]
}

// hash is FNV-1a.
func hash(key string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h = (h ^ uint32(key[i])) * 16777619
	}
	return h
}
