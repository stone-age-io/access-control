# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html), with the pre-1.0
caveat that a minor version may break something. Pin what you deploy, and run
the same version of `accessd` and `access-controller`.

History before `0.1.0` is not reconstructed here. About 140 commits of
pre-release development (June to October 2026) preceded it; `git log` is the
record for that period, and this file starts where the versioned releases do.

## [Unreleased]

## [0.11.1] - 2026-12-30

**Only the KinCony F8's firmware changed.** `accessd`, `access-controller` and
`board-setup` do the same as in 0.11.0, so mixing the two versions is fine. If you come
from 0.10, read the upgrade note of 0.11.0 first: everything is upgraded together.

### Fixed

- **A KinCony F8 refused every card after an update to 0.11.0.** It emptied its stored
  policy, as it should, and then could not read back what it stored next. A restart did
  not help. The release of 0.11.0 has no F8 firmware for this reason: update an F8 from
  0.10 to this version. The same fault could make a board refuse some cards after a power
  cut in the middle of a write. Linux controllers never had it.

## [0.11.0] - 2026-12-29

**Upgrade `accessd` and every controller together.** The policy has new field names,
so a controller of another version lets go of its doors until it is upgraded too: no
card opens them, and a maglock may lose its power. Do it while somebody can watch the
doors with one. A KinCony F8 gets its firmware from the console once `accessd` runs.
Make a backup of `accessd`'s data first, and change anything of your own that reads or
sends the messages below.

### Added

