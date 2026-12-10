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

// Store is an open log and its index.
type Store struct {
	f     File
	size  int64  // the log's length: where the next record goes
	slots []slot // open addressing; at most half full
	used  int    // slots in use, deleted keys included
	max   int    // the most slots that may be used
	live  int    // keys whose latest record is not a delete
	dead  int64  // bytes of records that a later record replaced
	rec   []byte // the last record read; Get's result points into it
	out   []byte // the record being appended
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
	s := &Store{f: f, slots: make([]slot, n), max: maxKeys}
	cut, err := s.load(size, each)
	if err != nil {
		return nil, 0, err
	}
	return s, cut, nil
}

// load reads a log of size bytes into an empty index, as Open describes, and
// returns how many bytes of torn tail it cut.
func (s *Store) load(size int64, each func(key string, value []byte, deleted bool)) (int64, error) {
	for s.size < size {
		k, v, del, n, err := s.read(s.size)
		if err == errTorn {
			break
		}
		if err != nil {
			return 0, err
		}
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

// Compact copies the live records to next and, when they are all there, calls
// replace, which must make next the log in one atomic step (on LittleFS, an
// fsync and a rename). Then it rebuilds the index from the new log, which also
// frees the index slots of deleted keys.
//
// It does nothing, and returns false, when the dead bytes are under the
// threshold, unless force is set. A power cut before replace leaves the old
// log as it was; one during replace leaves the old log or the new one.
// It needs flash for a second copy of the live records while it runs.
func (s *Store) Compact(next File, replace func() error, force bool) (bool, error) {
	if !force && s.dead < s.compactAt() {
		return false, nil
	}
	if err := next.Truncate(0); err != nil {
		return false, err
	}
	for _, sl := range s.slots {
		if sl.off == 0 {
			continue
		}
		if _, _, del, _, err := s.read(int64(sl.off - 1)); err != nil {
			return false, err
		} else if del {
			continue
		}
		if err := next.Append(s.rec); err != nil {
			return false, err
		}
	}
	// Whether replace worked or not, the index is rebuilt from what the log
	// now is: on failure, the host may not know which file won.
	replaced := replace()
	size, err := s.f.Size()
	if err != nil {
		return false, err
	}
	clear(s.slots)
	s.size, s.used, s.live, s.dead = 0, 0, 0, 0
	if _, err := s.load(size, nil); err != nil {
		return false, err
	}
	return replaced == nil, replaced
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
	s.slots[i] = slot{hash: h, off: off + 1}
}

// lookup finds key's slot. When found, s.rec holds the key's latest record.
// When not, i is the empty slot where the key would go.
func (s *Store) lookup(key string, h uint32) (i int, found bool, err error) {
	mask := len(s.slots) - 1
	for i = int(h) & mask; ; i = (i + 1) & mask {
		sl := s.slots[i]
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
	klen := int(binary.LittleEndian.Uint16(s.rec[4:]))
	vlen := int(binary.LittleEndian.Uint16(s.rec[6:]))
	if vlen == deleted {
		vlen = 0
	}
	if klen == 0 || klen > MaxKey || vlen > MaxValue {
		return nil, nil, false, 0, errTorn
	}
	want := binary.LittleEndian.Uint32(s.rec)
	s.rec = grow(s.rec, header+klen+vlen)
	if got, err := s.f.ReadAt(s.rec[header:], off+header); err != nil {
		return nil, nil, false, 0, err
	} else if got < klen+vlen {
		return nil, nil, false, 0, errTorn
	}
	if crc32.ChecksumIEEE(s.rec[4:]) != want {
		return nil, nil, false, 0, errTorn
	}
	key, value, del = s.parse()
	return key, value, del, int64(len(s.rec)), nil
}

// parse splits s.rec, which read has checked, into its parts.
func (s *Store) parse() (key, value []byte, del bool) {
	klen := int(binary.LittleEndian.Uint16(s.rec[4:]))
	del = binary.LittleEndian.Uint16(s.rec[6:]) == deleted
	return s.rec[header : header+klen], s.rec[header+klen:], del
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
