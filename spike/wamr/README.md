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
| `compact(force)` | Start rewriting the log without its dead records, if enough is dead. Returns 1 started, 0 not needed, -1 failed |
| `compact_step(n)` | Copy up to n more records. Returns 1 finished, 0 more to do, -1 failed. Any other export may be called between steps |
| `event(len)` | Play one event line (see `events/`). Writes the result into the buffer, returns its length |
| `events_reset()` | Start the event lines over: every door, override and point fresh |
| `heap_bytes()`, `log_dead()` | For measuring |

The module now also holds the board's controller, whose imports (relays,
`publish`, `status_put`, `log`) are described in
[`firmware/esp32/module`](../../firmware/esp32/module/main.go). The app here does
not give them, and does not start the controller.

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
| `../../internal/logstore/` | The append-only log and its index, with tests | access-control |
| `../../firmware/esp32/module/` | The exports and imports; the log is the core's `Records`. This is the module the board ships | access-control |
| `events/` | Plays an event line (tap, door contact, timer, command, aux point, OSDP bytes) against the core | access-control |
| `fixture/` | Writes `fixture.txt`: the policy as `put` lines, then `check` and `event` lines | access-control |
| `run/` | Runs the fixture through a `.wasm` in wazero, on a PC | its own (keeps wazero out of `go.mod`) |
| `esp/` | Runs the fixture through `core.wasm` in WAMR, on the board | ESP-IDF 6.0 app |

Every `check` and `event` line carries the result native Go gave. So a pass
means the WASM build and native Go agree on every tap, and on a script of door,
command command and aux events: a conformance test. The run also plays
[`internal/board/scenario.txt`](../../internal/board/scenario.txt), which
covers the board's whole controller. CI runs it on every push (the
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
  once at boot for 65,536 keys (1 MB, in 4 KB pages; the board run says why). A sync past that fails with "full"
  rather than running the board out of memory at some random moment.
- A put that matches what the log holds writes nothing: a reconnect
  re-delivers every key.
- Each record carries a CRC. At boot, a record cut short by a power cut, or one
  that fails its CRC, ends the log: `open` truncates the file there.
- A changed or deleted key leaves its old record behind, dead. Once dead bytes
  pass half the live ones (and 64 KB), `compact` starts a second, empty store in
  file 1, and each `compact_step` puts the next few live records in it. When it
  has them all, the host renames file 1 over the log, which LittleFS does
  atomically, and the second store takes over. That also frees the index
  entries of deleted keys. So the log stays under 1.5 times its live records,
  and needs room for one more copy while compacting.
- Between steps the old log is still the store, for taps and for changes. A
  change lands at its end, where the copy has yet to come, so it is copied too.
  A power cut before the rename leaves the old log; file 1 is emptied at the
  next boot.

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
  Compacting brings it back to 2.8 MB in under a second, with a check between
  every two steps, and every check passes after it.
- **Power cut:** the run appends five bytes of a record, as a power cut would
  leave, and reboots. `open` cuts them, keeps everything before, and every check
  passes against the rebuilt index.
- **Flash reads:** measured on a PC with the board's LittleFS settings, a
  lookup in the middle of the log takes about 12 flash reads of 128 bytes.

A real shell must still treat a trap as fail secure (locks idle, taps denied,
module restarted), and must stop opening doors when its data is too old, as the
controller does now.

## Run it

From the repo root, in PowerShell.

1. Test the core and the store, and write the fixture (20,000 cardholders by
   default; `-n` changes it):

```powershell
go test ./internal/core/... ./internal/board ./internal/logstore ./spike/wamr/...
```

```powershell
go run ./spike/wamr/fixture -out spike/wamr/fixture.txt
```

2. Build the module with TinyGo:

```powershell
& "C:\Program Files\Git\bin\bash.exe" firmware/esp32/build-module.sh
```

