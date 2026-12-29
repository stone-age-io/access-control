# F8 Test Sheet: Inputs, HID Signo Reader, Cable, Clock Battery

For the board `F8-TEST` and its door `dock-1` (relay 1), on firmware v0.10.0. The
console is at <http://192.168.86.66:8090>. Write what you see in the last column, also
if it is right. Do the parts in order: each uses what the one before it proved.

Delete this page when its results are in
[Hardware & Readers](hardware.md#8-bench-checklist).

**You need:** two bits of wire, or better a real door contact and a button; the Signo;
a **12 V DC** supply; a card; a network cable; the clock battery.

The screen goes dark after 10 minutes, and then lights for 10 seconds of each minute.
Press **Download** for another 10 minutes. [What it says](f8.md#2-read-the-screen).

> [!WARNING]
> **Before you wire anything**
> - Turn the power off, and unplug USB too: it also powers the board.
> - The Signo takes **12 V**. The F8 also accepts 24 V, so if yours has a 24 V supply,
>   give the reader its own.
> - Connect nothing to the relays. You listen for the click and look at the LED.
> - An input gets only a contact. Never put a voltage on it.

---

## 1. Inputs

**Wire:** a contact goes between an input's terminal and the ground (GND or COM) of the
input terminals. KinCony calls them dry contacts but does not say which terminal is the
other side, so read the print on the board.

| # | Do | Expect on the screen, line 7 | Result |
| :--- | :--- | :--- | :--- |
| 1.1 | Nothing connected | `INPUTS  --------` | |
| 1.2 | Close input 1 | `INPUTS  1-------` within a second or so | |
| 1.3 | Open it again | `INPUTS  --------` | |
| 1.4 | The same for 2 to 8, one at a time | Only that number each time | |

If nothing shows, stop there and tell me what is printed beside the terminals.

## 2. A door with a contact and an exit button

**Wire:** the door contact on input 1, the button on input 2. A bit of wire does for
both: **closed means that the door is shut**.

**In the console**, edit the portal `dock-1`: DPS input 1, REX input 2, Held-open 30
seconds. Leave the contacts as they are (DPS normally closed, REX normally open), and
"REX releases the lock" off. Close input 1 before you save.

Open the console's Events page and keep it in view. **Grant (unlock once)** is on the
portal's page.

| # | Do | Expect | Result |
| :--- | :--- | :--- | :--- |
| 2.1 | Open the door (open input 1), then shut it | A **forced** alarm | |
| 2.2 | Press Grant. Open the door within 10 seconds, and shut it | Relay 1 clicks for 2 seconds. No alarm | |
| 2.3 | Wait 15 seconds. Press the button (close input 2 for a moment). Open the door within 10 seconds, and shut it | No alarm, and relay 1 does **not** click | |
| 2.4 | Press Grant, and do not open the door | **no_entry**, 10 to 20 seconds later | |
| 2.5 | Press Grant, open the door and leave it open | **held**, about 30 seconds after you opened it | |
| 2.6 | Shut it | **held_clear** | |
| 2.7 | Wait 15 seconds. Turn on "REX releases the lock". Press the button | Relay 1 clicks for 2 seconds | |

If 2.1 gives an alarm when you *shut* the door, the contact works the other way round.
For a real contact, change "DPS contact" to normally open. Write down which it was.

## 3. The fire input

**Wire:** a contact on input 3. **In the console**, add an aux input: location `hq`,
controller `F8-TEST`, input 3, type fire.

| # | Do | Expect | Result |
| :--- | :--- | :--- | :--- |
| 3.1 | Close input 3 | A fire event | |
| 3.2 | With it closed, open the door without a grant, and shut it | **No** forced alarm: this location suppresses them during fire | |
| 3.3 | Open input 3 | The fire is cleared | |
| 3.4 | Open the door without a grant again | A **forced** alarm | |

Delete the aux input afterwards.

## 4. The HID Signo reader

### Wire it, with the power off

From HID's own guide for the Signo 20 and 40, with or without keypad:

| Signo wire | Terminal | To |
| :--- | :--- | :--- |
| Red | 1 | +12 V |
| Black | 2 | Ground of the 12 V supply |
| White | 3, RS485 A | A of the F8's RS485 |
| Green | 4, RS485 B | B of the F8's RS485 |
| Bare | (none) | Leave it off, for a short cable on a bench |

- If you have another model, such as the 25B, its colours differ: follow its own sheet.
- With a separate supply for the reader, also join its ground to the F8's ground.
- The reader draws up to 250 mA. Do not take that from a terminal of the F8 unless the
  board says that it is a 12 V output.
- A short cable needs no 120 Ω resistor. HID asks for one above 61 m.
- Do not use the wiring of an old iCLASS reader: its A and B are the other way round.

### How the reader must be set

Our firmware speaks **OSDP at address 0, 9600 baud, without encryption**. HID says that
its OSDP readers come at address 0 and 9600 baud. HID's guide does **not** say whether a
new Signo starts in OSDP or in Wiegand mode, so ask the seller for one set to OSDP, or
check it with the **HID Reader Manager** app over Bluetooth:

- OSDP on, address 0, 9600 baud;
- Secure Mode **off**. If a system has paired with the reader before, it may accept only
  that system's key.

HID may need to approve an account for that app, so install it and try to sign in
**before** you start.

### Does it answer?

**In the console**, edit `dock-1`: turn **OSDP reader** on, address 0. Then give power,
to the reader too.

| # | Do | Expect | Result |
| :--- | :--- | :--- | :--- |
| 4.1 | Power the reader | It beeps and its LED flashes | |
| 4.2 | Look at line 8 of the F8's screen | `READERS 1 OF 1` | |
| 4.3 | Unplug the reader's white wire | `READERS 0 OF 1` within a few seconds | |
| 4.4 | Plug it in again | `READERS 1 OF 1` within about 15 seconds | |

**`READERS 0 OF 1`?** Try these in order, turning the reader's power off and on after
each:

1. Swap white and green. Labels for A and B differ between makers, and this harms
   nothing.
2. Check that the grounds are joined.
3. Check the reader's settings in the app: OSDP, address 0, 9600 baud.

### Does a card open the door?

| # | Do | Expect | Result |
| :--- | :--- | :--- | :--- |
| 4.5 | Hold an unknown card to it | On the Events page: denied, `deny_unknown_credential`, source `osdp` | |
| 4.6 | Work out the card's value (see below), and add it to a cardholder who has the role `soak-all` | It saves | |
| 4.7 | Hold the card to it | `allow_grant`, and relay 1 clicks for 2 seconds | |
| 4.8 | Hold it there 10 times, a few seconds apart | 10 events, all allowed | |
| 4.9 | Another card of the same kind | Denied: its value is different | |
| 4.10 | Set the credential to revoked. Try the card | Denied, `deny_revoked` | |

**Nothing at 4.5, though the screen says `READERS 1 OF 1`?** The reader may refuse to
send cards without encryption: the screen counts any answer, a refusal included. Turn
Secure Mode off in the app.

**The card's value (4.6)** is the bits that the reader sends, written in hex. The F8 shows
it nowhere, on purpose, but it follows from the card's format, facility code and number.
What we do not know yet is how the Signo packs the bits into bytes, so there are four
candidates. For a standard 26-bit card (H10301), facility 123, number 4567:

| Try | Packing | Value |
| :--- | :--- | :--- |
| 1 | From the left, zeros after it. This is what we expect | `bd88eb80` |
| 2 | From the right, zeros before it | `02f623ae` |
| 3 | As 1, with the bits of each byte reversed | `bd11d701` |
| 4 | As 2, with the bits of each byte reversed | `406fc475` |

Add one, in lowercase, hold the card to the reader, and go on to the next if it is still
`deny_unknown_credential`. **Write down which one works:** it is the same for all your
cards. If none does, the card has another format than you think, or the reader changes
it. Then we need a test build that prints the value over USB.

Write down for the docs: the reader's model number, the kind of card, the number printed
on it, and the value.

## 5. The cable

The board must be told to use the cable: run `board-setup` without a file
([how](f8.md#change-its-settings-later)). It asks **everything** again. The answers for
this board: code `F8-TEST`, location `hq`, token empty, WiFi **empty**, server
`nats://192.168.86.66:4222`, and the same login as last time.

| # | Do | Expect | Result |
| :--- | :--- | :--- | :--- |
| 5.1 | Run `board-setup` with the cable plugged in | It ends with `Done.` | |
| 5.2 | Look at the screen | An address on line 4, `NATS CONNECTED`, `POLICY OK` | |
| 5.3 | Unplug the cable | `NO NETWORK CABLE`, and later `POLICY OK, OFFLINE` | |
| 5.4 | Hold the card to the reader (if part 4 worked) | Relay 1 clicks, without a network | |
| 5.5 | Plug the cable in again | `NATS CONNECTED`, and the tap of 5.4 appears in Events | |

## 6. The clock battery

Leave the board on the cable, so that you can take its network away.

**Fit the battery with the power off.** KinCony does not say which type the F8 takes.
Read the size on the socket: another of their boards with this clock takes a CR1220.

| # | Do | Expect | Result |
| :--- | :--- | :--- | :--- |
| 6.1 | Battery in, cable in, power on | The right date and time (UTC) on line 6. This also sets the clock chip | |
| 6.2 | Unplug the network cable, then the power, **and USB**. Wait 5 minutes | The screen is dark | |
| 6.3 | Power on, with no network | The right time, and `POLICY OK, OFFLINE`, within seconds | |
| 6.4 | Hold the card to the reader (if part 4 worked) | Relay 1 clicks | |
| 6.5 | Take the battery out with the power off. Power on, with no network | `TIME NOT KNOWN` and `WAITING FOR TIME`. The card is denied | |
| 6.6 | Plug the cable in | The time comes back, then `POLICY OK` | |

Put the battery back, with the power off, and do 6.1 once more.

---

## Afterwards

1. Set `dock-1` back: no DPS, REX or OSDP reader, Held-open 0, "REX releases the lock"
   off. Otherwise it keeps looking for a reader.
2. Run `board-setup` again if you want WiFi back.
3. Send me the results. I put them in the docs.
