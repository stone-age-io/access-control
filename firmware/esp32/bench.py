"""Test the controller on a real F8, with NOTHING wired to its relays.

    python bench.py COM5 [scenario] [doors]     both, unless one is named

Build and flash it with -DBENCH=1 first. Run this from an ESP-IDF shell, whose
Python has pyserial.

  scenario  plays internal/board/scenario.txt and compares every effect
  doors     the same controller with the real clock, relays and restarts

IT EMPTIES THE BOARD'S STORE.
"""
import json
import pathlib
import re
import sys
import time

import serial

SCENARIO = pathlib.Path(__file__).parents[2] / "internal/board/scenario.txt"
failures = 0


class Board:
    def __init__(self, port):
        self.log = []
        self.s = serial.Serial()
        self.s.port, self.s.baudrate, self.s.timeout = port, 115200, 0.2
        self.s.dtr = self.s.rts = False
        self.s.open()
        # Reset. Windows passes a change of RTS on only when DTR is written after it.
        for level in (True, False):
            self.s.rts = level
            self.s.dtr = False
            time.sleep(0.2)
        self.s.reset_input_buffer()  # it can hold the @ready of the start before
        self.wait("@ready")

    def lines(self, seconds):
        end = time.time() + seconds
        buf = b""
        while time.time() < end:
            try:
                buf += self.s.read(self.s.in_waiting or 1)
            except serial.SerialException:  # USB goes away in a restart
                time.sleep(0.1)
                continue
            while b"\n" in buf:
                raw, buf = buf.split(b"\n", 1)
                line = raw.decode("utf-8", "replace").strip()
                self.log.append(line)
                yield line
        sys.exit("the board stopped answering:\n" + "\n".join(self.log[-15:]))

    def wait(self, text, seconds=40):
        for line in self.lines(seconds):
            if line.startswith(text):
                return

    def play(self, call):
        """Makes a call. Returns its effects, sorted, and how long it took in ms."""
        self.s.write(call.encode() + b"\n")
        effects = []
        for line in self.lines(10):
            if line.startswith("@= "):
                effects.append(line[1:])
            elif line.startswith("@done "):
                return sorted(effects), int(line.split()[1]) / 1000

    def restart(self, how):
        self.s.write(how.encode() + b"\n")
        self.wait("@ready")

    def relays(self):
        # A running controller's own effects can come in between.
        return next(e for e in self.play("relays")[0] if e.startswith("= relays ")).removeprefix("= relays ")


def check(what, got, want):
    global failures
    ok = got == want
    failures += not ok
    print(f"{'ok    ' if ok else 'FAILED'} {what}" + ("" if ok else f": got {got}, want {want}"), flush=True)


def scenario(b):
    b.restart("wipe")
    calls, wrong, times = 0, 0, []
    text = SCENARIO.read_text(encoding="utf-8")
    for m in re.finditer(r"^> (.*)\n((?:= .*\n?)*)", text, re.M):
        call, want = m[1].strip(), m[2].splitlines()
        got, ms = b.play(call)
        # The board says its real memory and reset reason. scenario.txt has 1 to 4.
        got = [re.sub(r'"board":\{.*?\}', '"board":{"free_ram":1,"lowest_ram":2,"free_psram":3,"reset_reason":4}', e) for e in got]
        calls += 1
        times.append((ms, call[:50]))
        if got != want:
            wrong += 1
            print(f"  {call}\n    got  {got}\n    want {want}")
    check(f"scenario: {calls} calls, {wrong} wrong", (wrong, calls > 50), (0, True))
    times.sort()
    print(f"       median {times[len(times) // 2][0]:.1f} ms, slowest {times[-1][0]:.1f} ms ({times[-1][1]})")


def put(b, kind, code, **record):
    check(f"put {kind}.{code}", b.play(f"put {kind}.{code} {json.dumps({'code': code, **record})}")[0], [])


