# Spike: the controller core as WASM, on an ESP32-S3

Can the controller's decision logic, written once in Go, run on a KinCony B8
or F8 (ESP32-S3, 16 MB flash, 8 MB PSRAM) inside WAMR? This spike answers
these questions with numbers:

1. Does TinyGo compile `internal/policy` and the KV apply logic to WASM?
2. How many cardholders fit, and how long does a full sync take?
3. How long does one `Decide` take?
4. Does a reboot, or a power cut mid-write, lose anything?

It is a spike. Nothing here is wired into the release, and all of it is to be
thrown away or rewritten once the answers are in. The core it runs is not a
copy: it is `internal/core`, the one the Linux controller runs.

## The idea

The core is pure: KV records in, decisions out. The host owns everything else
(network, I/O, clock). The two share one fixed buffer in the module's memory:
the host copies the input in and calls an export with the lengths.

The records live in a log file that the host keeps, on the board in LittleFS
in internal flash. The module owns the log's format and its index; the host
only provides the file. That keeps the store in Go, with one copy, tested on a
PC, and leaves the board's C as plain file calls.

| Export | Does |
|---|---|
| `open()` | Read the log, cut any torn tail, build the index, replay the policy graph. Returns the key count |
| `buf_ptr()`, `buf_size()` | Where the shared buffer is, and how big |
| `apply(keyLen, valLen)` | Put one KV record. Returns 1 written, 2 unchanged, 3 removed, -1 refused, -2 the log write failed |
| `remove(keyLen)` | Delete one KV record. Returns 3 removed, -1 an unknown key, -2 the log write failed |
| `decide(credLen, portalLen, unix)` | Decide a tap. Writes the reason into the buffer, returns its length |
| `compact(force)` | Rewrite the log without its dead records, if enough is dead. Returns 1 done, 0 not needed, -1 failed. The host calls it when idle |
| `event(len)` | Play one event line (see `events/`). Writes the result into the buffer, returns its length |
| `events_reset()` | Start the event lines over: every door, override and point fresh |
| `heap_bytes()`, `log_dead()` | For measuring |

The host keeps two files: 0 is the log, 1 is where a compaction writes the new
log.

| Import (`env`) | Does |
|---|---|
| `file_size(id)` | The file's length |
| `file_read(id, off, dst, len)` | Read at an offset; a short count is the end |
| `file_append(id, src, len)` | Append |
| `file_truncate(id, size)` | Cut the file, after a torn tail or before a compaction |
| `file_replace()` | Make file 1 the log, in one atomic step (fsync, then rename) |

## The pieces

| Path | What | Module |
|---|---|---|
| `../../internal/core/` | The pure core: `Model.Apply`, `Remove` and `Decide`, with tests | access-control |
| `logstore/` | The append-only log and its index, with tests | access-control |
| `wasm/` | The exports and imports; the log is the core's `Records` | access-control |
| `events/` | Plays an event line (tap, door contact, timer, command, aux point, OSDP bytes) against the core | access-control |
| `fixture/` | Writes `fixture.txt`: the policy as `put` lines, then `check` and `event` lines | access-control |
| `run/` | Runs the fixture through a `.wasm` in wazero, on a PC | its own (keeps wazero out of `go.mod`) |
| `esp/` | Runs the fixture through `core.wasm` in WAMR, on the board | ESP-IDF 6.0 app |

Every `check` and `event` line carries the result native Go gave. So a pass
means the WASM build and native Go agree on every tap, and on a script of door,
command and aux events: a conformance test. CI runs it on every push (the
`wasm-conformance` job in `.github/workflows/ci.yml`), so the core cannot drift
between the two compilers. The board app (`esp/`) plays all three kinds, so
the first flash checks doors, commands and aux points on the chip too.
The tests of `internal/policy` and `internal/core` pin the reasons by hand, so
native Go is right too.

### How the store works

- `Model.Apply` validates every record. Every record it accepts goes in the
  log; a credential whose dates do not parse is removed from it (fail closed).
- The policy graph (locations, schedules, portals, groups, roles and the rest)
  is small, so the core keeps it in memory, parsed. `apply` logs those records
  and, at boot, `open` replays them from the log, deletes included.
- Credentials and users grow with the site, so they are only in the log: the
  core writes them through its `Records`, which here are the log. A tap reads
  the credential and its user, two lookups of one record each.
- The index is a fixed table of 8-byte entries (key hash, offset), allocated
  once at boot for 65,536 keys (1 MB). A sync past that fails with "full"
  rather than running the board out of memory at some random moment.
- A put that matches what the log holds writes nothing: a reconnect
  re-delivers every key.
- Each record carries a CRC. At boot, a record cut short by a power cut, or one
  that fails its CRC, ends the log: `open` truncates the file there.
- A changed or deleted key leaves its old record behind, dead. Once dead bytes
  pass half the live ones (and 64 KB), `compact` copies the live records to
  file 1 and the host renames it over the log, which LittleFS does atomically.
  Then the module rebuilds its index from the new log, which also frees the
  index entries of deleted keys. So the log stays under 1.5 times its live
  records, and needs room for one more copy while compacting. A power cut
  before the rename leaves the old log; file 1 is emptied at the next boot.

## What the spike found

The core works as WASM, and with the records in flash, **memory stops
depending on the number of cardholders**. TinyGo builds a 275 KB module, it
gives native Go's answer on every check, and 20,000 cardholders run in 3 MB of
linear memory.

Measured under wazero on a PC, TinyGo 0.41.1, `-gc=precise`, memory capped at
8 MB like the board's PSRAM. 20,000 cardholders (one `user` and one `cred`
record each, 40,010 records with the policy graph):

