// Command run loads core.wasm in wazero and runs the fixture through it, the
// way the ESP32 app does on the board, so the two outputs compare:
//
//  1. boot on an empty log;
//  2. every put (a full sync);
//  3. every put again, as a reconnect re-delivers every key: the log should
//     find every record unchanged and grow by nothing;
//  4. every check;
//  5. every put again with a space added: the same meaning in different bytes,
//     so every record is rewritten and the old copies are dead;
//  6. a compaction, which drops them; then every check;
//  7. a power cut mid-write (a few bytes of a record land, the rest do not),
//     then a reboot: a new instance reads the log back and cuts the torn tail;
//  8. every check again, against the rebuilt index.
//
// The two files (the log, and the one a compaction writes) are byte slices
// here; on the board they are files in flash.
// It is its own module so wazero stays out of the access-control go.mod.
//
//	go run . -wasm ../core.wasm -fixture ../fixture.txt -max-mb 8
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

var (
	ctx   = context.Background()
	lines []string
	files [2][]byte // 0 is the log; 1 is where a compaction writes the new one
)

func main() {
	wasmPath := flag.String("wasm", "../core.wasm", "the core module")
	fixturePath := flag.String("fixture", "../fixture.txt", "the fixture file")
	maxMB := flag.Int("max-mb", 0, "cap linear memory at this many MB, like the board's PSRAM (0 = no cap)")
	flag.Parse()

	wasm, err := os.ReadFile(*wasmPath)
	if err != nil {
		log.Fatal(err)
	}
	fixture, err := os.ReadFile(*fixturePath)
	if err != nil {
		log.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(string(fixture)), "\n")

	cfg := wazero.NewRuntimeConfig()
	if *maxMB > 0 {
		cfg = cfg.WithMemoryLimitPages(uint32(*maxMB * 16)) // 64 KB pages
	}
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	defer rt.Close(ctx)
	// TinyGo's wasm-unknown build imports only the env functions below.
	// Standard Go's wasip1 build also imports WASI, so provide it.
	wasi_snapshot_preview1.MustInstantiate(ctx, rt)
	if err := hostFile(rt); err != nil {
		log.Fatal(err)
	}
	code, err := rt.CompileModule(ctx, wasm)
	if err != nil {
		log.Fatal(err)
	}

	m := boot(rt, code, "first")
	ok := m.puts("sync   ", "")
	ok = m.puts("resync ", "") && ok
	ok = m.checks() && ok
	m.report()
	ok = m.puts("rewrite", " ") && ok
	m.report()
	ok = m.compact() && ok
	ok = m.checks() && ok
	m.report()
	m.mod.Close(ctx)

	files[0] = append(files[0], 0x5a, 0x17, 0x00, 0x09, 0x00) // a power cut, five bytes into a record
	m = boot(rt, code, "reboot")
	ok = m.checks() && ok
	m.report()

	if !ok {
		fmt.Println("FAIL")
		os.Exit(1)
	}
	fmt.Println("PASS")
}

// hostFile provides the module's file imports over the byte slices.
func hostFile(rt wazero.Runtime) error {
	_, err := rt.NewHostModuleBuilder("env").
		NewFunctionBuilder().WithFunc(func(id uint32) int32 {
		if id > 1 {
			return -1
		}
		return int32(len(files[id]))
	}).Export("file_size").
		NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, id, off, dst, n uint32) int32 {
		if id > 1 {
			return -1
		}
		f := files[id]
		if int(off) >= len(f) {
			return 0
		}
		end := min(int(off)+int(n), len(f))
		if !m.Memory().Write(dst, f[off:end]) {
			return -1
		}
		return int32(end - int(off))
	}).Export("file_read").
		NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, id, src, n uint32) int32 {
		b, ok := m.Memory().Read(src, n)
		if id > 1 || !ok {
			return -1
		}
		files[id] = append(files[id], b...)
		return 0
	}).Export("file_append").
		NewFunctionBuilder().WithFunc(func(id, size uint32) int32 {
		if id > 1 || int(size) > len(files[id]) {
			return -1
		}
		files[id] = files[id][:size]
		return 0
	}).Export("file_truncate").
		NewFunctionBuilder().WithFunc(func() int32 {
		files[0], files[1] = files[1], nil // as a rename over the log does
		return 0
	}).Export("file_replace").
		Instantiate(ctx)
	return err
}

// module is one running instance of the core.
type module struct {
	mod     api.Module
	bufPtr  uint32
	bufSize uint32
}

// boot starts an instance and opens the log.
func boot(rt wazero.Runtime, code wazero.CompiledModule, name string) *module {
	mod, err := rt.InstantiateModule(ctx, code, wazero.NewModuleConfig().WithName(name).WithStartFunctions())
	if err != nil {
		log.Fatal(err)
	}
	m := &module{mod: mod}
	if init := mod.ExportedFunction("_initialize"); init != nil {
		if _, err := init.Call(ctx); err != nil {
			log.Fatalf("_initialize: %v", err)
		}
	}
	m.bufPtr = uint32(m.call("buf_ptr"))
	m.bufSize = uint32(m.call("buf_size"))

	before := len(files[0])
	start := time.Now()
	keys := int32(m.call("open"))
	if keys < 0 {
		log.Fatal("open: the log cannot be read")
	}
	fmt.Printf("%s boot: opened a %d KB log in %v: %d keys, cut %d bytes of torn tail\n",
		name, before/1024, time.Since(start).Round(time.Millisecond), keys, before-len(files[0]))
	return m
}

