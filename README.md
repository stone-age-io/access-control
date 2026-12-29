# Access Control

`stone-access` is a standalone, NATS-native physical access control (PACS) app
built on the [Stone-Age.io](https://stone-age.io) platform. It does RBAC door
control with schedules, deny-override and edge autonomy, using the platform's
primitives: NATS core, KV, JetStream and a PocketBase control plane.

The authorization decision is a small **pure function** over an in-memory
policy graph (`internal/policy`), not a rules engine. It runs on the edge
controller, next to the door, so a door keeps working when the network does
not.

> [!NOTE]
> **v1 status**
> The reader is selectable per controller (`controller.reader`): a
> **simulated NATS reader** (`nats`, the default; taps arrive over NATS, for
> dev), a real **OSDP reader** on the model's RS485 bus (`osdp`; pure Go, no
> cgo, clear text in v1, with Secure Channel to follow), or `both` (NATS for
> every portal plus OSDP for each portal with a `reader_address`). The **lock
> and door inputs have real drivers** beside the mocks: native GPIO
> (`internal/drivers/gpio`, KinCony Server-Mini / CM4) and MCP23017 over I2C
> (`internal/drivers/i2c`, KinCony Pi5R8 / CM5). Door monitoring (forced,
> held-open, granted-but-no-entry) and controller heartbeat and health are
> implemented.

![The accessd overview: alarms, controllers and recent badge taps](docs/images/overview.png)

---

## Two Binaries

The system is two programs that share nothing but NATS.

| | `accessd` | `access-controller` |
| :--- | :--- | :--- |
| **Runs** | Once per deployment, centrally | Once per edge box, beside the doors |
| **Is** | The system of record: PocketBase, the management console, the badge tier | The decision point: reads cards, decides, drives locks and watches doors |
| **Writes** | Policy records, mirrored to NATS KV; the events projection; arm-state overrides | Events to JetStream; its own status shadow; heartbeats |
| **Reads** | Events, status and heartbeats from every controller | The policy KV, into memory |
| **Sends** | Email, webhooks, operator commands | Nothing outside NATS |
| **Web UI** | The console at `/` (port 8090) | An optional read-only `/status` page, localhost by default |
| **Page** | [Central Service (accessd)](docs/accessd.md) | [Edge Controller (access-controller)](docs/controller.md) |

`accessd` never decides a physical tap and `access-controller` never writes
PocketBase. Policy flows down through KV, and events and state flow up through
JetStream and the status KV. The [Wire Protocol](docs/protocol.md) is the whole
contract between them.

A [KinCony F8](docs/f8.md) board is the third kind of box: an ESP32 without an operating
system, which runs the controller as firmware instead of the `access-controller` program.
You set it up over USB and update it from the console. See
[Choosing a Controller](docs/choosing-a-controller.md).

---

## What It Does

- **Doors decided at the edge.** User → roles → access groups → portals, areas
  and aux outputs under one schedule, with holiday calendars observed. Deny
  overrides, and anything unknown fails closed. Postures (secure, unlocked,
  free access, lockdown, disabled) are standing or scheduled. An optional
  offline cache lets a controller rebooted with NATS down decide on last-known
  policy.
- **Intrusion-lite areas.** Arm and disarm are separate rights. Areas support
  scheduled auto-arm, entry-disarm on a valid badge, and intrusion alarms from
  motion or tamper inputs or a forced member door. A fire-alarm contact is an
  aux input that can suppress alarm noise at its site. Hardware owns egress.
- **One event stream.** Every tap, alarm, arm transition and controller
  online/offline flip is a JetStream event. The console projects them into its
  Events timeline and Alarm Console (acknowledge, deep-link).
- **Notifications.** Opt-in alarm, fire and offline email (per source *and* per
  operator, by type and location), a bounded re-page for alarms nobody
  acknowledges, and a webhook that POSTs each pageable event as JSON to
  PagerDuty, Slack, ntfy or an ITSM queue.
- **A badge for the people it is about.** Cardholders and visitors sign in to
  see their own pass. Where an operator opts in, they can unlock, arm or pulse
  remotely. The same decision function as a physical tap authorizes every
  remote action.
- **An auditable control plane.** Operator capabilities, a change log of every
  policy edit, and a simulator that answers "would this card open that door".

---

## Try the Demo

