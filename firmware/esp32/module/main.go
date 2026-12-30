//go:build wasm || tinygo.wasm

// Command module exports the board's controller to a WebAssembly host: WAMR on
// the ESP32-S3, and wazero on a PC, which checks this same module.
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
// The controller itself is package board. After open, the host calls start,
// then now before any of set_inputs, message and tick. What must be done comes
// back through the relay, publish and status imports, during the call.
//
// Build for the board with firmware/esp32/build-module.ps1.
//
// Build with standard Go, to check the same source under wazero:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o core-go.wasm ./firmware/esp32/module
package main

import (
	"bytes"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/stone-age-io/access-control/internal/board"
	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/logstore"
	"github.com/stone-age-io/access-control/internal/policykv"
	"github.com/stone-age-io/access-control/internal/report"
	"github.com/stone-age-io/access-control/internal/subjects"
	"github.com/stone-age-io/access-control/spike/wamr/events"
)

// maxKeys is the store's capacity: 32,768 cardholders with one credential each.
// The index for it takes 1 MB, allocated once at boot.
const maxKeys = 1 << 16

var (
	buf     [64 << 10]byte // shared with the host
	model   *core.Model
	records = &logRecords{}
	log     *logstore.Store
	ctl     *board.Board // the controller; nil until start
	site    *events.Site // for the conformance check's event lines
)

// syncedKey is the module's own record in the log: when a whole policy was last
// received, in unix seconds, then a space and the host's note.
const syncedKey = "_synced"

// formatKey is the log's record of which policykv.Format its records are in.
const formatKey = "_format"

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

// logRecords is the core's Records: the credentials and users in the log. It
// remembers what the last write did, so apply can tell the host.
type logRecords struct {
	wrote, deleted bool
	err            error
}

// Get reads a record. A record the log cannot read is absent, which denies.
func (r *logRecords) Get(key string) ([]byte, bool) {
	v, ok, err := log.Get(key)
	return v, ok && err == nil
}

func (r *logRecords) Put(key string, value []byte) error {
	r.wrote, r.err = log.Put(key, value)
	return r.err
}

func (r *logRecords) Delete(key string) error {
	r.deleted, r.err = true, log.Delete(key)
	return r.err
}

// open reads the log, cutting off any torn tail, builds its index, and replays
// the policy graph into memory. Call it once, before anything else. It returns
// how many keys the log holds, or -1 when the log cannot be read. A log in
// another policy format is emptied: NATS has the policy.
//
//go:wasmexport open
func open() int32 {
	format := []byte(strconv.Itoa(policykv.Format))
	n := replay()
	if n < 0 {
		return -1
	}
	if v, _, _ := log.Get(formatKey); bytes.Equal(v, format) {
		return n
	}
	if n > 0 {
		log, model, site = nil, nil, nil // room for the second index
		if logFile.Truncate(0) != nil || replay() < 0 {
			return -1
		}
	}
	if _, err := log.Put(formatKey, format); err != nil {
		return -1
	}
	return int32(log.Len())
}