def doors(b):
    """Relay 1 a strike, 2 a maglock, 3 a strike held open by its posture."""
    b.restart("wipe")
    b.play("start BOX1 hq")
    always = [{"days": [0, 1, 2, 3, 4, 5, 6], "start": "00:00", "end": "23:59"}]
    here = {"type": "door", "location": "hq", "controller_code": "BOX1", "reader_address": -1}
    put(b, "location", "hq", name="HQ", timezone="UTC")
    put(b, "sched", "always", windows=always)
    put(b, "portal", "front", posture="secure", pulse_seconds=2, lock_relay=1, **here)
    put(b, "portal", "back", posture="secure", pulse_seconds=2, lock_relay=2, lock_type="maglock", **here)
    put(b, "portal", "lobby", posture="unlocked", pulse_seconds=2, lock_relay=3, **here)
    put(b, "group", "all", portal_codes=["front", "back"], schedule_code="always")
    put(b, "role", "all", group_codes=["all"])
    b.play('put user.u1 {"code":"u1","status":"active","role_codes":["all"]}')
    b.play('put cred.CARD1 {"value":"CARD1","user_code":"u1","status":"active"}')
    b.play("synced")
    b.play("live")
    time.sleep(1.5)
    check("armed: the maglock locked, the unlocked door held open", b.relays(), "23")

    def tap(door, card, on, off):
        effects, ms = b.play(f"msg acc.hq.tap.door.{door} {card}")
        print(f"       tap at {door}: {ms:.0f} ms")
        check(f"{card} at {door}", b.relays(), on)
        time.sleep(2.3)
        check("  2 s later", b.relays(), off)
        return effects

    tap("front", "CARD1", "123", "23")
    tap("back", "CARD1", "3", "23")
    effects = tap("front", "NOPE", "23", "23")
    check("  and it says why", "deny_unknown_credential" in str(effects), True)
    b.play('msg acc.hq.cmd.door.lobby.posture {"posture":"lockdown"}')
    check("lockdown lets go of the lobby", b.relays(), "2")

    b.restart("restart")
    check("through a restart: the maglock stayed locked", b.relays(), "2")
    b.play("start BOX1 hq")
    b.play("live")
    time.sleep(1.5)
    check("armed again; the lockdown was an override, and is gone", b.relays(), "23")
    tap("front", "CARD1", "123", "23")
    check("a pulse is on", (b.play("msg acc.hq.tap.door.front CARD1"), b.relays())[1], "123")
    b.restart("restart")
    print(f"       relays while starting: {b.relays()}")
    b.play("start BOX1 hq")
    b.play("live")
    time.sleep(1.5)
    check("a pulse that a restart cut short is over", b.relays(), "23")

    b.play("msg acc.hq.tap.door.front CARD1")
    b.play("msg acc.hq.tap.door.back CARD1")
    check("both doors are open", b.relays(), "13")
    b.restart("fail")
    check("a failed module locks every door", b.relays(), "2")


    b.play("start BOX1 hq")
    b.play("synced 1")  # last current in 1970
    b.restart("restart")
    b.play("start BOX1 hq")
    b.play("live")
    time.sleep(8)  # the network brings the time
    check("a policy that is too old opens nothing", b.relays(), "2")

    # The store cuts the log's end off, and must find what it writes after that.
    b.restart("tear")
    b.play("start BOX1 hq")
    b.play('put cred.CARD2 {"value":"CARD2","user_code":"u1","status":"active"}')
    b.play("synced")
    b.play("live")
    time.sleep(1.5)
    tap("front", "CARD2", "123", "23")
    b.restart("restart")
    b.play("start BOX1 hq")
    b.play("live")
    time.sleep(1.5)
    tap("front", "CARD2", "123", "23")

    print(f"       a collection: {b.play('gc')[1]:.0f} ms")
    b.restart("wipe")
    b.play("start BOX1 hq")
    b.play("synced")
    b.play("live")
    time.sleep(1.5)
    check("no policy uses any relay: all off", b.relays(), "-")


board = Board(sys.argv[1])
for test in sys.argv[2:] or ["scenario", "doors"]:
    {"scenario": scenario, "doors": doors}[test](board)
bad = [line for line in board.log if re.search(r"Guru|assert|abort\(\)|the module failed", line)]
check("no crash", bad, [])
print("PASS" if failures == 0 else f"FAIL: {failures}")
sys.exit(failures != 0)