A fresh `accessd` has two doors and one cardholder. That proves the decision
function runs and not much else. One command fills it (with a config of your
own; see the note under [Build and Run](#build-and-run)):

```bash
./accessd migrate up
./accessd demo-seed --confirm
```

You get Northwind Traders across three sites: four controllers spanning both
board models, ten portals (including a maglock on a freezer door and a vehicle
gate), four areas (two arm themselves overnight on a schedule), aux inputs
covering the monitor, intrusion and 24h-tamper point types, a holiday calendar,
eight roles, six access groups, fifteen cardholders (thirteen with badge logins,
three of them visitors in three different pass states), and a backdated event
history that always carries **eight distinct decision reason codes** plus three
unacknowledged alarms.

Every demo login is `demo1234`, including the console operator
`admin@local.dev` that the seed creates. Sign in at `/login?as=badge` as
`elena@northwind.example` (warehouse: can arm *and* disarm) and
`priya@northwind.example` (cleaning: can arm, **cannot** disarm) to see why arm
and disarm are two rights rather than one checkbox.

The three site codes (`KC-DC1`, `KC-OFFICE`, `SGF-XD2`) are the ones the
[Stone Age platform](https://github.com/stone-age-io/platform)'s own
`demo-seed` writes for its Northwind organization, and every controller and
portal code above is also a Thing in that platform's inventory. Seed both and
the two apps describe one company: a door here and a Thing there are the same
door, and its QR label resolves in either.

The seed is idempotent, so a re-run tops up rather than duplicating.

> [!WARNING]
> **`--confirm` is the only safety mechanism**
> `demo-seed` ships in the binary you run in production, and it creates people
> holding working credentials on real doors.

### Making It Move

[`demo/rules/`](demo/rules) holds
[rule-router](https://github.com/skeeeon/rule-router) scheduler rules that keep
the estate busy: badge taps at all ten portals, operator door-pops, a nightly
gate lockdown, yard lighting, alarms and a fire drill. They publish to the
**reader** subject, so running controllers decide each one for real. The reason
codes on the Events screen are the ones `policy.Decide` produced, and editing an
access group changes what the next tap returns. See [Demo Data](demo/README.md).

---

## Build and Run

> [!NOTE]
> **Point the configs at your NATS first**
> Every `accessd` command, `migrate` and `demo-seed` included, loads
> `config/accessd.yaml` (relative to the working directory) unless `SA_CONFIG`
> names another file, and the controller loads `config/controller.yaml` unless
> `-config` does. In a checkout both are annotated examples: they point at `nats.example.com` and name a `credsFile`,
> and a binary refuses to start while a named creds file is missing. Copy them
> to `config/local*.yaml` (gitignored) and edit them, or point
> `SA_CONFIG`/`-config` at your own file. See
> [Configuration Reference](docs/configuration.md).

### From a Release

[Releases](https://github.com/stone-age-io/access-control/releases) carry
both binaries for Linux and macOS on amd64 and arm64, and Windows on amd64
(`linux_arm64` is the controller build for the KinCony boards). Each archive holds its
example config at the path the binary loads by default, plus the docs. What
changed in each version is in [CHANGELOG.md](CHANGELOG.md). `board-setup`, for the
same systems, [sets up a KinCony F8](docs/f8.md#1-set-up-a-board).
`./accessd --version` and `./access-controller -version` report the build.

### accessd

The UI is `//go:embed`-ed into `accessd` at Go compile time, so build the UI
**before** the binary:

```
cd ui && npm install        # once
npm run build               # → internal/webui/public  (commit this)
cd .. && go build ./cmd/accessd
./accessd serve             # UI at http://127.0.0.1:8090/  · admin at /_
```

The committed `internal/webui/public` means a fresh checkout embeds a working UI
without npm. Rebuild and commit it whenever the frontend changes.

A new install has no console operator. Create the first one, with every
capability, before you sign in at `/`:

```
./accessd migrate up
./accessd operator upsert you@example.com 'a-long-password'
```

The PocketBase admin at `/_` is a separate login (a superuser), created with
`./accessd superuser upsert <email> <pass>`. See
[Operators & Authorization](docs/operators.md#1-sign-in).

### access-controller

```
go build ./cmd/access-controller
./access-controller -config config/controller.yaml
```

With no hardware configured it runs on mock drivers and the NATS reader, which
is enough to decide simulated taps. Set `diagnostics.enabled: true` to get its
local status page. See [Edge Controller](docs/controller.md).

### UI Development

```
npm --prefix ui run dev     # http://localhost:5174, proxies /api + /_ + /branding to :8090
```

Requires Node 20.19+ / 22.12+ (Vite 8).

### Test

```
go test ./...
```

---

## The Console

`accessd` serves a Vue 3 management console at `/`. It covers an overview,
locations and a location map, schedules and holiday calendars, portals and
printable door placards, controllers, areas, aux I/O, access groups, roles,
cardholders (visitors included), credentials, CSV import, an events timeline, an
alarm console, reports including the access simulator, a live operational
monitor, operator management, and the control-plane audit log. The UI is
compiled into `internal/webui/public` and **`//go:embed`-ed into the accessd
binary**. There is no `pb_public` directory to ship; the binary is
self-contained.

![The Live View map of the demo sites](docs/images/live-view.png)

![The Alarm Console: open alarms by type, each with an Ack button](docs/images/alarms.png)

This is the only management UI. A controller's own `/status` page is a
read-only view of one box for field troubleshooting, and it changes nothing.

### Operators

Operators sign in against the built-in `users` auth collection, and
`accessd operator upsert <email> <pass>` creates the first one. Their abilities
are an orthogonal set of capabilities (`enroll`, `policy`, `topology`,
`command`, `operators`) that gate writes and commands. Reads stay open to any
authenticated operator. A PocketBase **superuser**
(`accessd superuser upsert <email> <pass>`) is the break-glass account and also
signs into the admin UI at `/_`. See
[Operators & Authorization](docs/operators.md).

### The Badge

Cardholders and visitors have a second, much smaller surface. A holder signs in
at `/login?as=badge` and sees their badge (photo, QR, validity) and what it
grants. Where an operator has opted a door, area or relay in, the holder can
open it, arm or disarm it, or pulse it from their phone. The same pure decision
function the edge runs authorizes each action, so a badge can never do remotely
what it could not do in person. `cardholders` is itself the auth collection for
this tier: one person is one record, whether or not they ever sign in.
[Operators & Authorization](docs/operators.md) covers the boundary between the
two tiers.

The badge is a phone screen: a fixed-height shell with one scroll region, a
bottom navigation bar whose screens (badge, plan, portals, areas, controls, on
site) appear only when the holder has something in them, a light/dark toggle
and an account menu in the header, and 44px-minimum tap targets.

The whole UI is an **installable PWA** (`ui/public/manifest.json`). Its service
worker caches **nothing**, because the app must say what a badge opens *right
now*. Offline resilience belongs at the edge, where the controller decides
locally.

### Visitors

A visitor is a cardholder. **New Visitor** (`/visitors/new`) mints a time-bound
pass, and the visitor's Cardholder page reissues or revokes it. The same page
checks them in at a location and out again, and the **Here now** filter on
Cardholders lists who is on site. Someone who will be let in by hand can be
checked in with just a name. See
[Operators & Authorization](docs/operators.md#issuing-a-badge-login).

`GET /api/badge/preview/{id}` shows an operator what a holder's own badge says.
It reuses the holder's exact payload and the badge's own components, so it is
the fastest answer to "my pass doesn't work". It is read-only and mints no
session: a badge action is recorded as the **holder's**, so acting through a
borrowed badge session would look the same as the holder in the audit trail.

### Branding

You can rebrand the console at runtime without a rebuild. Point `branding.dir`
(env `SA_BRANDING_DIR`) at a host directory of `theme.css`, `logo.svg` and
`branding.json` to override the app name, logo and DaisyUI theme. See
[Configuration Reference](docs/configuration.md#10-branding) and the
[`branding.example/`](branding.example) template.

---

## Layout

```
# accessd only
cmd/accessd/            central: PocketBase, console, KV mirror, event projection, sinks and sweeps
pbmigrations/           PocketBase collections (schema-in-code)
internal/mirror/        PocketBase record hooks → one ACC_POLICY KV key per record (+ boot reconcile/prune)
internal/audit/         JetStream consumer → PocketBase events collection (+ optional prune)
internal/status/        ACC_STATUS → point_status projection (+ area arm-transition events)
internal/liveness/      heartbeat subscriber → controllers.last_seen/status + online/offline events
internal/notify/        alarm/fire/offline email sink (an ACC_EVENTS durable); inert until opted into
internal/webhook/       POSTs each pageable event as JSON to `accessd.webhookURL` (another durable)
internal/disarm/        entry-disarm sink: a valid grant at a `disarm_on_grant` portal disarms its area
internal/repage/        re-sends an urgent alarm still unacknowledged after 15 min, at most twice
internal/armrelease/    releases a one-shot disarm override once a scheduled area's base state is disarmed
internal/badgesweep/    marks expired visitor credentials revoked (hygiene, not enforcement)
internal/changelog/     control-plane audit log: API-driven policy edits + logins → audit_logs
internal/authz/         operator auth + capability checks for the custom HTTP routes
internal/commandapi/    console → NATS commands (grant/posture/aux output) + area arm and alarm ack
internal/modelsapi/     GET /api/models: the hardware-model catalogue for the console
internal/simulateapi/   POST /api/simulate: the access simulator (a decision oracle, so operator-only)
internal/badgeapi/      the badge tier: a holder's own badge + remote unlock/arm/pulse, visitor minting
internal/policysnapshot/ point-in-time snapshot of ACC_POLICY, shared by the simulator and the badge tier
internal/demoseed/      `accessd demo-seed`: the Northwind Traders demo estate
internal/webui/         the compiled console, //go:embed-ed
ui/                     Vue 3 + Vite console source

# access-controller only
cmd/access-controller/  edge: policy watch, local decisions, drivers, door monitoring, heartbeat
internal/core/          the pure controller core (no I/O, no clock): policy model, doors, aux and fire,
                        reconcilers; the Linux controller runs it, and the ESP32 build runs it as WASM
internal/core/osdp/     the OSDP CP protocol machine + wire codec (pure; shared with the ESP32 build)
internal/controller/    PolicyStore (KV watch → maps) + offline cache, tap loop, door state machine,
                        portal/aux/area managers, commands, heartbeat, status shadow
internal/diag/          the optional read-only /status page (+ /status.json)
internal/drivers/       ReaderDriver / LockDriver / DoorInput interfaces + mocks
internal/drivers/gpio/  native GPIO lock + input backend (go-gpiocdev, no cgo; Linux only)
internal/drivers/i2c/   MCP23017 lock + input backend over I2C (periph.io, no cgo; polled inputs)
internal/drivers/osdp/  OSDP reader: the RS485 serial loop around internal/core/osdp (no cgo)

# shared by both
config/                 one config schema for both binaries (Viper, SA_ env overrides)
internal/policy/        the pure core: Decide() + DecideArea()/DecideOutput()
internal/policykv/      downward wire contract: ACC_POLICY key scheme + JSON shapes
internal/statuskv/      upward wire contract: ACC_STATUS key scheme + JSON shapes
internal/subjects/      every NATS subject is built and parsed here
internal/drivers/hardware/  per-model board profiles (the console reads them for /api/models)
internal/natsx/         auth/TLS options + KV helpers over the kit's NATS connection and discovery
internal/logger/        zap wrapper
internal/metrics/       Prometheus instrumentation (accessd: its own HTTP port; controller: :2114 in the example config)

demo/                   dev-only: rules/ (rule-router activity) and the older seed.ps1 +
                        access-demo.yaml
```

---

## Onboarding an Organization

[`contract/`](contract/) holds what an organization needs on the platform: the
Thing Types for `accessd`, controllers, doors and gates, their operations, and
a NATS role for `accessd` and one for controllers. As an owner or admin of the
organization, run `stone apply --template contract/`. It is safe to re-run,
and running it again moves an organization to a newer contract.

## Docs

- **[Central Service (accessd)](docs/accessd.md)**: what the central binary
  runs, owns and serves, and how it behaves when NATS or it goes away.
- **[Edge Controller (access-controller)](docs/controller.md)**: what runs on
  each box, offline behaviour, and its local status page.
- **[KinCony F8](docs/f8.md)**: the ESP32 controller. Setting it up with
  `board-setup`, its screen, updates.
- **[Wire Protocol](docs/protocol.md)**: the NATS wire contract. Subjects, KV
  shapes (`ACC_POLICY` and `ACC_STATUS`), decision reason codes and the audit
  projection.
- **[Configuration Reference](docs/configuration.md)**: every config key,
  default and `SA_` env override for both binaries.
- **[Operators & Authorization](docs/operators.md)**: the control-plane access
  model. Operator sign-in, capabilities, the collection-rule matrix and the
  `audit_logs` change log.
- **[Hardware & Readers](docs/hardware.md)**: physical I/O. Supported boards,
  pin maps, relay and input polarity, transports, and how to add a board.
- **[Choosing a Controller](docs/choosing-a-controller.md)**: the ESP32 board
  and the Raspberry Pi boards compared, and when to use which.
- **[Demo Data](demo/README.md)**: dev and demo tooling around
  `accessd demo-seed`. rule-router rules that keep the event feed live, keeping
  the events in the history service, and the older PowerShell seed and
  simulator.

Design record (in the repo, not on the wiki):

- [`docs/plan-events.md`](docs/plan-events.md): the design record for the event,
  notification, webhook and fire-input work, and why it was scoped that way.
- [`docs/plan-esp32.md`](docs/plan-esp32.md): the work plan for running the controller
  on an ESP32-S3 (KinCony F8 or B8) as a pure core in WebAssembly, and the spike
  behind it.
- [`docs/plan-firmware.md`](docs/plan-firmware.md): the work plan for releasing that
  board's firmware, setting a board up, and updating it from the console.
