# Plan: the controller on an ESP32-S3

> **Status: Phase 0 (the spike) is done on a PC.** An F8 is here and Phase 1
> has started: the spike passes on it with 20,000 cardholders. Phase 2
> is done: all six slices (policy, doors, taps and commands, aux and fire, the
> reconcilers, credentials and users) are in `internal/core`, and the spike runs
> it. Phase 3 is done: CI fails if the TinyGo build and native Go disagree.
> This file is the record of
> *why the work is scoped this way* and can be deleted once the phases land and
> the reference docs cover them.

A work plan, not a reference. It covers running `access-controller` with full
feature parity on a KinCony **F8** (the reference board) or **B8**: ESP32-S3,
16 MB flash, 8 MB PSRAM, W5500 Ethernet, RS485, PCF8575 relays and inputs.

The idea is one copy of the logic. The controller becomes a **pure core**,
`(state, event) -> (state, effects)`, in Go. On Linux it runs natively, as now.
On the ESP32 it runs as WebAssembly, compiled by TinyGo and run in WAMR, inside
an ESP-IDF app that turns hardware and network into events and effects back into
hardware and network. Two hand-written copies of `policy.Decide` would drift,
and a drift in an access controller drifts toward allow. One core and a
conformance test stop that.

It is phased so each phase ships and stops. Phase 2 is the biggest and is worth
doing for the Linux controller alone.

## Contents

