# Choosing a Controller

There are two kinds of controller:

- the **KinCony F8**, an ESP32-S3 board that runs only our firmware;
- the **KinCony Server-Mini and Pi5R8**, Raspberry Pi based boards that run
  `access-controller` on Linux.

Each has its own page: [KinCony F8](f8.md) and [Edge Controller](controller.md) for the
Pi boards. Pin maps and wiring of both are in [Hardware & Readers](hardware.md).

## In short

- **Use the F8 for a box that only runs doors.** There is no operating system to
  install, secure or update, and firmware updates come from the console.
- **Use a Pi board when the box should do more:** run a NATS leaf node or other
  programs, keep data, or join a network the F8 cannot.

You can mix them. To accessd and the console both are controllers, and a door moves
from one to the other by changing its controller in the console and moving its wires.

## What is the same

Both run the same Go code for the decision, the door alarms, areas, aux points and
the OSDP protocol, and CI compares the F8's build with the Linux one on every change.
So a card gets the same answer on both, except while the F8 [does not know the
time](#no-time-no-entry).

Both have 8 relays and 8 inputs, keep deciding taps while NATS is down, and report
their version and health over NATS. A door with a door contact and an exit button
uses two inputs, so either one fits four such doors.

## Reasons to choose

| | F8 | Pi boards |
|---|---|---|
| **Other programs on the box** | No | Yes, such as a leaf node |
| **Network** | Cable or 2.4 GHz WiFi, not both | Whatever Linux supports: VPN, VLANs, a cellular modem |
| **Storage** | Flash for the policy: 32,768 cardholders, with one card each | A disk, and no fixed limit |
| **Speed** | A tap at the door takes about 30 ms, and now and then 1 s | More headroom. At a door you will rarely notice |
| **Operating system** | None | Linux, which you install, secure and update |
| **Set up** | [`board-setup`](f8.md#1-set-up-a-board), over USB | [`install.sh`](controller.md#running-as-a-service) on the box, and a config file |
| **Update** | [From the console](f8.md#3-update-the-firmware). It goes back by itself if the new firmware fails | `install.sh` of the new release, on the box. It goes back if the new version does not run, but not if it cannot connect |
| **A relay that wears out** | Can be replaced | Repair or replace the board |

### One Pi board and several F8s

A site could have one Pi board that runs a leaf node, with F8s on its other doors
connected to that. Then only the leaf node needs a connection to the outside.
**We have not tried this.** A leaf node does not keep the policy by itself: while
the outside connection is down, each controller decides from its own copy, as it does
without a leaf node.

## Smaller differences

| | F8 | Pi boards |
|---|---|---|
| **On site** | A [small screen](f8.md#2-read-the-screen): network, NATS, policy and time | A [status page](controller.md#5-the-local-status-page), if you turn it on |
| **Prometheus metrics** | No | Yes, if you turn them on |
| **Policy after a restart without NATS** | Always kept, 72 hours | Only with the [offline cache](controller.md#33-offline-cache) turned on: 72 hours, can be changed |
| **Events while NATS is down** | In memory, 256 | In memory, as many as fit the NATS client's buffer |
| **Login to NATS** | `.creds` file or platform | The same, or an nkey, token or password |
| **Updates are signed** | Yes: over NATS it accepts only firmware signed with the same key | No: releases have checksums |

On both, a restart while NATS is down loses the events that were waiting.

### No time, no entry

After a power cut the F8 denies every tap until its battery clock or the network
gives it the time, because it cannot judge a schedule without it. Exit buttons still
work. A Pi board uses its system clock as it is, so make sure that is right after a
power cut.

### Physical security

Put either one in a locked enclosure: whoever holds it can read its card values and
logins, unless you encrypt the disk of a Pi board yourself. Two points are special
to the F8. Whoever reaches its USB port can replace its firmware, and each relay has
a [manual switch](hardware.md#9-kincony-f8-esp32-s3) that opens a strike whatever
the policy says.

## What has been tested

All three are at the same stage: finish the
[bench checklist](hardware.md#8-bench-checklist) before you use one on a door.

| | F8 | Pi5R8 | Server-Mini |
|---|---|---|---|
| **Relays** | Tested | 1 and 2 | Not yet |
| **Inputs** | Not yet | Input 1 | Not yet |
| **A real OSDP reader** | Not yet | Not yet | Not yet |
| **A long run** | [52 hours on WiFi](plan-esp32.md#phase-6--field-test), every tap decided correctly | Not yet | Not yet |

The F8's wired network port, and a power cut with its clock battery fitted, are not
tested yet either. OSDP is not encrypted on any of them yet.
