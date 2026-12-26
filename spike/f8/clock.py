"""Watch the F8 board test, and set its clock from this PC's.

    python clock.py COM4          reset the board, show the clock, and compare it with the PC's
    python clock.py COM4 --set    the same, then set the clock and compare again

Run it from an ESP-IDF shell, whose Python has pyserial.
"""
import re
import sys
import time

import serial

s = serial.Serial()
s.port, s.baudrate, s.timeout = sys.argv[1], 115200, 0.2
s.dtr = s.rts = False
s.open()
# Reset. Windows passes a change of RTS on only when DTR is written after it.
s.rts = True
s.dtr = False
time.sleep(0.2)
s.rts = False
s.dtr = False


def watch(seconds):
    buf, end = b"", time.time() + seconds
    while time.time() < end:
        buf += s.read(4096)
        while b"\n" in buf:
            raw, buf = buf.split(b"\n", 1)
            line = raw.decode("utf-8", "replace").strip()
            if " f8: " not in line:
                continue
            line = line.split(" f8: ", 1)[1]
            m = re.search(r"UTC \((-?\d+)\)", line)
            if m:
                line += f"  [{int(m[1]) - time.time():+.1f} s from this PC]"
            print(line, flush=True)


watch(8)
if "--set" in sys.argv:
    time.sleep(1 - time.time() % 1)  # on a whole second
    s.write(f"T{round(time.time())}\n".encode())
    watch(12)