- [Phase 0 — the spike](#phase-0--the-spike-done) (done)
- [Decisions taken up front](#decisions-taken-up-front) — settled; don't re-litigate mid-build
- [Decisions still open](#decisions-still-open) — each needed before the phase named
- [Phase 1 — the board run](#phase-1--the-board-run) (when the board arrives)
- [Phase 2 — extract the pure core](#phase-2--extract-the-pure-core) (done)
- [Phase 3 — conformance in CI](#phase-3--conformance-in-ci-done) (done)
- [Phase 4 — the board shell](#phase-4--the-board-shell)
- [Phase 5 — security, updates, provisioning](#phase-5--security-updates-provisioning)
- [Phase 6 — field test](#phase-6--field-test)
- [Not building](#not-building) — the explicit no-list
- [Sizing](#sizing)

## Phase 0 — the spike (done)

[`spike/wamr/`](../spike/wamr) answers whether the core runs as WASM on the
board, and how the store fits. Its [README](../spike/wamr/README.md) has the
steps and every number. In short, measured under wazero on a PC with memory
capped at the board's 8 MB of PSRAM, 20,000 cardholders:

| | Result |
|---|---|
| TinyGo builds the core | Yes: a 275 KB module, imports only five file calls, no WASI |
| Agrees with native Go | All 11,280 checks |
| Peak linear memory | 3 MB, and it does not grow with cardholders |
| Sync | 15 to 21 µs per record; a resync writes nothing |
| Decide | 35 to 55 µs (two lookups in the log) |
| Boot | 175 ms to rebuild the index from a 2.7 MB log |
| Power cut mid-write | The torn record is cut at boot; all checks pass |
| Compaction | 5.5 MB log back to 2.8 MB in 0.5 s; all checks pass |

Two things the spike tried and dropped, so nobody tries them again:

- **Records in the module's heap.** TinyGo needs about 640 bytes per
  cardholder live and twice that at peak, so 8 MB holds about 5,000.
- **One LittleFS file per record.** About 410 bytes of flash per 50-byte
  record; the 11 MB partition was full at 28,000 records.

The spike's ESP-IDF app builds (3.7 MB image) but has **not run on a board**.

## Decisions taken up front

- **WiFi or the cable, one at a time.** A board given a WiFi network uses it
  and leaves the wired port off. Falling back from one to the other was not
  built: it is more states to test, and an installer knows which one a site has.
  The cable is the one to recommend, since WiFi can be jammed.
- **One core, in Go.** Native on Linux, TinyGo to WASM in WAMR on the ESP32.
  No logic is written twice. The ESP-IDF code is a shell: it owns I/O and owns
  no rules.
- **The store is an append-only log in LittleFS, in internal flash.** Not the
  SD card: an SD card in a panel is removable media holding every card number,
  and SD corrupts on power loss. The module owns the log's format and its index;
  the host provides two files and an atomic rename. Each record has a CRC; a torn
  tail is cut at boot; compaction copies live records to a second file and
  renames it over the log.
- **Every record goes in the log; only credentials and users stay out of
  memory.** The policy graph (locations, schedules, portals, groups, roles) is
  small, is kept in memory, and is replayed from the log at boot. A tap reads one
  credential and one user from the log.
- **A stated capacity.** The index is fixed at boot: 65,536 keys, which is
  32,768 cardholders with one credential each, in 1 MB. A sync past that fails
  with a clear error, not an out-of-memory crash at a random time.
- **The log is the offline cache.** It follows the rules of
  [Offline cache](controller.md#33-offline-cache): too old means refused, and
  the box falls back to the [bindings snapshot](controller.md#34-bindings-snapshot)
  behaviour (maglocks locked, every tap denied).
- **A trap is fail secure.** If the module traps (out of memory, a bug), the
  shell denies taps, keeps locks at their idle level, and restarts the module.
- **Timezones come from the embedded tz database.** `internal/core` imports
  `time/tzdata`, so a location's IANA name resolves on the board, which has no
  zoneinfo, and on a Windows install without Go. The wire format is unchanged.
  The cost is about 400 KB of module, and under wazero puts and taps run about
  2.4 times slower (see the spike README); the board run will say whether that
  matters. A POSIX TZ string per location was the alternative: it needs a
  hand-written parser in the core and a tz database in accessd anyway.
- **OSDP is Go, in the core; the shell owns only the UART.** The Linux driver
  is two parts: `osdp/wire`, the packet codec (pure already), and `osdp`'s
  engine, the per-reader state machine (INIT, CAPDET, ONLINE, OFFLINE, with
  libosdp's sequence, retry and offline rules) written as a goroutine that
  blocks on the serial port and reads the clock. The engine gets the Phase 2
  treatment: a pure machine that is told the time and the bytes that arrived,
  and answers with the frame to send, when to call it again, the card reads,
  and the state changes to log. On Linux the goroutine stays, as the shell
  around it; on the board the shell is a UART event and a timer. libosdp in
  the C shell was the alternative, and it was rejected: it would mean two
  OSDP implementations to keep in step, and the card's bytes become the
  credential string policy matches on (`hex` of the raw data today), so a
  difference between the two would deny a valid card on one platform.
  Secure Channel, when it comes (Phase 5), is written once, in Go: TinyGo has
  `crypto/aes`, and at 9600 baud speed is not the limit.
  **Done:** the machine is `internal/core/osdp.Panel` (with the codec,
  `internal/core/osdp/wire`): `Step(now, bytes)` returns the frame to send,
  when to wake, the card reads and the notes to log; `Fail(now, err)` ends an
  exchange the shell could not send or read. `internal/drivers/osdp.Bus` is
  now the Linux shell around it, with the same API, and the engine's
  end-to-end tests pass through it unchanged. The conformance fixture plays a
  reader's bytes through it (online, polls, a card, a timeout, an I/O error,
  echo and foreign traffic, a sequence NAK), and the TinyGo build agrees.
  On the board, the shell calls `Step` when UART bytes arrive and when the
  timer set to `Wake` fires.
- **The F8 is the reference board.** Removable 16 A relays and a 12/24 V supply.
- **No time, no entry.** At boot the time comes from the DS3231, unless its
  lost-time flag (OSF) says that it stopped, as with a missing or dead battery.
  Then, until SNTP gives the time, every tap is denied and maglocks stay
  locked: a schedule or a card's dates cannot be judged. SNTP sets the clock
  and clears the flag. Check whether the B8 has the same chip.
- **`core.wasm` is updated inside the firmware image.** One file, one signature,
  one thing to roll back.
- **Parity leaves out the status page and Prometheus.** The board has service
  discovery and the health endpoint. Its screen does the status page's job, and
  it needs no web server.
- **The firmware lives here**, in [`firmware/esp32`](../firmware/esp32), so
  the core and the shell change in one commit.

- **No flash encryption and no secure boot.** Both burn fuses in the chip, which
  cannot be undone, and a lost key then ends USB repair too. The board relies on
  its locked enclosure, as the Linux controller does. Whoever takes a board can
  read its card values and logins, and whoever has a cable can flash it: revoke a
  stolen board on the platform, and change the WiFi password.

## Phase 1 — the board run

When the board arrives, flash the spike as it is (steps in its README) and
fill its **Board results** table. It answers what the PC cannot:

- time per put, per decide (average and worst), per `fsync`, per compaction, on
  real flash, with WAMR's interpreter;
- boot time: rebuilding the index from a full log;
- that linear memory lands in PSRAM, and the internal RAM left over;
- **power pulls:** cut the power mid-sync and mid-compaction, many times, and
  check that every boot comes back with every check passing.

**So far:** the full run passes on an F8; the numbers are in the spike's
README. A decide takes 16.5 ms, which is fast enough. A boot rebuilds the index
in 11.6 s (70 s before the log was read in large pieces). A compaction takes
158 s, in steps of about 47 ms with taps answered between them. The longest
wait left is TinyGo's collector, about 1 s; the shell should run it when idle. The power-pull test
(`SPIKE_PULL`) has passed 5 power pulls and 7 resets on the F8, with none
failed. That is a start, not "many times": add to it, up to 20 or 30.

If decide is too slow, try WAMR's AOT compiler (`wamrc`) before changing
anything else. The shell, the store and the core stay as they are.

## Phase 2 — extract the pure core

This is the real first step to parity, and it changes no behaviour. Before it,
`internal/controller` mixed the rules with the I/O: `Runtime` (1,044 lines)
held the driver interfaces, a mutex, `time.Now()`, a ticker and `AfterFunc`
timers, and `PolicyStore.apply` was tied to the KV watcher.

Move the rules into a pure package (working name `internal/core`):

- **Events in:** a KV put or delete, a tap, a door or aux input change, a
  command, fire, a timer that fired. Each event carries the time.
- **Effects out:** pulse or hold a lock relay, drive an aux output, arm or
  disarm a portal's reader and inputs, publish an event, write a status key,
  set or cancel a timer ("wake me at T").
- **What moves:** KV apply (from `PolicyStore.apply`), effective posture, the
  tap loop's decisions, the door state machine (forced, held, `no_entry`,
  intrusion), commands and their gates, the three reconcilers' desired sets, the
  area roll-up, and the hold-eval tick.
- **What stays in the Linux shell:** NATS, the drivers, real timers, the
  status writer's retries, the offline cache file, metrics, the status page.
- **Credentials and users through a getter.** The core reads them through a
  `Get(key)`, as the spike does, so Linux can keep a map and the board its log.

Do it in slices, each a release that changes no behaviour and keeps every test
green:

1. **KV apply and the policy queries (done).** `core.Model` holds the parsed
   maps and answers `Decide`, `ResolvePosture`, `ResolveArmState`, `Binding`
   and the rest. `PolicyStore` keeps the lock, the watcher, the cache, metrics,
   and logs what `Model.Apply` reports. It builds with TinyGo (239 KB).
2. **The door state machine (done).** `core.Door` takes `Grant`, `REX`, `DPS`,
   `HeldTimer` and `NoEntry`, each with the time, and returns a `DoorResult`:
   an alarm to emit, and "stop the held-open timer" or "start it for D". The
   caller runs the one timer per door, so the board can run it on its own
   clock. Alarm suppression, intrusion and the status shadow stay in the
   runtime until slices 4 and 5.
3. **Taps and commands (done).** `core.Portals` holds each driven portal's
   posture override and door, and decides a tap, a REX press (with
   `rex_unlock`) and a commanded grant against the `Model`. `CommandRefusal`
   is the gate (not driven here, or no policy yet). The runtime steps it under
   its own lock and the store's (`PolicyStore.View`, always in that order),
   then pulses locks and emits events. Event subjects and payloads stay in the
   runtime: `internal/subjects` imports NATS.
4. **Aux inputs and outputs, fire and intrusion (done).** `core.Aux` holds
   the driven aux points and the fire state per location. `Aux.Input` says
   what a change asks for (status, a fire announcement, an intrusion alarm on
   an area); `Aux.OutputCommand` turns `on`/`off`/`pulse` into a relay step;
   `Aux.Suppressed` is the fire gate for every alarm. `Model.ForcedIntrusion`
   rolls a forced door up to its armed area. The relays stay in the runtime.
5. **The reconcilers and the hold-eval tick (done).** `Model.PortalSteps`,
   `AuxSteps` and `AreaSteps` compare policy with what a manager says is armed
   (`ArmedPortal`, `ArmedInput`, `AreaShadow`) and return what to disarm, arm,
   re-arm (and why) or write. A manager records a step as armed only once its
   I/O succeeded, so a failed arm is retried next time. `Portals.Hold` is the
   strike hold, `Portals.Status` the deduplicated status shadow. The tick
   itself stays a loop over the driven portals in the runtime: a hold, a
   status write and a `no_entry` check each.
6. **Credentials and users through `Get(key)` (done).** A `Model` keeps them
   in its `Records` (`Get`, `Put`, `Delete`), as KV values under their keys,
   and `Decide` reads the credential presented and its user. The controller
   uses `MapRecords`, a map; the spike's WASM build uses its log, so the spike
   now runs `internal/core` itself, and its trimmed copy is gone. A write the
   log refuses (full) is reported by `Apply` or `Remove`, never swallowed. The
   cost: two small maps per tap, so concurrent readers share nothing they write
   (34 to 43 µs a decide under wazero).

Done when: the core package imports no driver, NATS, `sync` or wall-clock
code; the existing controller tests pass (moved where they test rules); and the
Linux controller behaves exactly as before. It ships as an ordinary release.

## Phase 3 — conformance in CI (done)

Make the spike's fixture and wazero runner a CI job over the real core: build
it with TinyGo, run the fixture, and fail if the WASM build and native Go give a
different reason for any tap. Extend the fixture to door, command and timer
events as Phase 2 makes them events.

TinyGo 0.41.1 supports Go up to 1.26 and `go.mod` says 1.27, so the job builds
from a temporary copy with a 1.26 `go.mod`, as `firmware/esp32/build-module.ps1`
does. Drop that step once TinyGo supports 1.27.

A `firmware` job then builds the whole ESP-IDF app around that module, signed
with a key made for the run. It keeps nothing: no release carries the firmware.

Done: the `wasm-conformance` job in `ci.yml` installs TinyGo and wasm-opt
(pinned), runs `build-module.ps1` under pwsh, writes the fixture with native Go,
and plays it through the TinyGo build in wazero, memory capped at 8 MB. Besides
the taps, the fixture holds a script of events that `spike/wamr/events` plays
against the core the same way in both builds: grants, forced and held-open
alarms, no-entry, REX, scheduled and overridden posture, the strike hold, the
status shadow, commands, intrusion, fire suppression and aux outputs. Every
pass of the run replays them from a fresh start, after the compaction and the
reboot too. The reconcilers' steps are not in the script yet; they are plain
comparisons with no arithmetic or time in them.

## Phase 4 — the board shell

It is built in slices, each run on the board before the next:

1. **The board comes up** (built): relays and inputs, clock, screen, network.
   The relays and the clock passed on the F8. The network chip starts, but no
   cable was in.
2. **The controller** (built): the core and its store, arming, taps, commands,
   inputs, alarms, events and status, in one Go package (`internal/board`)
   that runs in the module. The firmware does what it asks. A script of 119
   calls (`internal/board/scenario.txt`) has the same effects in native Go, in
   the module on a PC, and on the F8.
   With it, **WiFi and setup** (built): `board-setup` (at first a script,
   `setup.py`) writes the identity and the WiFi network to NVS over USB. On the F8, WiFi, DHCP and SNTP work: the time
   comes within 5 s of the address, a board that starts without the time gets
   it, and a dropped connection is back in about 9 s. The wired port is still
   to be checked with a cable.
3. **NATS** (built): heartbeat, discovery and health, taps and commands in,
   events and status out. A task of its own sends, because a dying connection
   can hold a sender for ten seconds and a door must not wait for that. An
   event waits for the connection, up to 256 of them, and keeps its own time.
4. **The policy watch** (built), with an age limit of 72 hours on a policy kept
   in flash. A bucket made anew has no delete markers for the cards the board
   holds, so the board notes when its bucket was made, and starts again with an
   empty store if that differs.

   Slices 3 and 4 passed on the F8, over WiFi, against a real accessd and NATS
   server with JWT credentials and the permissions in
   `contract/nats_roles/access-controller.yaml`, and 1,000 people: a tap over
   NATS is answered in about 30 ms (1 s when a collection falls on it); a card
   revoked or deleted while the board was off is refused once it has synced;
   with the server down, doors work, also after a restart, and the events come
   when it is back.

   The store keeps the last revision it has, so after a restart the board reads
   only what changed since. Until it has, it decides on the policy in flash, so
   that is how long a revocation made while it was off can take. It reads the
   whole policy again (4.4 s for 2,022 records) after new firmware, which may
   understand records that the old one refused, after a failed write to the
   store, and when the bucket was put back to an older copy.

   **20,000 people** (40,047 records, over WiFi and TLS), on the F8:

   | | |
   |---|---|
   | First load, into an empty store | 4 min 26 s |
   | Current again after a restart | 0.1 to 1.6 s after connecting, 15 to 18 s after the reset |
   | Reading it all again | 1 min 55 s; 2 min 15 s with taps going |
   | Opening the store at a start, when no tap is answered | 14 s |
   | A tap on the board during that reading | 28 ms, 1 s when a collection falls on it |
   | The same over NATS | 255 ms, 1.2 s at most |

   All 702 taps while it read everything again were granted. Cards revoked,
   deleted or made again while the board was off were decided right after the
   short restart. After an update of the firmware, a card revoked during the
   restart can still work for **up to about two minutes**.

   **TLS** (built): on for every server but one written as `nats://`. The
   certificate must be for that name, in date, and signed by the CA given at
   setup, or by a public one. On the F8, over WiFi, a server with another CA,
   name or an expired certificate is refused, and so is one without TLS. A
   handshake takes 1 s (1.5 s for a public certificate), taps stay under 35 ms
   meanwhile, and a sync takes about 5 s.

   nats-esp32 up to 3.0.1 has a hole here: the server asks for TLS in plain
   text, and whoever took that out got the card values and the login in the
   clear. 3.0.2, which the board uses, closed it.
5. **OSDP readers** (built): `Board.Bus` runs the core's OSDP machine, and
   `main/rs485.c` is the serial port. The board is always what the Linux
   controller calls `reader: both`: a portal's `reader_address` says whether it
   has a reader. A poll leaves no garbage, or the collector would stop every
   door for a second every few minutes. On the F8, a stand-in reader on a second
   serial port of the chip gave 24 cards of 24, each decided in about 45 ms, and
   came back after a silence. **A real reader is still to be tried**, and with it
   the RS485 transceiver, which must switch direction by itself.
   With it, **the screen's blanking** (built): after 10 minutes it is lit for
   only 10 seconds of each minute, since the button is hard to reach.

The ESP-IDF app around the core. Each piece turns hardware or network into
events, or effects into hardware or network:

- **NATS** over the W5500, with [nats-esp32](https://github.com/stone-age-io/nats-esp32):
  the KV watch (puts and delete markers into the core), commands, events out,
  heartbeat, the status shadow, health requests.
- **Relays and inputs** on the PCF8575, with the same fail-safe rules as
  [hardware.md](hardware.md#fail-safe-behaviour).
- **Readers:** OSDP on RS485: the UART and a timer around the core's OSDP
  machine (see the decision above).
- **The store:** the spike's log, plus the cache freshness stamp and age limit,
  and compaction when idle, a step at a time.
- **Timers:** the core asks for a wake-up time; the shell sets one.
- **The collector, when it is quiet.** A collection stops the module for about
  1 s, and comes by itself every several hundred taps, when memory fills. So the
  main loop waits up to 5 s for its next event. If none comes, and it has
  handled 100 or more since the last collection, it runs one (built). The count keeps it from running after every tap. A rush with no quiet
  gap still collects when it must, as now. Both numbers are guesses to tune in
  Phase 6. No schedule, and nothing that knows about doors.
- **The clock:** read the DS3231 at boot, set it from SNTP (see
  "No time, no entry" above).
- **The screen:** a 128x64 SSD1306, for the installer standing at the panel.
  Proposed: the controller code, IP address, NATS up or down, whether policy is
  synced, cached or still loading, the time and whether it can be trusted, and
  any fault. It shows no credential value and no cardholder name: anyone who
  opens the panel can read it. After 10 minutes it is
  lit for only 10 seconds of each minute, since an OLED burns in. A
  missing or failed screen must never hold up a door.
- **A trap:** lock every door, log it, and restart the board (built). Restarting
  all of it leaves nothing half done.
- **A model profile** for the F8 (and B8) in [hardware.md](hardware.md).

The F8's wiring, from KinCony's
[pin list](https://www.kincony.com/forum/showthread.php?tid=7983). On our board
the PCF8575, screen and clock answer at these addresses
([`spike/f8`](../spike/f8) tests them), and the screen is readable and the
right way up with that test's settings. The clock had lost its time when first
read, so its battery is still to be checked. The EEPROM, W5500 and RS485 are
not checked yet:

| Part | Where |
|---|---|
| I2C bus | SDA GPIO8, SCL GPIO18 |
| PCF8575 (0x24) | inputs 1 to 8 on P0 to P7, relays 1 to 8 on P8 to P15 (ESPHome's config treats both as active low) |
| SSD1306 screen, DS3231 clock, 24C02 EEPROM | 0x3C, 0x68, 0x50 |
| W5500 | CLK 42, MOSI 43, MISO 44, CS 41, INT 2, RST 1 |
| RS485 | RX 17, TX 16; no direction pin is listed |
| Download button | GPIO0, as on every ESP32-S3 |

Each relay also has a **manual switch**, which works without the firmware. By
KinCony's forum it can only force the relay on, as a second switch beside the
firmware's, and the firmware cannot see it: the screen and accessd show what the
firmware asked for. So it opens a strike and keeps it open, through a lockdown
too, and it keeps a maglock locked. It is no way out: that must cut the maglock's
power. Put the board in a locked enclosure.

GPIO43 and 44 are also ESP-IDF's default console UART. The shell must put its
console on USB only, or it will fight the W5500.

Gaps the spike left, to close here: deleting graph records (portals, groups,
and so on), and the board's policy watch on `kv_mirror()` (below).

`ACC_POLICY` keeps delete markers for good, so a box that was offline still
sees a delete (checked against a real server). The bucket has history 1 and no
TTL, so a delete marker is the key's last message and stays until someone
purges it. Nothing in accessd purges, and accessd's `CreateOrUpdate` at start
puts back the no-TTL config. A `WatchAll` (deletes not ignored) replays the
marker before its sync point, and the PolicyStore removes the key. Rule: never
give `ACC_POLICY` a max age or marker TTL, and never `PurgeDeletes` it, or a box
offline across the purge keeps a revoked card.

The board gets the same replay from nats-esp32's `kv_mirror()`: `kv_watch` is
a plain subscription that never sees a delete made while the board was
offline, while a mirror is an ordered consumer on `KV_ACC_POLICY` that
replays every key's last entry, delete markers included, says when it has
caught up (`on_synced`, the cache's freshness stamp), and carries on from its
last revision after a reconnect or a gap. The board keeps the last
revision in its store and starts after it on boot, getting only the changes
since. Its NATS role needs `$JS.API.CONSUMER.CREATE.KV_ACC_POLICY.>` and
`$JS.API.CONSUMER.MSG.NEXT.KV_ACC_POLICY.>` (the mirror pulls), and
`$JS.API.STREAM.INFO.KV_ACC_POLICY` to see when the bucket was made.

Done when: every row of [What works with NATS down](controller.md#36-what-works-with-nats-down)
behaves as on Linux, except what the parity decision leaves out.

## Phase 5 — security, updates, provisioning

Decide these before the first board is installed: changing the partition table
later needs a USB reflash on site.

- **TLS** to the NATS server: built, see Phase 4.
- **Partitions** (built): two app slots of 3 MB (the image is 2.2 MB), NVS, a
  place for its keys, and 9.9 MB for the store. The table sits at `0x10000`, so
  that a bootloader with secure boot still fits below it.
- **Updates** (built): a request on `cmd.ctrl.{code}.update` names an object in
  `ACC_FIRMWARE`. The board accepts only an image signed with the key of the one
  that runs, and restarts into it. If that does not reach the server within 10
  minutes, or crashes, the one before it comes back. On the F8: an update takes
  18 s, an image with another key or one changed byte is refused, and firmware
  that could not reach the server was rolled back. Firmware that crashed at its
  start was too: the old one was running again 0.8 s after the crash, and on NATS
  17 s after the update. Firmware that crashes only after it has reached the
  server is not rolled back. Taps over NATS took about 1 s
  meanwhile, 1.8 s at most, since flash and network share one task.
- **Credentials from the platform** (built, with stone-esp32 0.3.3): the board
  signs in as its Thing over HTTPS, at its first start and whenever the NATS
  server refuses its login. The platform's key and a device-held key both work.
  It keeps the login, so a restart does not need the platform. Unlike
  [on Linux](configuration.md#21-credentials-from-the-platform) it keeps the
  Thing's password too, and does not poll. On the F8: connected 6 s after a first
  start, and 3 s after its key was revoked, with a new key. A wrong password or
  another Thing's login is refused.

## Phase 6 — field test

A soak on a real door: days of taps, NATS outages, reboots, and power pulls,
with the event stream checked against what happened at the door.

**On a bench first** (done, December 2026): the F8 ran on WiFi with
[the soak test](../firmware/esp32/soak/README.md), 1,002 cards and nothing wired
to it. Two runs, of 12 and 52 hours without a restart:

- About 14,600 taps while it was connected: every one decided as its policy said,
  none missing, none twice.
- 30 outages in the second run, of 10 seconds to 2 hours, refused or silent. It was
  back within 3 s of the end of each, with the card changes made meanwhile. It lost
  no connection by itself.
- Free memory was level at 132 KB after the first few hours, through 31 reconnects. The
  lowest it reached was 80 KB, during the update.
- It never restarted by itself. After 52 hours, an update over NATS took 18 s, and
  the board was back 9 s after that.

The checker counted 1,410 wrong decisions on the Sunday. The board was right: the
test's schedule left Sunday out (days are 1 to 7, not 0 to 6), and taps were allowed
as soon as that was corrected. The soak was planned for three days, and ended early
because nothing was changing any more. It says nothing about what takes weeks, such
as a millisecond counter that overflows after 25 or 50 days: there is none in our
code, but the libraries were not checked.

**Then over TLS**, for an hour, since only reconnecting is different there: the
connection was cut 20 times in a row, twice over. The board was back in 2 to 3 s
nearly every time (once 7 s at most), no decision was wrong or missing, and memory
settled: nothing leaks. An update over TLS took 20 s.

It did find that one reconnect left only 26 KB of internal memory free, where 66 KB
is usual. The TLS buffers were there, and so are WiFi's, which can grow by about
100 KB; which of them grew was not seen. TLS now keeps its buffers in PSRAM
(`sdkconfig.defaults`). The same 20 cuts then left 90 KB at the least, and 132 KB
between them, as without TLS.

Still to do: the real door, with its inputs, power pulls, Ethernet and an OSDP
reader.

## Not building

- **An SD card store.** Removable, unencrypted by default, and fragile on power
  loss. It may come back later as an offline event log, which the Linux
  controller does not have.
- **A cache of recently used cards in RAM.** A lookup is a few flash reads. A
  second copy is one more thing that can say a revoked card is active. Only if
  Phase 1 shows a need.
- **A second `Decide` in C.** That is the drift this plan exists to prevent.
- **Records in the module's heap, or one file per record.** Measured and
  dropped in Phase 0.

## Sizing

| Phase | Size | Depends on |
|---|---|---|
| 1 | A day, once the board is here | the board |
| 2 | The largest: most of `internal/controller` moves, with its tests | nothing |
| 3 | Small | Phase 2 |
| 4 | Large: the shell, plus the open decisions | Phases 1 and 2 |
| 5 | Medium, mostly configuration and provisioning | Phase 4 |
| 6 | Calendar time more than work | Phase 5 |

Phases 1 and 2 are independent, so Phase 2 can start before the board arrives.
