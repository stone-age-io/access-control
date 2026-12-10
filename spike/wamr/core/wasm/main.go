//go:build wasm || tinygo.wasm

// Command wasm exports the core to a WebAssembly host: wazero on a PC, WAMR on
// the ESP32-S3.
//
// The host and the module share one fixed buffer. The host writes the input
// into it and calls an export with the lengths. Decide writes its reason back
// into the same buffer.
//
// The credential and user records live in a log file the host keeps (on the
// board, in LittleFS in internal flash). The module owns the log's format and
// its index; the host only provides two files, through five imports in "env".
// File 0 is the log. File 1 is where a compaction writes the new log.
//
//	file_size(id) i32                          the file's length, or -1
//	file_read(id, off i32, dst, len i32) i32   read at off; a short count is the end
//	file_append(id, src, len i32) i32          append; 0, or -1 on failure
//	file_truncate(id, size i32) i32            cut the file; 0, or -1 on failure
//	file_replace() i32                         make file 1 the log, atomically, and
//	                                           leave file 1 empty; 0, or -1 on failure
//
// Build for the board with spike/wamr/build-tinygo.ps1, which runs:
//
//	tinygo build -o core.wasm -target=wasm-unknown -no-debug -gc=precise ./spike/wamr/core/wasm
//
// Build with standard Go, to check the same source under wazero:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o core-go.wasm ./spike/wamr/core/wasm
package main

import (
	"errors"
	"runtime"
	"time"
	"unsafe"

	"github.com/stone-age-io/access-control/spike/wamr/core"
	"github.com/stone-age-io/access-control/spike/wamr/logstore"
)

// maxKeys is the store's capacity: 32,768 cardholders with one credential each.
// The index for it takes 1 MB, allocated once at boot.
const maxKeys = 1 << 16

var (
	buf   [64 << 10]byte // shared with the host
	store *core.Store
	log   *logstore.Store
)

func main() {}

//go:wasmimport env file_size
func fileSize(id int32) int32

//go:wasmimport env file_read
func fileRead(id, off int32, dst unsafe.Pointer, n int32) int32

//go:wasmimport env file_append
func fileAppend(id int32, src unsafe.Pointer, n int32) int32

//go:wasmimport env file_truncate
func fileTruncate(id, size int32) int32

//go:wasmimport env file_replace
func fileReplace() int32

var errHost = errors.New("host file call failed")

// hostFile is one of the host's files, through the imports.
type hostFile int32

const (
	logFile  hostFile = 0
	nextFile hostFile = 1
)

func (f hostFile) Size() (int64, error) {
	n := fileSize(int32(f))
	if n < 0 {
		return 0, errHost
	}
	return int64(n), nil
}

func (f hostFile) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n := fileRead(int32(f), int32(off), unsafe.Pointer(&p[0]), int32(len(p)))
	if n < 0 {
		return 0, errHost
	}
	return int(n), nil
}

func (f hostFile) Append(p []byte) error {
	if fileAppend(int32(f), unsafe.Pointer(&p[0]), int32(len(p))) != 0 {
		return errHost
	}
	return nil
}

func (f hostFile) Truncate(size int64) error {
	if fileTruncate(int32(f), int32(size)) != 0 {
		return errHost
	}
	return nil
}

// get reads a record for the core. A record the log cannot read is absent,
// which denies.
func get(key string) ([]byte, bool) {
	v, ok, err := log.Get(key)
	return v, ok && err == nil
}

// open reads the log, cutting off any torn tail, builds its index, and replays
// the policy graph into memory. Call it once, before anything else. It returns
// how many keys the log holds, or -1 when the log cannot be read.
//
//go:wasmexport open
func open() int32 {
	store = core.New(get)
	l, _, err := logstore.Open(logFile, maxKeys, func(key string, value []byte, deleted bool) {
		if !deleted && core.InMemory(key) {
			store.Apply(key, value) // the graph has no deletes yet: see the README
		}
	})
	if err != nil {
		store = nil
		return -1
	}
	log = l
	return int32(log.Len())
}

// bufPtr returns the buffer's address in linear memory.
//
//go:wasmexport buf_ptr
func bufPtr() uint32 { return uint32(uintptr(unsafe.Pointer(&buf[0]))) }

// bufSize returns the buffer's length, so the host never writes past it.
//
//go:wasmexport buf_size
func bufSize() uint32 { return uint32(len(buf)) }

// What apply did with a record.
const (
	applyFailed    = -2 // the log could not be written: the store is behind
	applyRefused   = -1 // malformed: nothing changed
	applyWritten   = 1  // appended to the log
	applyUnchanged = 2  // the log already held exactly this
	applyRemoved   = 3  // the key is deleted from the log
)

// apply takes the record whose key and value lie back to back in the buffer
// and returns what it did with it (see the apply constants).
//
//go:wasmexport apply
func apply(keyLen, valLen uint32) int32 {
	if store == nil || uint64(keyLen)+uint64(valLen) > uint64(len(buf)) {
		return applyRefused
	}
	key := string(buf[:keyLen])
	val := buf[keyLen : keyLen+valLen]
	switch store.Apply(key, val) {
	case core.Persist:
		wrote, err := log.Put(key, val)
		switch {
		case err != nil:
			return applyFailed
		case wrote:
			return applyWritten
		}
		return applyUnchanged
	case core.Remove:
		if log.Delete(key) != nil {
			return applyFailed
		}
		return applyRemoved
	}
	return applyRefused
}

// decide decides the tap whose credential and portal lie back to back in the
// buffer, at unix seconds UTC. It writes the reason to the start of the buffer
// and returns its length. A reason starting "allow" is a grant.
//
//go:wasmexport decide
func decide(credLen, portalLen uint32, unix int64) uint32 {
	if store == nil || uint64(credLen)+uint64(portalLen) > uint64(len(buf)) {
		return 0
	}
	cred := string(buf[:credLen])
	portal := string(buf[credLen : credLen+portalLen])
	d := store.Decide(cred, portal, time.Unix(unix, 0))
	return uint32(copy(buf[:], d.Reason))
}

// heapBytes runs a GC and returns the heap still in use, in bytes.
//
//go:wasmexport heap_bytes
func heapBytes() uint32 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return uint32(m.HeapAlloc)
}

// logDead returns how many bytes of the log are records a later one
// replaced: what compacting it would win back.
//
//go:wasmexport log_dead
func logDead() uint32 {
	if log == nil {
		return 0
	}
	return uint32(log.Dead())
}

// compact rewrites the log without its dead records, if enough of it is dead
// (or always, when force is 1). Call it when the controller is idle, such as
// after a sync: it reads and writes every live record. It returns 1 when it
// compacted, 0 when it was not worth it, and -1 when it failed, after which
// the store carries on from whichever log the host kept.
//
//go:wasmexport compact
func compact(force int32) int32 {
	if log == nil {
		return -1
	}
	did, err := log.Compact(nextFile, func() error {
		if fileReplace() != 0 {
			return errHost
		}
		return nil
	}, force != 0)
	switch {
	case err != nil:
		return -1
	case did:
		return 1
	}
	return 0
}
