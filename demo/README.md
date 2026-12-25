# Demo Data

The platform's [`demo/env/`](https://github.com/stone-age-io/platform/tree/main/demo/env) runs this demo on one Linux box, with
the platform's own: the built-in seed, the four controllers, the rules in
`rules/` and history. This page says what those steps are and why. Where the
two disagree, the script is right: it runs on every push to the platform. `seed.ps1` and
`access-demo.yaml` are not part of it.

This page covers the demo data and tooling for `accessd`: the built-in
`demo-seed`, the rule-router rules that keep it busy, keeping the events in
the history service, and the older PowerShell seed and simulator. For building and
running `accessd` itself, see [Access Control](../README.md).

Everything in this directory is **dev and demo tooling**, not part of either
binary. Nothing here ships to a customer install, and the passwords below are
weak and well-known.

---

## 1. The Built-in Seed

Start with `accessd demo-seed --confirm`. The Northwind Traders seed is built
into the binary (`internal/demoseed`) and covered by `go test ./...`. It uses
the same three site codes the Stone Age platform's own `demo-seed` writes, so
the two demos describe one company. It needs no `pb` CLI, no superuser session
and no running server.

```bash
./accessd migrate up
./accessd demo-seed --confirm
```

What you get:

- the console operator `admin@local.dev`, with every capability, unless an
  account with that email already exists (a new install has no operator)
- three sites (`KC-DC1`, `KC-OFFICE`, `SGF-XD2`)
- four controllers across both board models
- ten portals, including a maglock and a vehicle gate
- four areas, two with scheduled overnight arming
- eight aux inputs spanning the `monitor`, `intrusion` and `tamper_24h` point
  types (no `fire` input), and four aux outputs
- a holiday calendar, eight roles and six access groups (including the arm-only
  cleaning crew)
- fifteen cardholders: thirteen with badge logins, three of them visitors in
  three different pass states, one of whom is checked in at `KC-OFFICE`
- about 240 backdated events (`--events` changes the count) that always carry
  eight distinct decision reason codes, plus three unacknowledged alarms

Every login it creates, the operator's included, uses the password `demo1234`.

The other files in this directory still work. `seed.ps1` creates a
**different** company (`dc`, `east-office`) so the two do not collide, but
running both leaves you with two unrelated demos in one database. Pick one.

---

## 2. Files in This Directory

| File | What it is |
|---|---|
| [`rules/`](rules) | **Start here for live activity.** rule-router scheduler rules for the `demo-seed` estate. They publish to the *reader* subject, so running `access-controller` processes make the decisions, and every reason code is real. Needs four controllers up; see [`rules/README.md`](rules/README.md). |
| [`seed.ps1`](seed.ps1) | Superseded by `accessd demo-seed`. An idempotent PowerShell seed that drives the REST API: sites, controllers, portals, an armed area, roles, people, credentials, badge logins, visitor passes, and a backfill of recent events plus unacknowledged alarms. |
| [`access-demo.yaml`](access-demo.yaml) | The older simulator, for `seed.ps1`'s company and for a deployment with **no controller running**. It injects finished `evt.tap` events into the audit subtree. Use it when you want a moving event feed and nothing else. |

> [!WARNING]
> **Point rule-router at `demo/rules`, not `demo/`**
> `rule-router --rules demo/` also loads `access-demo.yaml`, and the two target
> different companies.

---

## 3. Seeding with seed.ps1

`seed.ps1` needs the `pb` CLI authenticated as a superuser against the target
instance:

```bash
pb context select <your-context> && pb auth status
```

Then, from the repo root:

```bash
pwsh demo/seed.ps1
```

It builds on the base fixture (`pbmigrations/1750000001_fixture.go`), so run it
against a database where migration `1750000001` seeded `location hq`: a fresh
`accessd` data directory. It reports `+` created, `=` already present and `!`
failed. A re-run should report `created=0 failed=0`.

> [!WARNING]
> **Re-running is safe; running against production is not**
> The script looks up every record by its natural key first, so repeating a
> partial run is harmless. But it creates people with working credentials.
> Check `pb context list` before you run it.

### What You Get

| | |
|---|---|
| Sites | `hq` (from the fixture), `dc` Distribution Center, `east-office` East Coast Office |
| Intrusion | area `dc-warehouse`, armed, with a motion point and a 24h glassbreak point |
| Automation | `east-lobby` auto-unlocks during office hours; `dc-main-entrance` is `disarm_on_grant` |
| People | 13 employees and contractors across 7 roles, one suspended |
| No-inbox cards | "Loading Dock Spare Card" and "Fire Dept Lockbox": cardholders with no email, which cannot sign in by any method |
| Visitors | three passes: one live, one expired, one revoked |
| Area rights | `ag-warehouse` grants arm **and** disarm on `dc-warehouse`; `ag-cleaning` grants **arm only** |
| Aux output on a badge | `ag-relays` grants the East gate strike (Facilities and Security hold it) |
| Remote opt-ins | unlock on `east-lobby` and `hq-east-stair`; arm/disarm on `dc-warehouse`; the gate strike; floor plan on `east-office` |
| Operator's own badge | `admin@local.dev`, if it exists, is linked to Sarah Chen's cardholder, so "My badge" in the profile menu works |
| Troubleshooting a badge | Open the expired and revoked visitors: find them on **Cardholders** under the **Visitors** filter, then **View their badge** shows what that person's own screen says. That tells "expired" from "never issued" from "no login" without cross-referencing four collections. |
| History | 9 taps and 3 unacknowledged alarms, backdated minutes to hours |

