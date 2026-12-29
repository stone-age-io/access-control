# Hardware & Readers

This page covers how an `access-controller` drives physical doors: the relays
it energizes, the door inputs it reads, and the readers that deliver
credentials. The authorization decision is a pure function that runs centrally
and at the edge (`internal/policy`), and is not covered here. For the config
keys that select hardware, see [Configuration Reference](configuration.md).
For everything else the box runs (boot, offline behaviour, its status page),
see [Edge Controller (access-controller)](controller.md).
The design rationale for the driver layer is in the repo's `CLAUDE.md`.

---

## 1. Supported Boards

| Board | Model string | Transport | Relays | Inputs | Status |
| :--- | :--- | :--- | :--- | :--- | :--- |
| KinCony Server-Mini (Pi CM4) | `kincony-server-mini` | native GPIO char device | 8 | 8 | pin map verified; polarity bench-item |
| KinCony Pi5R8 (Pi CM5) | `kincony-pi5r8` | MCP23017 over I2C | 8 | 8 | pin map and polarity from KinCony config; relays 1–2 and IN1 bench-tested |
| KinCony F8 (ESP32-S3) | `kincony-f8` | PCF8575 over I2C, by its own firmware | 8 | 8 | relays bench-tested; inputs are a bench item |

Finish the [bench checklist](#8-bench-checklist) before you use any of them on a
door. Which to use is in [Choosing a Controller](choosing-a-controller.md).

The first two run `access-controller` on Linux. Each supports three reader
options: a simulated NATS reader (the default), a real OSDP reader on the
board's RS485 bus, or both at once (see [§6](#6-readers)). The F8 runs its own
firmware with the same rules, and has no config file: see
[§9](#9-kincony-f8-esp32-s3). What the sections before it say about drivers and
`controller.*` keys is about the Linux boards.

---

## 2. The I/O Model

### Logical indices, not physical lines

A portal record carries **logical** 1-based indices (`lock_relay`, `dps_input`,
`rex_input`) plus the `controller` that drives it. Aux points carry the same
(`relay_index` / `input_index`, see [§5](#5-auxiliary-io-and-the-fire-input)).
The controller resolves those indices to physical lines through the
**profile** (`internal/drivers/hardware`) named by its local
`controller.model`.

So rewiring a door to a different relay, or swapping the box for a spare, is a
policy edit. The controller's local config is just its identity
(`controller.code`) and hardware selection (`controller.driver` /
`controller.model`). Logical index *N* maps to the board's labelled **OUT*N***
/ **IN*N***.

> [!WARNING]
> **Keep the two `model` values in step**
> The console uses the `controllers` record's `model` (through
> `GET /api/models`) to draw the controller I/O map and bound the index
> pickers. Nothing checks it against the box's `controller.model`.

### Transport comes from the model

`controller.driver: mock` (the default) drives no I/O.
`controller.driver: gpio` means "real hardware", and the `model`'s
`Profile.Transport()` then selects the backend: native GPIO
(`internal/drivers/gpio`) or MCP23017 I2C (`internal/drivers/i2c`). Neither the
binary nor the config differs per board.

### Polarity

Polarity is encoded per line in the profile, not in config:

- **Relays are active-high on the Server-Mini and active-low on the Pi5R8.** A
  logical "energize" (relay ON) drives the line high on the first and clears the
  latch bit on the second. The driver arms and releases a relay de-energized,
  except a maglock's lock relay, which `lock_type` inverts (below).
- **Inputs are active-low with pull-up.** The isolated input asserts by pulling
  to GND, and an open contact reads inactive. The driver enables a pull-up and
  treats the low state as "active" (GPIO `AsActiveLow`; MCP23017 `IPOL`).

### Wiring sense

On top of the board polarity, each portal and aux record says how *this* site
is wired. The backend XORs it into the line's active-low (`drivers.PortalIO`),
so a contact wired the other way is a field edit, not a rewire:

| Field | Values (default first) | Effect |
| :--- | :--- | :--- |
| `portals.dps_contact` | `nc` · `no` | Door-position contact. `nc` = closed when the door is shut; `no` inverts. |
| `portals.rex_contact` | `no` · `nc` | Request-to-exit contact. `no` = closed when pressed; `nc` inverts. |
| `aux_input.contact` | `no` · `nc` | Aux input contact; `nc` inverts. |
| `portals.lock_type` | `strike` · `maglock` | `strike` is fail-secure (energize to unlock). `maglock` is fail-safe (energize to **lock**), so it inverts the lock relay: it idles energized and drops for a grant. |
| `portals.rex_unlock` | off · on | Off: REX only opens the authorized-open window (egress is mechanical). On: a REX press also pulses the lock for the portal's `pulse_seconds`. |

Changing any of these except `rex_unlock` (or an index) re-arms the portal's
lines with the new polarity; `rex_unlock` is read on each REX press. Aux
outputs take no `lock_type`, so they are always driven energize-to-activate.

### Fail-safe behaviour

- Each lock relay starts in its idle (locked) state when armed: for a strike
  that is de-energized, for a maglock energized. On disarm and on graceful
  shutdown (`Close`) the driver writes the idle state and then lets go of the
  line: the GPIO backend releases it, and the I2C backend returns the pin to a
  high-impedance input. What the relay does after that depends on the board,
  so confirm on the bench whether a maglock stays powered. Egress stays
  hardware-owned.
- A killed process runs no cleanup (the MCP23017's output latch keeps its last
  value). The next boot drives every line it arms back to idle before using
  it, and it arms at boot rather than at the first sync: the controller
  writes a bindings snapshot after every live sync and, with no usable offline
  cache, arms this box's portals from it before policy arrives (see
  [Bindings snapshot](controller.md#34-bindings-snapshot)). Only a box that
  has never synced, or has lost its data directory, waits for policy.
- An unknown `controller.model` stops the controller at boot when
  `driver: gpio` or `reader: osdp`/`both` needs the profile.
- A lock relay index that is unset (`0`) or not on the board is rejected, and
  so is an undefined input index. An input index of `0` means "not wired" and
  is skipped.
- A portal whose hardware or reader fails to arm is left fully unarmed (no
  lock, no reader) and retried on the next policy change.
- An I2C input read error keeps the last known state.
- A pulse defaults to **5 s** when neither the portal nor the command sets one.

### Physical state

What a door's lock does in each situation. "Armed at idle" is what the code
writes; a cell that depends on what the board does with a line the controller
is not driving says **verify on the bench**, because nobody has measured it
yet.

| Situation | Strike (fail-secure) | Maglock (fail-safe) |
| :--- | :--- | :--- |
| First boot (no snapshot) | Not driven until policy syncs. Board power-on level: verify on the bench. | Not driven until policy syncs, so unpowered and **unlocked** unless the board drives the relay on by default: verify on the bench. |
| Boot with NATS down + bindings snapshot | Armed at idle (unpowered, locked) at boot. Taps deny, lock commands refused. | Armed at idle (energized, **locked**) at boot. Taps deny, lock commands refused. |
| Boot with NATS down + fresh full cache | Armed at idle at boot, then the cached posture applies (`unlocked` holds it open). | Armed at idle (locked) at boot, then the cached posture applies (`unlocked` releases it). |
| Process killed while held open | Not written. I2C: the latch stays energized (open) until the restart re-arms it. GPIO: what a released line does: verify on the bench. | Not written. I2C: the latch stays de-energized (unlocked) until the restart re-arms it. GPIO: verify on the bench. |
| Graceful stop | Idle written (unpowered), then the line is released. After release: verify on the bench. | Idle written (energized), then the line is released (I2C: high-impedance input). Whether it stays powered: verify on the bench. |
| Reboot with NATS down | Not driven while the OS boots (verify on the bench), then as the bindings-snapshot or cache row. With neither, as first boot until NATS returns. | Same: unlocked while the OS boots unless the board says otherwise (verify on the bench), then **locked** from the controller's start with a snapshot. |

The window between process start and the first arm (config load, NATS
connect attempt, driver open) is short but not zero, and is part of every
"boot" row above.

### Door monitoring

DPS (door-position) and REX inputs feed the controller's per-door state
machine (`internal/core/door.go`, driven by `internal/controller/runtime.go`):

- A grant or REX press opens a **10 s** authorized-open window. A door-open
  inside it is normal passage and starts the held-open (DOTL) timer from the
  portal's `held_open_seconds`, where `0` disables held-open. A door-open
  outside the window raises `forced`. If the portal is a member of an armed
  area, it also raises that area's `intrusion`.
- `held` fires once per open episode, and `held_clear` when the door closes.
- `no_entry` (a grant whose window passed with no door-open) is reported
  10 to 20 s late, on the hold-eval tick. It fires only where an open is
  observable: the portal has a `dps_input` **and** the box runs a real driver.
  Under `driver: mock` there are no door inputs, so it never fires.
- Door state reads *unknown* until the first DPS edge. GPIO inputs get a 5 ms
  kernel debounce; I2C inputs are polled every ~50 ms.

The held-open threshold, wiring sense, and relay and input indices ride the
**portal record** in policy, never the pure decision.

---

## 3. KinCony Server-Mini (CM4)

Model string `kincony-server-mini`. Native GPIO: 8 relays and 8 isolated
inputs wired directly to the CM4's Broadcom GPIO, driven over the Linux GPIO
character device through `go-gpiocdev` (**no cgo**). The chip is `gpiochip0`
(the BCM2711 bank), and line offset = BCM number.

Relays (logical → BCM):

| Logical | Label | BCM | | Logical | Label | BCM |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| relay 1 | OUT1 | 5 | | relay 5 | OUT5 | 6 |
| relay 2 | OUT2 | 22 | | relay 6 | OUT6 | 13 |
| relay 3 | OUT3 | 17 | | relay 7 | OUT7 | 19 |
| relay 4 | OUT4 | 4 | | relay 8 | OUT8 | 26 |

Inputs (logical → BCM):

| Logical | Label | BCM | | Logical | Label | BCM |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| input 1 | IN1 | 18 | | input 5 | IN5 | 12 |
| input 2 | IN2 | 23 | | input 6 | IN6 | 16 |
| input 3 | IN3 | 24 | | input 7 | IN7 | 20 |
| input 4 | IN4 | 25 | | input 8 | IN8 | 21 |

The pin map is **verified against KinCony's published CM4 pin definition**.
Relay and input **polarity** follows the board's wiring convention; confirm it
on the bench before production.

Other peripherals the board breaks out:

- **RS485** on BCM 14/15 (`TXD0`/`RXD0`), exposed as `/dev/ttyAMA0`. This is
  the OSDP reader bus for this model.
- **I2C-1** on BCM 2/3.
- A 433 MHz receiver on BCM 27.

---

## 4. KinCony Pi5R8 (CM5)

Model string `kincony-pi5r8`. All 16 relay and input lines hang off a **single
MCP23017 I2C expander at `0x20` on bus 1 (`/dev/i2c-1`)**. The CM5's native
GPIO is not used for door I/O. The bus is driven by the pure-Go **periph.io**
stack (no cgo).

The MCP23017 has no host-side edge delivery unless its INT line is wired to a
GPIO, so inputs are read by **polling** (~50 ms): one goroutine samples the
input ports and emits an event on each change.

The MCP23017's two 8-bit ports split the I/O, with inputs on Port A and relays
on Port B:

| Logical | Label | MCP23017 pin | Port |
| :--- | :--- | :--- | :--- |
| input 1–8 | IN1–IN8 | 0–7 | A (pull-up, active-low) |
| relay 1–8 | OUT1–OUT8 | 8–15 | B (active-low) |

So relay *N* = pin `7+N` and input *N* = pin `N-1`. Relays that share Port B's
output latch are written through a cached shadow register, so driving one
relay never disturbs the others.

The topology (chip, address, bus, port split) and the relay polarity come from
KinCony's published configuration, which inverts all eight outputs. A
[bench report](https://github.com/stone-age-io/access-control/issues/22) on one
board agrees for relays 1 and 2 and IN1, and found no expander at `0x22`, an
address that KinCony's Node-RED flow names but wires to nothing.

Before you wire one:

- **Feed +12 V to the digital input COM terminal.** A contact then closes the
  input to supply negative. In the bench report, IN1 read nothing with COM
  unconnected.
- **Avoid IN8 for a door contact, REX or fire input until you have tested it.**
  It is on GPA7, which the MCP23017 datasheet calls output-only, although
  KinCony uses it as an input.
- **A CM5 Lite that does not boot from microSD** may have DIP switch 3 on. The
  bench unit came that way, and booted with it off.

Other devices on the same bus (the driver claims only `0x20`): an ADS1115 ADC
at `0x48` and an SSD1306 OLED at `0x3C`. Serial ports:

- **RS485** on `/dev/ttyAMA2` (CM5 UART2, GPIO 4/5). This is the OSDP reader
  bus for this model.
- **RS232** on `/dev/ttyAMA0`.

---

## 5. Auxiliary I/O and the Fire Input

The relays and inputs a portal does not use are available as standalone
points. They are bound to a controller in policy like portals, and armed by
the controller's `AuxManager`:

- **`aux_output`**: a relay (`relay_index`) driven by `cmd.output` on
  `acc.{location}.cmd.auxout.{code}.output`, with `on` / `off` (standing
  state) or `pulse` (seconds from the command, else the record's
  `pulse_seconds`, else 5 s).
- **`aux_input`**: an input (`input_index`, `contact`) whose edges arrive on
  the same input stream as DPS and REX. Its `point_type` decides what an edge
  means:
  - `monitor` (the default) is observe-only.
  - `intrusion` raises its area's `intrusion` alarm on an active edge while
    the area is armed.
  - `tamper_24h` raises it whatever the arm-state.
  - `fire` is the location's fire-alarm interface.

### The fire input

Fire is an aux input, not a driver. There is no fire-specific interface or
board line. Wire the fire panel's dry contact to any free input and create an
`aux_input` with `point_type: fire`.

The owning controller publishes `acc.{location}.evt.fire` on **both** edges,
and every controller at that location applies it. While it is asserted, door
and intrusion alarms are suppressed, but only if the location sets
`fai_suppress`. `held_clear` is never suppressed. Software never unlocks for
fire: the panel's relay drops maglock power directly.

> [!NOTE]
> **Aux inputs report edges only**
> Like DPS, a point is assumed inactive when armed. A contact that is already
> asserted when the box boots (a fire panel already in alarm, an open zone) is
> not reported until it clears and asserts again.

---

## 6. Readers

`controller.reader` picks how credentials arrive, independent of the lock and
door driver (the strike and DPS/REX stay on that driver either way). Each tap
event carries a `source` (`nats` / `osdp`, or `command` / `badge` for a
commanded grant), so a physical read can be told apart from a NATS-published
tap in the audit trail.

| Mode | Credentials come from |
| :--- | :--- |
| `nats` (default) | Simulated taps on NATS. No reader hardware. |
| `osdp` | A real OSDP reader on the model's RS485 bus. |
| `both` | NATS for every portal, plus OSDP for the portals with a physical reader. |

### `nats`

Simulated taps are published to `acc.{location}.tap.{type}.{thing}` (see
[Wire Protocol](protocol.md)). Drive it with `nats pub` for development and
integration.

### `osdp`

The controller is the ACU/CP and polls a real OSDP reader on the model's
RS485 bus at 9600 baud (`/dev/ttyAMA2` on the Pi5R8, `/dev/ttyAMA0` on the
Server-Mini).

- All readers on the bus share the one port. Each portal's reader sits at its
  `reader_address` (OSDP PD address `0`–`126`, default 0).
- Two portals claiming one address, or a portal with `reader_address: -1`,
  fail to arm under this mode, so that portal is not driven at all.
- A card from an address no portal claims is dropped.
- The engine is pure Go, no cgo: the protocol machine is `internal/core/osdp`
  (shared with the ESP32 build), the serial loop `internal/drivers/osdp`. It mirrors
  libosdp's CP design. A reader goes offline after 8 retries (the ninth
  consecutive failed exchange) and is re-initialized 10 s later.

> [!NOTE]
> **v1 is clear-text**
> OSDP Secure Channel (SCBK/AES) is a planned fast-follow. See the
> secure-channel bench item below.

### `both`

NATS serves **every** portal, and OSDP serves the portals with a physical
reader. `reader_address >= 0` puts the portal's reader on the bus at that
address. `-1` makes the portal NATS-only, and it never touches the bus. Taps
from both readers feed one stream (`internal/controller/multireader.go`). Use
this when some of a box's portals have a physical reader and some do not.

### OSDP bench items

- **RS485 direction.** v1 assumes the board's auto-direction transceiver. If a
  board needs explicit DE/RE toggling, add the `TIOCSRS485` ioctl at port open
  (`internal/drivers/osdp/transport_linux.go`).
- **Credential format.** A card read maps to the lowercase hex of the raw card
  bytes. Decimal and Wiegand decoding depend on the reader's bit order, and
  are deferred until confirmed against a physical reader.
- **Secure channel.** Many readers ship secure-channel-required; v1 bring-up
  may need the reader in clear-text or install mode.

---

## 7. Adding a Board

The driver layer is data-first. A new board that uses an **existing
transport** is just a new `Profile`:

1. Add a `Profile` to `internal/drivers/hardware` (`profile.go`): the `relays`
   and `inputs` maps, each line a `LineSpec` (`gpioRelay`/`gpioInput` for
   native GPIO, `i2cLine` for an expander), plus `serial` (the RS485
   `SerialPort`) if the board can host an OSDP reader. Keep logical index
   *N* = OUT*N* / IN*N*.
2. Widen the `controllers.model` select with a new additive migration in
   `pbmigrations`, and add the model to
   [Configuration Reference](configuration.md).
3. Add it to the UI's model list: the `ControllerModel` union
   (`ui/src/types/pocketbase.ts`), `MODELS` in `ControllerFormView.vue`, and
   the transport label in `reports/WiringReport.vue`. Then rebuild the
   embedded UI. The I/O map and index pickers need nothing: they read
   `GET /api/models`, which is built from the compiled-in profiles.
4. Nothing else is needed for an existing transport. `Profile.Transport()`
   routes the new model to the matching backend.

A board on a **new transport or expander chip** also needs a backend that
implements `controller.PortalHardware` + `controller.AuxHardware` +
`drivers.DoorInput` + `Close()` (the GPIO and I2C packages are the two worked
examples). It also needs a `hardware.Backend` value and a case in the backend
selection in `cmd/access-controller/main.go`.

---

## 8. Bench Checklist

Before you trust a board in production, confirm on the bench:

- **Relay polarity.** Energizing a logical relay closes the strike circuit
  (the Server-Mini profile assumes active-high; the Pi5R8 is active-low). For a
  maglock portal (`lock_type: maglock`), confirm the idle state holds the door
  locked and a grant drops it.
- **Input polarity and contact sense.** With the default `dps_contact: nc`, a
  shut door reads "closed". A REX press reads active with `rex_contact: no`.
  If the site is wired the other way, set the field; do not rewire.
- **Fire input.** Asserting the panel contact publishes `evt.fire` for the
  location (and suppresses alarms if `fai_suppress` is set). Clearing it
  publishes the clear.
- **Pi5R8 only.** Relays 3–8 and IN2–IN8, IN8 above all, and whether the ~50 ms
  poll latency is acceptable for REX and forced detection.
- **F8 only.** All eight inputs, the wired network port, and a power cut with the
  clock battery fitted: taps must work again before the network is back.
- **OSDP.** The RS485 direction, credential format and secure-channel items in
  [§6](#osdp-bench-items).
- **Physical state.** Each "verify on the bench" cell in
  [Physical state](#physical-state), with one strike and one maglock on a
  meter or a real door:
  - power-on with no controller running (relay level before anything drives
    it);
  - first boot with no `./data/bindings.json`, NATS down;
  - boot with NATS down and a bindings snapshot (the maglock should lock
    within seconds of start, the strike stay locked, a tap deny);
  - `kill -9` while a strike is held open, then the restart;
  - `systemctl stop` (graceful): does the maglock stay powered after the line
    is released;
  - host reboot with NATS down.

The console's **Reports → Wiring / As-Built** sheet lists every portal and aux
point's binding, contact sense, and lock type, grouped by location. It is the
commissioning record to check the bench against.

---

## 9. KinCony F8 (ESP32-S3)

Model string `kincony-f8`. It has no Linux, only our firmware. How to set it
up, read its screen and update it is in [KinCony F8](f8.md). Portals and aux points are bound to it in the console
like to any controller. `access-controller` refuses to start with this model.

All relays and inputs are on one PCF8575 I2C expander at `0x24`, active low both
ways:

| Logical | Label | PCF8575 pin |
| :--- | :--- | :--- |
| input 1–8 | IN1–IN8 | P0–P7 |
| relay 1–8 | OUT1–OUT8 | P8–P15 |

What else differs from a Linux board is in
[Choosing a Controller](choosing-a-controller.md). For the wiring, know this:

- **Readers** are always `both`: every portal takes taps over NATS, and one with
  a `reader_address` of 0 or more has an OSDP reader on the RS485 port too.
- **Each relay has a manual switch** that can only force it on. The firmware
  cannot see it: it opens a strike whatever the policy says, and keeps a maglock
  locked.

> [!WARNING]
> **Keep it in a locked enclosure**
> Its flash is not encrypted. Whoever takes the board can read its card values
> and logins, and whoever reaches its USB port can replace its firmware.

What is still to be tried on it is in the [bench checklist](#8-bench-checklist).

---

## 10. Where to Go Next

- Which board to use: [Choosing a Controller](choosing-a-controller.md)
- Setting up and using the F8: [KinCony F8](f8.md)
- What runs on each Linux box, offline behaviour and its status page: [Edge Controller (access-controller)](controller.md)
- The config keys that select a driver, model and reader: [Configuration Reference](configuration.md)
- Tap, command and fire subjects and payloads: [Wire Protocol](protocol.md)
- Who may edit portals, controllers and aux points: [Operators & Authorization](operators.md)
- The system overview: [Access Control](../README.md)