- **Every cardholder has a code**, such as `9KD-4PX`. It is made when you add them,
  unless you type one, and it never changes. An employee number stays in External ID,
  where you can change it. See [A person's code](docs/operators.md#a-persons-code).
  - **On upgrade**, a person's code is their External ID, if that can be a code, nobody
    else has it, and it is not the value of one of their cards. Everybody else gets a
    generated one.
  - **External ID is now unique.** If two people have the same one, the older record
    keeps it. The other is cleared, and the log of `accessd` names them.
- **Export** on the Cardholders page: a CSV of the active people with `code`,
  `external_id`, `name` and `email`. Import it in the kiosk, so that a person has one
  code in both.
- **`actor` and `actor_name` on an event**: the operator who sent the command.

### Changed

- **Breaking: field names in every message, bucket and webhook.** They are all
  `snake_case`, and a field that names another record ends in `_code`: `controller` is
  `controller_code`, and an intrusion alarm's `point` is `point_code`. The old names
  stop at once. [The wire protocol](docs/protocol.md) lists each one, and the reason is
  ADR 0013 in platform-docs.
  - **A tap names the person by `user_code`**, not `user` with a record id.
  - **A command from a badge carries `user_code`.** `actor` is only for an operator, and
    is their record id, not their email.
  - **The webhook sends `location_code`, `thing_code` and `thing_type`.**
  - The status page's `/status.json` and the health reply change in the same way.
- **The `events` column `user` is now `user_code`.** The upgrade changes the rows it
  has. A stored message in the event stream keeps its old names.
- **The import takes `code` and `external_id` as two columns.** Before, both meant the
  employee number. It finds a person by the first of code, employee number and email
  that the row fills in, and never changes a code.
- **A controller discards the policy it cached before the upgrade.** One that starts
  without the network then refuses every card until it has connected once.

### Fixed

- **A card's value can't be its holder's own code.** Codes are in every event, so
  anybody who could read events could copy such a card.
- **The cardholder form says that a badge login needs an email address.** Since 0.3.0 it
  only said that the record could not be saved.

## [0.10.1] - 2026-12-28

The programs and the F8's firmware do the same as in 0.10.0: there is no need to
update what already runs. Take this one for a new Linux controller.

### Added

- **An installer for `access-controller` on Linux**, in its release archive.
  `sudo ./install.sh` sets it up as a systemd service with a user of its own, and the
  same command from a newer release updates it. If the new version does not keep
  running, the old one is put back. If you already run it as a service, move your
  config to `/etc/access-controller/controller.yaml` and your `data` folder to
  `/var/lib/access-controller` first, and stop the old service. See
  [Running as a service](docs/controller.md#running-as-a-service).
- **A page for the [KinCony F8](docs/f8.md)**: setting it up with `board-setup`, what its
  screen says, and updates. If a board is stolen, deactivate its Thing on the platform:
  the page before this one said to revoke its login, which is not enough.

## [0.10.0] - 2026-12-28

**When you upgrade**, apply the [`accessd` role](contract/nats_roles/accessd.yaml) to
NATS again if you want to update F8 boards from the console: it gained the
`ACC_FIRMWARE` bucket. Without it everything else works, and the Firmware card says
what is missing. accessd adds one field to its database at the first start.

### Added

- **Each controller's version in the console**, on its page and in the list. It comes
  with the heartbeat, so a controller shows none until it is upgraded too.
- **Firmware updates for the KinCony F8 from the console.** Upload a release's
  `update` file on the page of any F8, and press Update on each board. The page shows
  the board's answer, and then its new version. Both need the `topology` capability
  and are in the change log.
- **`board-setup`, a program that sets up a KinCony F8 over USB**, for Windows,
  macOS and Linux. It flashes the board, asks for its settings, and waits until the
  board is connected. It needs neither ESP-IDF nor Python, and replaces
  `firmware/esp32/setup.py`. Finish the
  [bench checklist](docs/hardware.md#8-bench-checklist) before you use the board on a
  door, as with the other boards.
- **Signed firmware for the KinCony F8 in the release:** a `factory` file for the
  first time, over USB, and an `update` file for
  [updates over NATS](docs/f8.md#3-update-the-firmware). A board that runs
  your own build accepts only your key, so flash it once with the factory file to
  change to these.

## [0.9.0] - 2026-12-28

**Before you upgrade a controller with a Pi5R8 relay board**, check the
`lock_type` of its doors. Earlier versions drove that board backwards. If you set
`lock_type` the wrong way round to make a door work, set it to the real lock type
when you upgrade, or the door is unlocked at rest. Then test each door.

### Added

- **A controller on an ESP32 board, the KinCony F8, in development.** It decides
  by the same rules as the Linux controller, from the same policy, and keeps
  working when the network is down. **Do not put it on a door yet:** no real OSDP
  reader, door contact or lock has been tried on it, nor its wired network port.
  You build its firmware yourself, from `firmware/esp32`; no release carries it.
  See [KinCony F8](docs/hardware.md#9-kincony-f8-esp32-s3).
- **`kincony-f8` as a controller model** in the console, with its relays and
  inputs. A migration adds it when `accessd` starts. `access-controller` refuses
  to start with this model, since the board runs its own firmware.
- **`accessd` makes its two buckets and its event stream on Synadia Cloud**, and
  on any account that refuses a stream without a maximum size. There, a new one
  gets 64 MiB (bucket) or 256 MiB (stream), and one that exists keeps the size it
  has. Everywhere else nothing changes.

### Changed

- **The `access-controller` NATS role gains permissions** that only the ESP32
  board needs: publish on `$JS.API.CONSUMER.MSG.NEXT.KV_ACC_POLICY.>`, and the
  ones it reads its firmware updates with. Apply `contract/` again before you use
  such a board. The Linux controller needs no change.

### Fixed

- **`demo-seed` no longer writes events in the future.** A seeded tap or alarm
  could be dated later on the same day, so it stayed above every live event and
  the console showed it as "in about 2 hours".
- **Seeded alarms carry their type.** The **Forced** and **Held** tiles of the
  Alarm Console read 0 beside the open demo alarms, and the rows did not say
  which kind they were.
- **Pi5R8 relays were driven backwards.** The board's relays are active-low and
  the profile said active-high, so a strike was powered (unlocked) at idle, a
  maglock was unpowered (unlocked), and a grant locked the door. Aux outputs were
  inverted too, so check anything wired to one.
  Thanks to Jason Camp for the bench report.

## [0.8.0] - 2026-12-25

**Before you import with this version**, rename a `role` column that holds
access roles to `roles`. There is no schema change.

### Changed

- **The CSV import no longer moves a card between people.** With **Update
  existing**, a row holding someone else's card used to take it from them, and
  the preview said only "update". That is now an error that names the holder.
- **The CSV import no longer makes a visitor staff.** A row that matched a
  visitor's email gave them its roles and a card with no end date. If you
  imported over existing people before, check your visitors for either.
- **`role` is no longer another name for `roles`** in an import. It is the
  kiosk's column for worker or foreman, so one staff file can now feed both.
  Rename the column if your file uses it for access roles.

### Added

- **The import lists active people who are not in the file**, so a full staff
  list shows you who may have left. It never suspends them.
- **`code` works as the employee number** in an import, as it does in the
  kiosk's.

### Fixed

- **Someone added by hand is matched by a staff file.** A row with an employee
  number and the email of a person who had none was previewed as new, and then
  failed. It now updates that person and fills in the number.
- **The preview shows clashes the server would refuse**: an email that belongs
  to someone else, one used twice in the file, and a card value with characters
  it can't have.
- **Accented names survive Excel's plain CSV format**, which is not UTF-8.

## [0.7.0] - 2026-12-24

Visitor check-in. The upgrade adds two fields to `cardholders` and needs no
config change. Visitors who are already on site start as not checked in, so
check them in by hand after upgrading.

### Added

- **Visitor check-in.** A visitor's page has a **Check in** button that records
  when they arrived and at which location, and **Cardholders** has a **Here
  now** filter that lists everyone checked in, longest visit first, optionally
  at one location. An expired pass doesn't take anyone off that list; they are
  marked overdue until someone checks them out. The two new fields on
  `cardholders` (`checked_in_at`, `checked_in_location`) hold the current visit,
  and the change log keeps the past ones. Nothing about them reaches a
  controller.
- **Check out** takes a visitor off the list. A pass that ends today is
  cancelled; one that runs past today keeps working, so someone on a two-week
  pass doesn't need a new one each morning. The confirmation says which.
- **Visitors with no pass.** Turn off **Give them a pass** on the New Visitor
  form to check in someone who will be let in by hand. They need no email.

### Changed

- **Revoking a visitor's pass also checks them out.** The route is the same
  (`POST /api/badge/visitors/{id}/revoke`), and its audit row now names the
  arrival time and the location.

### Fixed

- **A long name on a detail page is no longer squeezed into a one-letter
  column** when the page has many buttons. The buttons move below it.

## [0.6.1] - 2026-12-23

A security release: PocketBase v0.43.3. Upgrade every accessd deployment.
Nothing to change in its config.

### Security

- **PocketBase v0.43.3** (from v0.41.1). v0.43.2 fixes a security issue in how
  it handles files, and location maps and cardholder photos are stored through it.
  Nothing changes in config.

## [0.6.0] - 2026-12-19

**Breaking** for an organization that already runs accessd, which recreates
its Thing under the renamed `access-server` type, and for a reader of a
controller's `lastSeen`, which is now RFC 3339.

### Changed

- **Built on kit v0.3.0** (from v0.2.0). Nothing changes in behaviour or
  config.
- **The contract's server Thing Type is `access-server`**, with the
  platform's default prefix, instead of `accessd` with `app.acc.{thing}`
  (ADR 0011 rule 2 in platform-docs). The binary and the `accessd` NATS role
  keep their names. A Thing's type can't change, so an organization that runs
  accessd recreates its Thing with the same code under the new type, gives it
  a NATS user, and deletes the old type (`contract/README.md`). Nothing on the
  wire changes: accessd publishes nothing under its own prefix.
- **A controller's `state` event carries `lastSeen` in RFC 3339**
  (`2026-12-19T17:31:47.351Z`), as every time in a payload, not PocketBase's
  `2006-01-02 15:04:05.000Z`. A controller never seen still sends `""`. A
  reader that parsed the old format must take RFC 3339.

### Fixed

- **`demo-seed`'s tap rows carry no credential,** as no event has since
  0.5.0. The seed still wrote the card value on every backdated tap, so the
  demo's event detail showed a credential that a real install never shows.
  The two `deny_revoked` rows are told apart by the cardholder's record:
  `nw-glen` is suspended, and `nw-brett`'s card is revoked.
- **The protocol doc says where card numbers are.** It said the credential
  value travels only on the `tap` channel, but each credential is the
  `ACC_POLICY` key `cred.{value}`, so the bucket, every controller and its
  offline cache hold every card number in the organization. It also called the
  disarm sink the third durable on `ACC_EVENTS`; with the webhook sink it is
  one of four.

## [0.5.0] - 2026-12-18

**Breaking:** the tap event names the cardholder by `user` and no longer
carries the credential value (ADR 0010 in platform-docs). A rule or dashboard
that read `cred` reads `user` instead. Locations also keep their timezones on
a host with no tz database.

### Changed

- **The tap event no longer carries the credential value** (ADR 0010 rule 7
  in platform-docs). `acc.{location}.evt.{type}.{thing}.tap` is
  `{"user","allow","reason","ts","source"?}`: it names the cardholder by
  `user`, and a stream keeps no secret. The value stays on the controller, in
  its diagnostics page and its `tap decided` log line. New `events` rows have
  no `credential`, and the event detail shows one only on older rows. An
  entry-disarm's audit row names the cardholder (`by_user`) instead of the
  credential (`by_credential`). A rule or dashboard that read `cred` from the
  event reads `user` instead. An older controller still sends `cred`, and
  accessd ignores it.

### Removed

- **The demo's Telegraf config** (`demo/telegraf`). The platform demo's
  history service keeps the access events from `ACC_EVENTS` in VictoriaLogs:
  see [Demo Data](demo/README.md#5-history).

### Fixed

- **A location keeps its timezone on a host with no tz database.**
  `time.LoadLocation` reads the system's zoneinfo, which a Windows install
  without Go does not have, so there every location fell back to UTC: a
  weekday 08:00 schedule opened at 08:00 UTC, which in New York is 05:00. The
  controller, and accessd's simulator, badge remote unlock and one-shot disarm
  release, now carry the tz database built in as the fallback. Where the
  system has zoneinfo it still comes first. Each binary is about 450 KB
  larger.
- **accessd's area arm/disarm and controller online/offline events carry a
  `Nats-Msg-Id`**, like every other event since 0.3.0, so `ACC_EVENTS` keeps
  one copy of each within its duplicate window. They were published without
  one.

## [0.4.0] - 2026-11-22

The platform keeps accessd's and each controller's NATS creds file current
(ADR 0009 in platform-docs): set `platform.url` and each binary signs in as its
own Thing. Nothing changes without it.

### Added

- **The platform keeps the NATS creds file current** (ADR 0009 in
  platform-docs). Set `platform.url` and `platform.identity`, and accessd or
  a controller signs in as its own Thing with the kit's `credskeeper`,
  writes `nats.credsFile`, and rewrites it after a Regenerate or a Revoke.
  The connection moves to the new file without a restart. The password is
  for the first start only (`SA_PLATFORM_PASSWORD`). accessd's readiness
  gains `credentials` and `platform`, and both binaries' metrics the
  `creds_keeper_*` series. Without `platform.url` nothing changes.
- **accessd refuses its platform credentials inside `accessd.dataDir`**,
  which PocketBase backups archive. A first start waits up to 30s for the
  first creds file, then exits. A controller's first start waits as long as
  it takes. A restart with a file on disk goes on at once.

### Changed

- **Built on kit v0.2.0.**

## [0.3.0] - 2026-11-22

### Breaking

Every NATS subject follows ADR 0008 in platform-docs, the ecosystem's grammar
`{app}.{scope}.{channel}.{rest}`: the channel moves to right after the
location. Upgrade `accessd`, every controller, and anything else that publishes
or subscribes on `acc.>` (rule-router rules, Telegraf, NATS permissions)
together. A publisher on an old subject reaches nobody.

| | Before | After |
|---|---|---|
| Card read | `acc.{location}.{type}.{thing}.tap` | `acc.{location}.tap.{type}.{thing}` |
| Posture, grant | `acc.{location}.{type}.{thing}.cmd.{posture,grant}` | `acc.{location}.cmd.{type}.{thing}.{posture,grant}` |
| Aux output | `acc.{location}.auxout.{thing}.cmd.output` | `acc.{location}.cmd.auxout.{thing}.output` |
| Events | `acc.{location}.{type}.{thing}.evt.{tap,state,alarm}` | `acc.{location}.evt.{type}.{thing}.{tap,state,alarm}` |
| Fire | `acc.{location}.evt.fire` | unchanged |
| Controller liveness | `acc.{location}.ctrl.{code}.evt.state` | `acc.{location}.evt.ctrl.{code}.state` |
| Heartbeat | `acc.{location}.ctrl.{code}.heartbeat` | `acc.{location}.heartbeat.ctrl.{code}` |
| Health request | `acc.{location}.ctrl.{code}.health` | `acc.{location}.cmd.ctrl.{code}.health` |
| `ACC_EVENTS` subjects | `acc.*.evt.fire`, `acc.*.*.*.evt.>` | `acc.*.evt.>` |

- **The stream and the consumers update in place.** `ACC_EVENTS` and its
  consumers are created with CreateOrUpdate, so accessd moves them to the new
  subjects at startup. An event still waiting under an old subject at that
  moment is never projected, because the new filters do not match it. Its row
  is lost from the `events` collection, though the message stays in the stream
  until it ages out. Upgrade while accessd is caught up, which it is unless
  NATS or PocketBase was down.
- **Controller NATS permissions change shape.** A controller subscribes on
  `acc.{location}.cmd.*.*.{posture,grant,output}`, `acc.{location}.evt.fire`
  and `acc.{location}.tap.{type}.{code}`, and publishes on
  `acc.{location}.evt.>` and `acc.{location}.heartbeat.ctrl.{code}`. See
  `docs/controller.md`.
- `heartbeat` is now a reserved subject keyword: no location, portal type or
  code may be named `heartbeat`.
- **accessd's `/metrics` moved to its own HTTP port**, beside the console and
  the new `/api/ready`. It no longer opens the side listener at
  `metrics.address` (`:2113`); point the scrape at accessd's PocketBase
  address. The controller keeps its side listener.
- **Service discovery needs a Thing code.** A controller registers with its
  `controller.code`; accessd with the new `accessd.code`, and skips the
  registration while that is empty. The metadata now carries `version`
  beside `code`.

### Added

- **`contract/`**: the Thing Types, operations and NATS roles an organization
  needs, as a `stone` template. Onboard one with
  `stone apply --template contract/` (stone v0.12.0). The roles are
  `accessd` and `access-controller`; a controller's cannot write ACC_POLICY.
- **Every event carries a `Nats-Msg-Id`**, made once per event, so
  `ACC_EVENTS` stores an event once within its duplicate window even if a
  publish is retried. Commands, taps and heartbeats carry none.
- **accessd answers `GET /api/ready`**, the platform's readiness contract:
  the database, accessd's collections, the schema version and the NATS
  connection, probed every 15 seconds, `503` only when one fails.
- **`metrics.token`** protects accessd's `/metrics` with a Bearer token or a
  Basic password.
- **The NATS connection keeps retrying through auth errors**, so a creds file
  that creds-keeper rewrites after a Revoke is picked up at the next
  reconnect.

### Changed

- PocketBase is imported from `ganigeorgiev.com/pocketbase` at v0.41.1 (the
  GitHub module is archived), on Go 1.27.
- **Built on [stone-age-io/kit](https://github.com/stone-age-io/kit) v0.1.0.**
  The NATS connection, service discovery, the version, readiness, `/metrics`
  and accessd's console and branding routes come from the kit.
  `internal/version` is gone, and `internal/natsx` keeps only access
  control's auth and TLS options and its KV and stream helpers.
  `internal/health`, the controller heartbeat monitor, is now
  `internal/liveness`, so the name is free for readiness.

## [0.2.0] - 2026-10-15

### Added

- **A controller answers health requests over NATS.** A request on
  `acc.{location}.ctrl.{code}.health` returns the box's live state: the local
  status page's report without its recent decisions, which carry raw
  credential values. That is identity, build, NATS and policy health, its
  portals and aux points, fire suppression and recent door alarms. It is
  read-only and always on, and it is the `health` endpoint of the
  `access-controller` discovery service, so `nats micro info` lists it. A
  field check no longer needs an SSH tunnel to the status page.
  **Upgrading:** give each controller's credential subscribe on its health
  subject. Without it the endpoint is refused and nothing else changes.

### Fixed

- **A maglock door is locked from boot, not from the first policy sync.** A
  maglock is locked only while its relay is energized, and a controller armed
  its portals only once policy arrived, so every maglock door was unlocked
  while a box booted, and for as long as NATS stayed down after a reboot
  unless the opt-in offline cache was on. After every live sync the controller
  now also writes a bindings snapshot (`policy.bindings.path`, default
  `./data/bindings.json`, always on): only its own portals, only the fields
  that arm hardware, no posture and no credentials. A box that boots without a
  usable cache arms those portals from it, which drives a maglock locked and a
  strike unpowered, while every tap still denies (`deny_point_disabled`).
  Until policy syncs or a full cache loads, `cmd.posture` and `cmd.grant` are
  refused (`refusing command: policy not synced`), so an unlocked override
  cannot open a door whose policy the box has never seen. The same boot drives
  a strike that a killed process left held open back to idle. When policy
  lands, the portals are not re-armed. The docs said a crash re-locked a
  strike; only a graceful stop writes the idle level, and the new
  [Physical state](docs/hardware.md#physical-state) table says which cases
  still need checking on real hardware.
  **Upgrading:** nothing to configure. The controller must be able to write
  `./data/` under its working directory (or wherever `policy.bindings.path`
  points); a failed write is logged and the box boots as it did before. The
  first snapshot is written at the first sync after the upgrade, so the boot
  after that is the first one that benefits.
- **The repository clones on Windows.** The console's aux I/O views lived in
  `ui/src/views/aux/`, and `aux` is a reserved device name on Windows, so a
  fresh `git clone` failed with `invalid path` unless `core.protectNTFS` was
  turned off. The directory is `ui/src/views/aux_io/` now. Routes and the
  built console are unchanged in behaviour.
- **A console built on Windows matches the one CI builds.** The console's
  source (`ui/`) and its committed build now check out with LF line endings
  everywhere. A component's style scope id is a hash of its raw source,
  carriage returns included, and `index.html` and `ui/public/` are copied into
  the build as they are, so a build from a CRLF checkout differed from CI's
  and failed the committed-console check. In an existing Windows checkout,
  delete those files and run `git checkout -- ui internal/webui/public` once
  to pick up the change.

## [0.1.0] - 2026-10-12

First tagged release. The system has been in development since June; this tag
marks the point at which it is packaged for other people to run, not the point
at which it started working.

### Security

Found by auditing the docs and the migrations against the code before tagging.
Each was on `main` before this release, so each matters to anyone who ran a
pre-release build.

- **A new install no longer gets a known-password operator.** The fixture
  migrations run on any database whose `locations` collection is empty, which
  is every new install, production included. They seeded the operator
  `admin@local.dev` / `changeme123` with every capability, and a badge login
  `alice@example.com` / `changeme123`. They now seed nothing that can sign in.
  `accessd operator upsert` creates the first operator, and
  `accessd demo-seed --confirm` creates `admin@local.dev` for the demo. **A
  database seeded before this release still has both accounts;** see
  Upgrading below.
- **A commanded lockdown did not stop a commanded grant.** An operator
  door-pop or a badge remote unlock pulsed the strike under a runtime lockdown
  that denied every card at the reader. A `cmd.grant` now passes the same
  posture gate as a tap, and a refused grant is recorded as a deny.
- **Entry-disarm accepted any card at a `free_access` or `unlocked` door.**
  Those postures allow without reading the credential, and the disarm sink
  checked only that something was presented. It now requires `allow_grant`,
  the one allow reached through the credential.
- **A credential revoked during a NATS outage stayed live at the edge** until
  `accessd` restarted, because the failed KV write was never retried. The
  mirror now re-syncs on every reconnect.

### Added

Summarising the state at first tag rather than the path to it:

- **Two binaries that share nothing but NATS.** `accessd` is the system of
  record: PocketBase, the embedded Vue console, a mirror of the policy graph to
  NATS KV (one key per record), and a JetStream audit projection.
  `access-controller` runs on each edge box: it watches that KV into memory,
  decides each tap locally, drives the locks and door inputs, and emits events.
  `docs/protocol.md` is the whole contract between them.
- **Decisions at the edge, failing closed.** The decision is a pure function
  (`policy.Decide`) over user → roles → access groups → portals, areas and aux
  outputs under one schedule, with holiday calendars and credential validity
  windows. Deny overrides come first, and anything unknown or not yet synced
  denies. Postures (secure, unlocked, free access, lockdown, disabled) are
  standing, scheduled, or overridden at runtime by command. An opt-in offline
  cache lets a controller rebooted with NATS down decide on last-known policy.
- **Real hardware.** Lock and door-input drivers for the KinCony Server-Mini
  (CM4, native GPIO) and Pi5R8 (CM5, MCP23017 over I2C), chosen by board model,
  with per-install wiring sense (NO/NC contacts, strike or maglock,
  REX-unlock). Readers are simulated over NATS, real OSDP over RS485 (a pure-Go
  control panel), or both per portal. Nothing needs cgo.
- **Door monitoring.** Forced, held-open and granted-but-no-entry alarms from a
  per-door state machine, plus controller heartbeats and online/offline events.
- **Intrusion-lite areas.** Arm and disarm are separate rights. Areas support
  scheduled auto-arm, entry-disarm on a valid badge (one-shot, so the next
  scheduled arm still happens), and intrusion alarms from motion or tamper
  inputs or a forced member door. A fire-alarm contact is an aux input that can
  suppress alarm noise at its location; egress stays in listed hardware.
- **One event stream.** Every tap, alarm, arm transition and controller
  liveness flip is a JetStream event, projected idempotently into the console's
  Events timeline and Alarm Console (acknowledge, bulk acknowledge, filters).
  Retention pruning is optional and off by default.
- **Notifications.** Opt-in email for alarms, fire and controller offline, by
  source and by operator (which types, which locations); a bounded re-page for
  alarms nobody acknowledges; and a webhook that POSTs each pageable event as
  JSON to whatever already routes your pages.
- **The console.** Locations with a map and floor plans, a live operational
  monitor, portals with printable placards, controllers with an I/O map,
  areas, aux I/O, schedules and holiday calendars, access groups, roles,
  cardholders, credentials, CSV import, and reports: denied access, who has
  access, as-built wiring, and an access simulator that runs the real
  `policy.Decide`. It installs as a PWA, and a runtime overlay rebrands it
  without a rebuild.
- **An auditable control plane.** Operators sign in against `users` and hold
  orthogonal capabilities (`enroll`, `policy`, `topology`, `command`,
  `operators`), enforced by collection rules and on every custom route. Every
  API-driven policy edit and operator login is written to `audit_logs`.
- **The badge.** Cardholders and visitors sign in to see their own pass (photo,
  QR, validity). Where an operator opts a door, area or relay in, they can
  unlock, arm or disarm, or pulse it from their phone, authorized by the same
  decision functions as a physical tap. Visitor passes are minted time-bound,
  reissued and revoked from the console, and an operator can preview any
  holder's badge read-only.
- **Observability.** Prometheus metrics on a side port (off by default), both
  binaries registered for NATS service discovery (`nats micro ls`), and an
  optional read-only `/status` page on each controller for field installs.
- **A demo estate.** `accessd demo-seed --confirm` builds Northwind Traders:
  three sites, four controllers, ten portals, four areas, fifteen cardholders
  and a backdated event history. `demo/rules/` holds rule-router rules that
  keep it busy, and `demo/README.md` describes both.

Added while preparing this tag, and therefore part of it:

- **`accessd operator upsert <email> <password>`.** Creates a console operator
  with every capability, or resets an existing one's password and grants it
  every capability, the way `superuser upsert` does for the PocketBase admin.
  It is how a new install gets its first operator and how a locked-out one gets
  back in.
- **`accessd --version` and `access-controller -version`.** Neither binary
  could report its build: `accessd` failed on the example config before
  PocketBase saw the flag, and the controller had no flag at all. Both now
  answer before loading config, since an unconfigured box is when someone asks.
  `accessd` also names the PocketBase it was built against. The version is the
  one `go build` stamps from the checkout's tag, the same value service
  discovery reports, so a release and a source build of one tag agree.
- **A CI workflow.** It rebuilds the console and fails when the committed
  `internal/webui/public` differs from the build, which is the first guard on
  the "rebuild and commit it" rule. It also checks gofmt and `go mod tidy`,
  vets on linux, windows and darwin, runs the tests, and builds the controller
  for linux/arm64.
- **A goreleaser config and release workflow.** Both binaries for linux, darwin
  and windows on amd64 and arm64 (no windows/arm64), each archive carrying its
  example config and the docs, with SHA-256 checksums. The release body is
  built from this file.
- **An MIT license.** The repository was public without one.

### Fixed

Also found in that audit:

- **The end of a fire alarm was paged as a fire.** The clear was emailed as
  "FIRE input active", forwarded by the webhook, and could be re-paged.
- **`policy.cache.enabled: true` alone did nothing**, because its path and
  maximum age defaulted to empty. Six keys also ignored their `SA_` variables
  unless they appeared in the config file.
- **Every controller rewrote every area's status every 10 seconds**, each one
  a database write in `accessd`.

### Known limitations

- **OSDP Secure Channel is not implemented.** Readers run in clear text, and a
  reader configured to require Secure Channel will not come online.
- **Under a runtime lockdown, a badge remote unlock says "Unlocked"** and the
  door stays shut: `accessd` answers before the controller refuses. The refusal
  is in the event log.
- **The access simulator and the Who Has Access report cover portals only**,
  not area or aux-output decisions.
- **There is no container image.** `accessd` needs a NATS server with JetStream
  that it does not run itself.

### Upgrading from a pre-release checkout

- **Delete the operator `admin@local.dev` and alice's badge login**, or at
  least change both passwords. A database seeded before this release keeps
  both accounts with the password `changeme123`; the fix above only stops new
  databases from getting them. Create your own operator first, with
  `accessd operator upsert`, so you are not locked out.
- **A database created before 2026-07-26**, when `cardholders` became an auth
  collection, cannot migrate onto this schema. Start from a fresh `pb_data`.

[Unreleased]: https://github.com/stone-age-io/access-control/compare/v0.11.1...HEAD
[0.11.1]: https://github.com/stone-age-io/access-control/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/stone-age-io/access-control/compare/v0.10.1...v0.11.0
[0.10.1]: https://github.com/stone-age-io/access-control/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/stone-age-io/access-control/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/stone-age-io/access-control/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/stone-age-io/access-control/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/stone-age-io/access-control/compare/v0.6.1...v0.7.0
[0.6.1]: https://github.com/stone-age-io/access-control/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/stone-age-io/access-control/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/stone-age-io/access-control/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/stone-age-io/access-control/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/stone-age-io/access-control/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/stone-age-io/access-control/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/stone-age-io/access-control/releases/tag/v0.1.0