Look at the arm-rights asymmetry: the cleaning crew can arm the warehouse when
they finish and **cannot** disarm it. That is why arm and disarm are separate
rights rather than one checkbox. When a group has areas but no rights at all,
the decision reports `deny_no_area_right`.

The floor plan on badges needs an image. `east-office` is opted in, but nothing
renders until you upload a floor plan to that location and place a portal or
two on it.

### Signing In

The seed prints these when it finishes:

| Tier | Identity | Secret |
|---|---|---|
| Operator console (`/login`) | whoever you made with `./accessd operator upsert <email> <pass>` before seeding | your choice |
| Badge, staff (`/login?as=badge`) | `sarah.chen@stoneage.example`, `marcus.johnson@…`, `priya.patel@…`, `emily.rodriguez@…` | `badge-demo-1234` |
| Badge, visitor | `dana.whitfield@acme.example` | `badge-demo-1234` |

The migrations seed no operator, so make one first. Name it `admin@local.dev`
and the seed links it to Sarah Chen's cardholder.

A real visitor normally signs in with an **emailed one-time code**, so their
pass would need SMTP. The seed gives the demo visitors the staff password
instead, so the demo works with no mail server. That operator-set initial
password is a real feature: it is the field on the visitor mint form that makes
the badge tier usable on an install with no mail at all. It is never emailed;
an operator hands it over at the desk, with the badge link and QR the mint
screen shows.

The other nine employees have **no** badge login, which is the realistic
default: most people in a PACS only ever tap a card. Try
`david.kim@stoneage.example` to watch the auth rule refuse a correct password.

---

## 4. Live Event Feed

`access-demo.yaml` publishes straight to the audit subtree, so **no controller
needs to be running**. The always-on audit consumer in `accessd` projects the
messages into `events` by the same path a real controller's events take.

```bash
rule-router --config ../rule-router/config/rule-scheduler.yaml   # features.scheduler: true
```

That config is rule-router's own example, from a rule-router checkout beside
this one. Its NATS connection must point at the same server and account as `accessd`,
and be allowed to publish `acc.>`. Copy the file into rule-router's rules
directory (for example `rules/scheduler/access-demo.yaml`).

Every location code and portal code in it is one `seed.ps1` creates, so
**seed first**. Otherwise the events reference records that do not exist.
They still project (the `events` collection is a denormalized snapshot of
text), but the UI links nowhere.

> [!NOTE]
> **Alarms accumulate**
> Alarms project as **unacknowledged** and pile up until someone acks them in
> the Alarm Console. That is useful during a demo and a nuisance if you leave
> the scheduler running for a week: widen the alarm crons, or ack them.

---

## 5. History

The platform's demo runs a history service for Northwind, which keeps its
events in VictoriaLogs for as long as you like. accessd's `ACC_EVENTS` stream
is in the same account, so the same service keeps the access events too: one
history service for each organization, whatever apps it runs.

Set it up as the platform repository's
[demo/history](https://github.com/stone-age-io/platform/blob/main/demo/history/README.md)
says, then start the service with `ACC_EVENTS` beside `COLDCHAIN`:

```bash
set -a; . demo/history/northwind.env; set +a
STREAMS=COLDCHAIN,ACC_EVENTS ./history
```

accessd creates `ACC_EVENTS` on its first serve, so start accessd first. The
service reads the stream from its first message, so it keeps every event since
then. The seeded history is not among them: `demo-seed` writes those rows
straight into `events`, not to the stream.

In the VictoriaLogs UI (<http://localhost:9428/select/vmui/>):

```
kind:acc allow:false
kind:acc allow:false | stats by (reason) count() as taps
kind:acc reason:allow_command_grant
kind:acc status:offline
```

The denied taps; why taps were denied; the doors operators opened remotely;
the controllers that went offline. A record is the event plus `kind` (`acc`),
`code` (the site), `org`, `subject` and `msg_id`, so `subject` tells a door's
tap from its alarm.

What is not kept:

- **The card value.** The tap event names the cardholder by `user` and never
  carries it (ADR 0010 rule 7 in platform-docs). `DROP_FIELDS` still drops a
  `cred` from an older controller.
- **Raw presentations** on the `tap` channel, and the **commands**. No stream
  holds them.
- **Heartbeats.** A controller's liveness is in its `evt.ctrl.{code}.state`
  events, which accessd publishes when a box goes offline or comes back.

accessd's and each controller's Prometheus `/metrics` can go in the same
VictoriaMetrics: add them to the platform demo's `scrape.yaml`.

---

## 6. Keeping seed.ps1 in Step with the Schema

`seed.ps1` writes through the REST API, so the same rules and validators apply
as in the UI. Two things about the current schema matter most, and the script
comments on both where they matter:

- **`cardholders` is an auth collection.** Every create must carry `password`
  and `passwordConfirm`. PocketBase's record-create request form requires them
  on any new auth record, before any server hook can fill them in.
  `New-Cardholder` handles it.
- **Being an auth record is not being an account.** The collection's auth rule
  requires `badge_login`, so the people seeded without it cannot sign in,
  whatever password is stored.

If a migration adds a required field or a validator, this script is the thing
most likely to break silently. It prints `!` and a message per failed record,
so check the summary line rather than assuming a clean run.

---

## 7. Where to Go Next

- Building and running `accessd`: [Access Control](../README.md)
- Every config key and env override: [Configuration Reference](../docs/configuration.md)
- Operator capabilities and the badge tier's boundary: [Operators & Authorization](../docs/operators.md)
- Subjects the demo rules publish to, and the reason codes: [Wire Protocol](../docs/protocol.md)
- The boards the four demo controllers model: [Hardware & Readers](../docs/hardware.md)