| | Records only in the module's heap (first try) | Records in the log (now) |
|---|---|---|
| Cardholders that fit in 8 MB | about 5,000 | 20,000 passes, capacity 32,768 |
| Live heap | 12.9 MB | 1 MB, most of it the index |
| Peak linear memory | 48 MB | 3 MB |
| Per put | 27 µs | 15 µs (writes); 18 µs (resync, nothing written) |
| Per decide | 5–9 µs | 34 µs (two lookups in the log) |
| Boot | a full sync from accessd | 175 ms to rebuild the index from a 2.7 MB log |

- **On `internal/core` (Phase 2, slice 6):** the module is 284 KB, memory is
  the same, and a decide takes 42–44 µs where the trimmed copy took 34. Each
  tap now builds the two small maps `policy.Decide` reads, because the
  controller reads a `Model` from many goroutines and must not share them.
- **Timezones:** `internal/core` embeds the tz database (`time/tzdata`), so a
  location keeps its IANA timezone on the board; the fixture has a New York
  location and a summer check to prove it. Without it, 196 checks disagreed
  (staff let in at 05:00 New York time). With it, the module is 705 KB, and
  puts and decides run about 2.4 times slower under wazero, measured back to
  back, probably the collector scanning the bigger module. Measure it on the
  board before doing anything about it.
- **Flash:** 70 bytes per record, so the 20,000 cardholders take 2.7 MB of the
  11 MB partition. The partition holds about 150,000 records, more than the
  index allows.
- **One file per record was tried first and failed.** Measured with the same
  LittleFS settings, each 50-byte record took about 410 bytes of flash (LittleFS
  metadata), and the partition was full at 28,000 records. An append-only log
  takes 70 bytes per record and a tenth of the erases.
- **Compaction:** the run sends every record again with a space added (same
  meaning, different bytes), which doubles the log to 5.5 MB, half of it dead.
  `compact` brings it back to 2.8 MB in about 0.5 s, memory does not move, and
  every check passes after it.
- **Power cut:** the run appends five bytes of a record, as a power cut would
  leave, and reboots. `open` cuts them, keeps everything before, and every check
  passes against the rebuilt index.
- **Speed on the board is not measured yet.** The interpreter will be slower
  than wazero, and each lookup becomes reads from flash. Measured on a PC with
  the board's LittleFS settings, a lookup in the middle of the log takes about
  12 flash reads of 128 bytes.

A real shell must still treat a trap as fail secure (locks idle, taps denied,
module restarted), and must stop opening doors when its data is too old, as the
controller does now.

## Run it

From the repo root, in PowerShell.

1. Test the core and the store, and write the fixture (20,000 cardholders by
   default; `-n` changes it):

```powershell
go test ./spike/wamr/...
```

```powershell
go run ./spike/wamr/fixture -out spike/wamr/fixture.txt
```

2. Build the module with TinyGo:

```powershell
.\spike\wamr\build-tinygo.ps1
```

TinyGo 0.41.1 supports Go up to 1.26 and this repo's `go.mod` says 1.27, so
the script builds from a temp copy whose `go.mod` says 1.26. Its header says
what it needs (TinyGo, Go 1.26.12, Binaryen's `wasm-opt`). `wasm-unknown`
imports only the five file calls, so WAMR needs no libc and no WASI.

3. Check the module on the PC, with memory capped like the board's PSRAM:

```powershell
cd spike/wamr/run; go run . -wasm ../core.wasm -fixture ../fixture.txt -max-mb 8; cd ../../..
```

4. Build, flash and watch the board (change the port):

```powershell
. C:\Espressif\tools\Microsoft.v6.0.3.PowerShell_profile.ps1
```

```powershell
idf.py -C spike/wamr/esp -p COM5 build flash monitor
```

The app embeds `core.wasm` and `fixture.txt`, so build both first. It formats
the store partition, so every run starts from an empty log. It runs the same
steps as `run/` and logs the same numbers, plus the time each `fsync` takes,
flash used, and where linear memory landed.

The app uses newlib, not ESP-IDF 6.0's default picolibc: WAMR 2.4.0's ESP-IDF
platform code is written against newlib and does not compile on picolibc
(`struct stat` and `renameat` go missing). One line in `sdkconfig.defaults`.

### The same source with standard Go

Standard Go builds the same exports for WASI. Its module is 4.5 MB and asks for
8 MB of memory before it does anything, so it is for checking on a PC only:

```powershell
$env:GOOS="wasip1"; $env:GOARCH="wasm"; go build -buildmode=c-shared -o spike/wamr/core-go.wasm ./spike/wamr/wasm; Remove-Item Env:GOOS, Env:GOARCH
```

```powershell
cd spike/wamr/run; go run . -wasm ../core-go.wasm -fixture ../fixture.txt; cd ../../..
```

## Board results

| Board | Cardholders | Sync, per put | Resync, per put | Per decide (worst) | Per event (worst) | Compact | Boot | Linear memory | Result |
|---|---|---|---|---|---|---|---|---|---|
| | | | | | | | | | |

## Left out on purpose

- **Deletes in the run.** The `remove` export deletes a record from the core
  and the log, and `open` replays deletes, but neither host calls `remove` yet.
- **Records deleted while the board was offline.** A full re-sync should end by
  removing every key it did not deliver. The log can do that; the spike does
  not.
- **Posture overrides, door state, effects.** The spike measures the two hot
  paths, a full sync and a tap. The rest of the core is more of the same shape.
- **AOT.** WAMR can compile the module for Xtensa ahead of time with `wamrc`.
  Measure the interpreter first. If it is fast enough, AOT is not needed.