TinyGo 0.41.1 supports Go up to 1.26 and this repo's `go.mod` says 1.27, so
the script builds from a temp copy whose `go.mod` says 1.26. Its header says
what it needs (TinyGo, Go 1.26.12, Binaryen's `wasm-opt`). `wasm-unknown`
imports only what the host gives it, so WAMR needs no libc and no WASI.

3. Check the module on the PC, with memory capped like the board's PSRAM:

```powershell
cd spike/wamr/run; go run . -fixture ../fixture.txt -max-mb 8; cd ../../..
```

4. Build, flash and watch the board (change the port):

```powershell
. C:\Espressif\tools\Microsoft.v6.0.3.PowerShell_profile.ps1
```

```powershell
idf.py -C spike/wamr/esp -p COM5 build flash monitor
```

To time a restart without the long sync, keep the store a full run left in
flash. This boots from it, runs one check in twenty, compacts, and boots again:

```powershell
idf.py -C spike/wamr/esp -p COM5 -DSPIKE_KEEP=1 build flash monitor
```

`-DSPIKE_KEEP=0` goes back to the full run; the build remembers the last one.

To pull the power on it, build the power-pull test, with a small fixture so a
boot is quick:

```powershell
go run ./spike/wamr/fixture -n 2000 -out spike/wamr/fixture.txt
```

```powershell
idf.py -C spike/wamr/esp -p COM5 -DSPIKE_KEEP=0 -DSPIKE_PULL=1 build flash
```

It changes records and compacts without stopping. After every 20 changes it
syncs the log, then notes that in NVS. At each boot it checks that no key is
missing, that the last changes noted are in the log, and that decisions are
right. The F8's screen counts the boots that passed, power pulls apart from
other resets, and it stops at the first failure. Cut all the power, USB and
supply, at any moment, and again. A cut during the checks is not counted. Do
not leave it running for weeks: it writes to flash all the time.

On the F8 so far: 5 power pulls and 7 resets passed, none failed, over 5,640
changes.

To start the counts over, erase NVS (`esptool erase-region 0x9000 0x6000`) with
this app already on the board. `-DSPIKE_PULL=0` goes back to the full run.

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
$env:GOOS="wasip1"; $env:GOARCH="wasm"; go build -buildmode=c-shared -o spike/wamr/core-go.wasm ./firmware/esp32/module; Remove-Item Env:GOOS, Env:GOARCH
```

```powershell
cd spike/wamr/run; go run . -wasm ../core-go.wasm -fixture ../fixture.txt; cd ../../..
```

## Board results

| Board | Cardholders | Sync, per put | Resync, per put | Per decide (worst) | Per event (worst) | Compact | Boot | Linear memory | Result |
|---|---|---|---|---|---|---|---|---|---|
| KinCony F8 | 20,000 | 5.6 ms | 6.9 ms | 16.5 ms (742 ms) | 2.2 ms (15 ms) | 158 s, in steps of 47 ms | 11.6 s | 4 MB, in PSRAM | PASS |

What the first flash found, on a KinCony F8, that a PC could not show. The
numbers here are from a small fixture (200 cardholders):

- **WAMR must run on a pthread.** It calls `pthread_self()`, which on ESP-IDF
  asserts on any task `pthread_create` did not start, `app_main`'s included.
- **ESP-IDF's default speeds are far too slow.** At 160 MHz, `-Og`, 40 MHz
  PSRAM and small caches, a put took over 170 ms. `sdkconfig.defaults` now asks
  for 240 MHz, `-O2`, 80 MHz PSRAM and the big caches.
- **A collection stopped everything for 8 seconds.** TinyGo's collector takes
  any word of static data that looks like a heap address for a pointer, and
  walks back to the start of the object it lands in. The Unicode and timezone
  tables hold many such words, and the index was one object of 1 MB. In 4 KB
  pages (`logstore`), a collection takes 0.77 s, at the same capacity and with
  the timezones kept. Under wazero the difference hides in the averages.
- **WAMR's small allocations used up the internal RAM.** Loading the module
  left 0 KB of it. With WAMR allocating from PSRAM only, 265 KB stay free, and
  a decide takes about 6% longer.

The full run (the row above) added three. The row's boot, compaction and memory
are from a later run on the same store, after the fixes below; that compaction
was forced, on a log with nothing dead in it:

- **Boot took 70 seconds** to rebuild the index from a 2.8 MB log of 40,017
  keys, and until it is done the board can decide nothing. 56 of them were
  80,035 small file reads, two per record. `logstore` now reads the log 16 KB
  at a time: 178 reads, 1.1 s, and a boot of 11.6 s. The rest is the module's
  own work, about 0.3 ms a record, so a smaller site boots sooner. AOT is the
  next thing to try if that is still too long.
- **Changing a record takes 34 ms**, six times as long as adding one. Not
  proven: a change reads the old record, then appends, and LittleFS probably
  copies the file's last block each time. That would wear the flash too.
- **A compaction took 158 seconds, and the module answered nothing meanwhile.**
  It takes as long now, but in 2,502 steps of 16 records, 47 ms each, with taps
  answered between them. Starting one takes 1.2 s, for the second index.
- **The second index needs memory the module must have from the start.**
  Growing linear memory needs the old and the new at once, and 2.3 MB plus
  4.6 MB does not fit in PSRAM. The build now asks for 4 MB up front, which
  leaves 2.4 MB of PSRAM. Collections are rarer, but take 1.1 s.

The worst decide is a collection. A tap that lands on one waits for it, and so
does a compaction step. The shell should run the collector when idle, so that a
tap seldom does.

## Left out on purpose

- **Deletes in the run.** The `remove` export deletes a record from the core
  and the log, and `open` replays deletes, but neither host calls `remove` yet.
- **Records deleted while the board was offline.** A full re-sync should end by
  removing every key it did not deliver. The log can do that; the spike does
  not.
- **AOT.** WAMR can compile the module for Xtensa ahead of time with `wamrc`.
  Measure the interpreter first. If it is fast enough, AOT is not needed.
