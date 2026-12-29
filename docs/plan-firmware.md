# Plan: firmware for people who do not build it

> **Status: all three steps are built, and tried on the F8.** No release has them
> yet. Like the other plans, this is a record of *why the work is scoped this way*.
> Delete it once a release's own files have been through all three.

The KinCony F8 takes a signed update over NATS and goes back by itself if the new
firmware fails ([README](../firmware/esp32/README.md#update-a-board)). But whoever
uses it must first install ESP-IDF, TinyGo and Python, make a signing key, build
the firmware and type NATS commands.

The goal: an installer downloads two files, plugs the board in and answers a few
questions. After that, updates are a button in the console.

## Decisions

| Decision | Why |
|---|---|
| All of it is in access-control. It works without the platform. | Only this app knows which firmware fits a board, and what a restart does to a door. |
| We sign the releases, on the maintainer's PC. | The key never goes to GitHub. The price is one command per release. |
| A board takes its NATS login from a `.creds` file or from the platform. | Both work today. See [below](#where-the-login-comes-from). |
| Setup is one Go program. `setup.py` goes away. | Nothing to install first. |
| One firmware file per board model, replaced by the next. | No library of versions to manage. To go back, upload the older file. |
| Updates are started by a person, one board at a time. | A restart stops its doors for some seconds. |

## Step 1: signed firmware in each release

A script (built), [`firmware/esp32/release.ps1 vX.Y.Z`](../firmware/esp32/release.ps1), or
`release.sh` on Linux,
run after the release workflow has finished. It takes about 8 minutes, and:

1. stops unless the checkout is clean and at that tag;
2. builds the module, and checks that it decides what native Go decides;
3. builds the firmware from nothing, and signs it;
4. checks the signature, and that the version in the file is the tag;
5. makes the two files, and prints the command that uploads them. It does not
   upload them itself, so that they can be tried on a board first.

| File | For |
|---|---|
| `kincony-f8-vX.Y.Z-factory.bin` | the first time, over USB: bootloader, partition table and app in one |
| `kincony-f8-vX.Y.Z-update.bin` | updates over NATS |

There is no file of checksums: GitHub shows the SHA-256 of each file.

A board with our firmware takes only our updates over NATS. Whoever wants their own
build flashes it over USB once, and signs with their own key from then on.

**If the key is lost**, every board needs a cable. **If it is stolen**, whoever can
also publish on `cmd.ctrl.*.update` and write the bucket can replace the firmware.
It has a copy in a password manager.

Tried on the F8: a factory file over USB, then an update file over NATS (24 s). Both
were test builds. *To do:* the same with the files of the next release, before they
are uploaded.

## Step 2: the setup program

`cmd/board-setup` (built), released for Windows, macOS and Linux like the other two.

```
board-setup kincony-f8-vX.Y.Z-factory.bin    flash a board and set it up
board-setup                                  only change its settings
```

It finds the board on USB, asks for the settings, writes
them, restarts the board, and reads its USB log until it says that it is
connected, or why not. Passwords are typed and not shown. They are never arguments
and never stay in a file.

It uses [`tinygo.org/x/espflasher`](https://pkg.go.dev/tinygo.org/x/espflasher),
which flashes an ESP32-S3 and makes its settings partition, both in Go. It is
before 1.0, so its version is pinned.

Tried on the F8 from Windows: the factory file with a `.creds` login (34 s), only the
settings with the platform's login (12 s), and a wrong server, which it reports after
2 minutes. `setup.py`, which it replaces, is deleted. *To do:* try it from Linux and
macOS. It builds for both, but has only run on Windows.

**Later, if typing proves to be a nuisance:** a button on the controller's page that
downloads its code, location and app token in a file for the program to read. No
secrets in it.

### Where the login comes from

| | `.creds` file | Platform |
|---|---|---|
| Needs | any NATS server | a Stone-Age organization |
| Asked for | the server, the file, and a CA if it is private | the server, the platform's address, and the Thing's email and password |
| When the login is revoked or expires | a cable | the board gets another by itself |

access-control does not make logins. For that, accessd would have to hold the NATS
account's signing key, and to renew and revoke what it signed. That is the
platform's job. Without the platform, NATS's own `nsc` makes a `.creds` file. Make
one that does not expire.

## Step 3: updates in the console

1. **The version.** The heartbeat gains `version`, from the board and from
   `access-controller`. accessd saves it on the controller's record when it
   changes, and the console shows it.
2. **Upload.** An operator uploads the update file. accessd reads the project name
   and version in it, refuses anything else, and puts it in `ACC_FIRMWARE` under
   the model's name. It makes the bucket if there is none.
3. **Update.** A button on the controller's page, when its version is not the
   uploaded one. accessd sends the request the board already knows
   (`cmd.ctrl.{code}.update`) and shows its answer. The new version in the next
   heartbeat is the proof, and the old one means that the board went back.

Upload and update need the `topology` capability, and both go to `audit_logs`.
accessd does not check the signature: the board does.

This needs one migration (the version field), and permissions on `ACC_FIRMWARE` in
the [`accessd` role](../contract/nats_roles/accessd.yaml), so an organization applies
`contract/` again. Linux controllers show their version, but are not updated this
way.

*Done when:* the F8 has been updated from the console, a file with another key was
refused with the reason on the page, and firmware that cannot connect was seen to go
back. All three passed on 2026-12-28, against a NATS server with exactly the roles in
`contract/`. An update took about 20 seconds and the new version showed about 6 seconds
later. The firmware that could not connect waited 1 minute instead of 10, to keep
the test short.

## In the platform, separately

An **object store** page beside the KV buckets, and the same in the `stone` CLI:
list, upload, download, delete. It is useful to every app, and nothing here waits
for it.

## Not building

- **Automatic or scheduled updates, or "update all".** Update one board, look at its
  doors, then do the next.
- **accessd fetching releases from GitHub.** It may have no internet. A person
  downloads the file.
- **Changing a board's network or server from afar.** One typing error strands a
  board that needs a ladder. Maybe later, with the way back that updates have.
- **Flashing from a browser.** The program does the same job.
- **Flash encryption and secure boot.** They cannot be undone. The board needs a
  locked enclosure instead.

## Order

Step 1, then 2, then 3. Each is useful alone, and each can be the last. Steps 1 and 2
need the F8 on USB. None of this makes the board ready for a door: that is still
[Phase 6](plan-esp32.md#phase-6--field-test).