func (m *module) call(name string, args ...uint64) uint64 {
	res, err := m.mod.ExportedFunction(name).Call(ctx, args...)
	if err != nil {
		log.Fatalf("%s: %v", name, err)
	}
	if len(res) == 0 { // an export that returns nothing
		return 0
	}
	return res[0]
}

// write puts a and b back to back in the shared buffer.
func (m *module) write(a, b string) {
	if uint32(len(a)+len(b)) > m.bufSize {
		log.Fatalf("record too big for the buffer: %d bytes", len(a)+len(b))
	}
	m.mod.Memory().Write(m.bufPtr, []byte(a+b))
}

// puts runs every put line once, with suffix added to each value.
func (m *module) puts(pass, suffix string) bool {
	var n int
	counts := map[int32]int{}
	before := len(files[0])
	start := time.Now()
	for _, line := range lines {
		f := strings.Split(line, "\t")
		if f[0] != "put" {
			continue
		}
		key, val := f[1], f[2]+suffix
		m.write(key, val)
		n++
		r := int32(m.call("apply", uint64(len(key)), uint64(len(val))))
		counts[r]++
		if r < 0 {
			log.Printf("apply %s: %d", key, r)
		}
	}
	d := time.Since(start)
	fmt.Printf("%s: %d puts in %v, %v each; %d written, %d unchanged, %d removed, %d refused, %d failed; the log grew %d KB\n",
		pass, n, d.Round(time.Millisecond), avg(d, n), counts[1], counts[2], counts[3], counts[-1], counts[-2],
		(len(files[0])-before)/1024)
	return counts[-1] == 0 && counts[-2] == 0
}

// check runs one check line. It returns how long the decide took, and whether
// the reason was the one native Go gave.
func (m *module) check(line string) (time.Duration, bool) {
	f := strings.Split(line, "\t")
	cred, portal, want := f[1], f[2], f[4]
	unix, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil {
		log.Fatal(err)
	}
	m.write(cred, portal)
	start := time.Now()
	got := uint32(m.call("decide", uint64(len(cred)), uint64(len(portal)), uint64(unix)))
	d := time.Since(start)
	reason, _ := m.mod.Memory().Read(m.bufPtr, got)
	if string(reason) != want {
		log.Printf("MISMATCH %s at %s, unix %d: got %s, want %s", cred, portal, unix, reason, want)
		return d, false
	}
	return d, true
}

// checks runs every check line and compares the reason, then plays the event
// lines from a fresh start and compares each result.
func (m *module) checks() bool {
	var n, mismatched int
	var spent time.Duration
	for _, line := range lines {
		if !strings.HasPrefix(line, "check\t") {
			continue
		}
		d, ok := m.check(line)
		spent += d
		n++
		if !ok {
			mismatched++
		}
	}
	fmt.Printf("checks: %d (%d mismatched), %v each\n", n, mismatched, avg(spent, n))
	return m.events() && mismatched == 0 && n > 0
}

// events plays every event line, in order, from a fresh start, and compares
// each result. An event line is "event", the event's fields, then the result.
func (m *module) events() bool {
	var n, mismatched int
	m.call("events_reset")
	for _, line := range lines {
		f := strings.Split(line, "\t")
		if f[0] != "event" {
			continue
		}
		event, want := strings.Join(f[1:len(f)-1], "\t"), f[len(f)-1]
		m.write(event, "")
		got, _ := m.mod.Memory().Read(m.bufPtr, uint32(m.call("event", uint64(len(event)))))
		n++
		if string(got) != want {
			mismatched++
			log.Printf("MISMATCH event %q: got %q, want %q", event, got, want)
		}
	}
	fmt.Printf("events: %d (%d mismatched)\n", n, mismatched)
	return mismatched == 0 && n > 0
}

// compactRecords is how many records each step of a compaction covers.
const compactRecords = 16

// compact has the module compact the log, if it judges it worth it, and runs
// a check between steps, as a tap would come.
func (m *module) compact() bool {
	var taps []string
	for _, line := range lines {
		if strings.HasPrefix(line, "check\t") {
			taps = append(taps, line)
		}
	}
	before := len(files[0])
	start := time.Now()
	if r := int32(m.call("compact", 0)); r != 1 {
		fmt.Printf("compact: did not start: %d\n", r)
		return false
	}
	var steps, mismatched int
	var done int32
	for done == 0 {
		done = int32(m.call("compact_step", compactRecords))
		if _, ok := m.check(taps[steps%len(taps)]); !ok {
			mismatched++
		}
		steps++
	}
	fmt.Printf("compact: %d in %v, %d steps with a check after each (%d mismatched); the log went from %d KB to %d KB\n",
		done, time.Since(start).Round(time.Millisecond), steps, mismatched, before/1024, len(files[0])/1024)
	return done == 1 && mismatched == 0
}

func (m *module) report() {
	fmt.Printf("log: %d KB, %d KB of it dead\n", len(files[0])/1024, m.call("log_dead")/1024)
	fmt.Printf("linear memory: %d KB (never shrinks, so this is the peak)\n", m.mod.Memory().Size()/1024)
	fmt.Printf("heap in use after a GC: %d KB\n", m.call("heap_bytes")/1024)
}

func avg(d time.Duration, n int) time.Duration {
	if n == 0 {
		return 0
	}
	return d / time.Duration(n)
}