// replay opens the log and builds what is kept in memory from it.
func replay() int32 {
	m := core.NewModelWith(records)
	l, _, err := logstore.Open(logFile, maxKeys, func(key string, value []byte, deleted bool) {
		switch {
		case key == syncedKey, key == formatKey:
		case !core.InMemory(key): // read from the log when a tap needs it
		case deleted:
			m.Remove(key)
		default:
			m.Apply(key, value)
		}
	})
	if err != nil {
		return -1
	}
	log, model, site = l, m, events.New(m)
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

// What apply and remove did with a record.
const (
	applyFailed    = -2 // the log could not be written: the store is behind
	applyRefused   = -1 // malformed, or an unknown key: nothing changed
	applyWritten   = 1  // appended to the log
	applyUnchanged = 2  // the log already held exactly this
	applyRemoved   = 3  // the key is deleted from the log
)

// apply takes the record whose key and value lie back to back in the buffer
// and returns what it did with it (see the apply constants). The model stores
// credentials and users in the log itself; apply logs the graph's records, so
// open can replay them.
//
//go:wasmexport apply
func apply(keyLen, valLen uint32) int32 {
	if model == nil || uint64(keyLen)+uint64(valLen) > uint64(len(buf)) {
		return applyRefused
	}
	key := string(buf[:keyLen])
	val := buf[keyLen : keyLen+valLen]
	// Nearly every record of a sync after a restart. Reading it is much quicker
	// than parsing it.
	if have, ok, err := log.Get(key); err == nil && ok && bytes.Equal(have, val) {
		return applyUnchanged
	}
	*records = logRecords{}
	ok, _ := model.Apply(key, val)
	switch {
	case records.err != nil:
		return applyFailed
	case records.deleted: // a credential whose dates do not parse: dropped
		return applyRemoved
	case !ok:
		return applyRefused
	case core.InMemory(key):
		if ctl != nil {
			ctl.Changed()
		}
		return logPut(key, val)
	case records.wrote:
		return applyWritten
	}
	return applyUnchanged
}

// remove deletes the record whose key is in the buffer: from the model and
// from the log.
//
//go:wasmexport remove
func remove(keyLen uint32) int32 {
	if model == nil || uint64(keyLen) > uint64(len(buf)) {
		return applyRefused
	}
	key := string(buf[:keyLen])
	*records = logRecords{}
	known, err := model.Remove(key)
	switch {
	case !known:
		return applyRefused
	case err != nil:
		return applyFailed
	case !core.InMemory(key):
		return applyRemoved
	}
	if ctl != nil {
		ctl.Changed()
	}
	if log.Delete(key) != nil {
		return applyFailed
	}
	return applyRemoved
}

func logPut(key string, val []byte) int32 {
	wrote, err := log.Put(key, val)
	switch {
	case err != nil:
		return applyFailed
	case wrote:
		return applyWritten
	}
	return applyUnchanged
}

// decide decides the tap whose credential and portal lie back to back in the
// buffer, at the portal's standing posture, at unix seconds UTC. It writes the
// reason to the start of the buffer and returns its length. A reason starting
// "allow" is a grant.
//
//go:wasmexport decide
func decide(credLen, portalLen uint32, unix int64) uint32 {
	if model == nil || uint64(credLen)+uint64(portalLen) > uint64(len(buf)) {
		return 0
	}
	cred := string(buf[:credLen])
	portal := string(buf[credLen : credLen+portalLen])
	p, _ := model.Portal(portal)
	d := model.Decide(p.Posture, cred, portal, time.Unix(unix, 0).UTC())
	return uint32(copy(buf[:], d.Reason))
}

// eventsReset starts the event lines over: every door, override and point
// fresh, as after a boot. The policy is kept.
//
//go:wasmexport events_reset
func eventsReset() {
	if model != nil {
		site = events.New(model)
	}
}

// event plays the event line in the buffer (see package events) and writes
// its result to the start of the buffer. It returns the result's length.
//
//go:wasmexport event
func event(n uint32) uint32 {
	if site == nil || n > uint32(len(buf)) {
		return 0
	}
	return uint32(copy(buf[:], site.Play(string(buf[:n]))))
}

// --- the controller (package board) ---

//go:wasmimport env relay_arm
func relayArm(relay, maglock int32) int32

//go:wasmimport env relay_disarm
func relayDisarm(relay int32)

//go:wasmimport env relay_pulse
func relayPulse(relay, seconds int32)

//go:wasmimport env relay_hold
func relayHold(relay, held int32)

//go:wasmimport env rs485_send
func rs485Send(frame unsafe.Pointer, n int32)

// publish sends a message. event is 1 for one that ACC_EVENTS stores, which must
// not be lost over an outage, nor stored twice.
//
//go:wasmimport env publish
func publish(subject unsafe.Pointer, subjectLen int32, data unsafe.Pointer, dataLen, event int32)

// status_put with no value deletes the key. It returns 0 if it was not sent.
//
//go:wasmimport env status_put
func statusPut(key unsafe.Pointer, keyLen int32, value unsafe.Pointer, valueLen int32) int32

// subscribe has the messages on a subject given to message.
//
//go:wasmimport env subscribe
func subscribe(subject unsafe.Pointer, n int32)

// health_subject says where health requests come.
//
//go:wasmimport env health_subject
func healthSubject(subject unsafe.Pointer, n int32)

// update_subject says where the order to install new firmware comes.
//
//go:wasmimport env update_subject
func updateSubject(subject unsafe.Pointer, n int32)

// health_reply is the answer to health, during that call.
//
//go:wasmimport env health_reply
func healthReply(data unsafe.Pointer, n int32)

//go:wasmimport env log
func hostLog(msg unsafe.Pointer, n int32)

// shell is the board's Shell, through the imports.
type shell struct{}

func (shell) Arm(relay int, maglock bool) bool { return relayArm(int32(relay), flag(maglock)) != 0 }
func (shell) Disarm(relay int)                 { relayDisarm(int32(relay)) }
func (shell) Pulse(relay, seconds int)         { relayPulse(int32(relay), int32(seconds)) }
func (shell) Hold(relay int, held bool)        { relayHold(int32(relay), flag(held)) }

func (shell) SendRS485(frame []byte) {
	rs485Send(unsafe.Pointer(unsafe.SliceData(frame)), int32(len(frame)))
}

func (shell) Publish(subject string, data []byte) {
	publish(unsafe.Pointer(unsafe.StringData(subject)), int32(len(subject)), unsafe.Pointer(unsafe.SliceData(data)), int32(len(data)), flag(subjects.IsEvent(subject)))
}

func (shell) DeleteStatus(key string) bool {
	return statusPut(unsafe.Pointer(unsafe.StringData(key)), int32(len(key)), nil, 0) != 0
}

func (shell) PutStatus(key string, value []byte) {
	statusPut(unsafe.Pointer(unsafe.StringData(key)), int32(len(key)), unsafe.Pointer(unsafe.SliceData(value)), int32(len(value)))
}

func (shell) Log(msg string) { hostLog(unsafe.Pointer(unsafe.StringData(msg)), int32(len(msg))) }

func flag(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

// start makes the controller, from its code, its location and the subjects'
// app token, back to back in the buffer, and subscribes. Call it once, after
// open. It returns 0, or -1 on a bad call.
//
//go:wasmexport start
func start(codeLen, locationLen, appLen uint32) int32 {
	if model == nil || uint64(codeLen)+uint64(locationLen)+uint64(appLen) > uint64(len(buf)) {
		return -1
	}
	rest := string(buf[:codeLen+locationLen+appLen])
	var kept time.Time
	if v, ok, _ := log.Get(syncedKey); ok {
		at, _, _ := strings.Cut(string(v), " ")
		if unix, err := strconv.ParseInt(at, 10, 64); err == nil {
			kept = time.Unix(unix, 0).UTC()
		}
	}
	ctl = board.New(board.Config{
		Code: rest[:codeLen], Location: rest[codeLen : codeLen+locationLen], App: rest[codeLen+locationLen:],
	}, model, kept, shell{})
	for _, s := range ctl.Subscriptions() {
		subscribe(unsafe.Pointer(unsafe.StringData(s)), int32(len(s)))
	}
	s := ctl.HealthSubject()
	healthSubject(unsafe.Pointer(unsafe.StringData(s)), int32(len(s)))
	s = ctl.UpdateSubject()
	updateSubject(unsafe.Pointer(unsafe.StringData(s)), int32(len(s)))
	return 0
}

// ready is 1 when taps and commands can be decided (Board.Ready).
//
//go:wasmexport ready
func ready() int32 { return flag(ctl != nil && ctl.Ready()) }

// heartbeat publishes that the board is alive. The firmware's version is in the
// buffer.
//
//go:wasmexport heartbeat
func heartbeat(versionLen uint32) {
	if ctl != nil && versionLen <= uint32(len(buf)) {
		ctl.Heartbeat(string(buf[:versionLen]))
	}
}

// health answers a health request, through health_reply. The server's URL and
// the firmware's version lie back to back in the buffer.
//
//go:wasmexport health
func health(connected, reconnects, urlLen, versionLen, freeRAM, lowestRAM, freePSRAM, resetReason uint32) {
	if ctl == nil || uint64(urlLen)+uint64(versionLen) > uint64(len(buf)) {
		return
	}
	text := string(buf[:urlLen+versionLen])
	data := ctl.Health(report.NATSStatus{
		Connected: connected != 0, URL: text[:urlLen], Reconnects: uint64(reconnects),
	}, text[urlLen:], report.Board{FreeRAM: freeRAM, LowestRAM: lowestRAM, FreePSRAM: freePSRAM, ResetReason: resetReason})
	healthReply(unsafe.Pointer(unsafe.SliceData(data)), int32(len(data)))
}

// now sets the time, in milliseconds: since 1970, or 0 while that is not known,
// and since the board started.
//
//go:wasmexport now
func now(unixMs, sinceMs int64) {
	if ctl == nil {
		return
	}
	var unix time.Time
	if unixMs > 0 {
		unix = time.UnixMilli(unixMs).UTC()
	}
	ctl.Now(unix, time.Duration(sinceMs)*time.Millisecond)
}

//go:wasmexport set_inputs
func setInputs(bits uint32) {
	if ctl != nil {
		ctl.SetInputs(uint8(bits))
	}
}

// message handles the NATS message whose subject and data lie back to back in
// the buffer.
//
//go:wasmexport message
func message(subjectLen, dataLen uint32) {
	if ctl == nil || uint64(subjectLen)+uint64(dataLen) > uint64(len(buf)) {
		return
	}
	ctl.Message(string(buf[:subjectLen]), buf[subjectLen:subjectLen+dataLen])
}

// bus runs the card readers. What came in on RS485 since the last call is in the
// buffer, n bytes of it. The host calls it again when more comes in, or after the
// milliseconds it returns; 0 means that a card was read.
//
//go:wasmexport bus
func bus(n uint32) int32 {
	if ctl == nil || n > uint32(len(buf)) {
		return 1000
	}
	return int32(ctl.Bus(buf[:n]).Milliseconds())
}

// readers returns how many card readers the board has, plus 256 times how many of
// them answer.
//
//go:wasmexport readers
func readers() int32 {
	if ctl == nil {
		return 0
	}
	online, armed := ctl.ReadersOnline()
	return int32(online<<8 | armed)
}

//go:wasmexport tick
func tick() {
	if ctl != nil {
		ctl.Tick()
	}
}

// synced says that the policy is whole and current, at unix seconds, or 0 while the
// time is not known. The log keeps the time, so that after a restart the board
// knows how old its policy is, and the host's note, which is in the buffer. The
// log is written in order, so a note that is there has every record before it.
// It returns what apply does.
//
//go:wasmexport synced
func synced(unix int64, noteLen uint32) int32 {
	if ctl == nil || noteLen > uint32(len(buf)) {
		return applyRefused
	}
	ctl.Synced()
	if unix <= 0 {
		return applyUnchanged
	}
	return logPut(syncedKey, []byte(strconv.FormatInt(unix, 10)+" "+string(buf[:noteLen])))
}

// note writes the host's last note to the start of the buffer and returns its
// length, 0 if there is none.
//
//go:wasmexport note
func note() uint32 {
	if log == nil {
		return 0
	}
	v, _, _ := log.Get(syncedKey)
	_, n, _ := bytes.Cut(v, []byte(" "))
	return uint32(copy(buf[:], n))
}

//go:wasmexport resend
func resend() {
	if ctl != nil {
		ctl.Resend()
	}
}

// gc collects garbage, which stops everything for about a second on the board,
// so the host picks a quiet moment.
//
//go:wasmexport gc
func gc() { runtime.GC() }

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

// compact starts rewriting the log without its dead records, if enough of it
// is dead (or always, when force is 1). The host then calls compact_step until
// it is finished. It returns 1 when it started, 0 when it was not worth it, and
// -1 when it failed.
//
//go:wasmexport compact
func compact(force int32) int32 {
	if log == nil {
		return -1
	}
	return result(log.StartCompact(nextFile, force != 0))
}

// compactStep moves the compaction on by up to n records. Every other export
// may be called between steps. It returns 1 when the compaction is finished,
// 0 when there is more to do, and -1 when it failed, after which the store
// carries on from the old log.
//
//go:wasmexport compact_step
func compactStep(n int32) int32 {
	if log == nil {
		return -1
	}
	return result(log.CompactStep(int(n), func() error {
		if fileReplace() != 0 {
			return errHost
		}
		return nil
	}))
}

func result(yes bool, err error) int32 {
	switch {
	case err != nil:
		return -1
	case yes:
		return 1
	}
	return 0
}
