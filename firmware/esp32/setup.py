"""Tell a board who it is, and which network and NATS server to use, over USB.

    python setup.py COM5

Run it from an ESP-IDF shell. It asks for everything each time and replaces all
the board's settings. The policy in the board's store is not touched.
"""
import csv
import getpass
import pathlib
import subprocess
import sys
import tempfile

# The nvs partition in partitions.csv.
OFFSET, SIZE = "0x11000", "0x8000"


def write(port, settings):
    # The secrets are in a file for a moment: in a folder only this user can
    # read, and deleted at the end.
    with tempfile.TemporaryDirectory() as d:
        rows, image = pathlib.Path(d, "settings.csv"), pathlib.Path(d, "settings.bin")
        with rows.open("w", newline="", encoding="utf-8") as f:
            w = csv.writer(f)
            w.writerow(["key", "type", "encoding", "value"])
            w.writerow(["acc", "namespace", "", ""])
            for key, value in settings.items():
                if value:
                    w.writerow([key, "data", "string", value])
        run = [sys.executable, "-m"]
        subprocess.run([*run, "esp_idf_nvs_partition_gen", "generate", rows, image, SIZE],
                       check=True, stdout=subprocess.DEVNULL)
        subprocess.run([*run, "esptool", "--chip", "esp32s3", "--port", port, "write-flash", OFFSET, image], check=True)


def ask(what, longest, shortest=0, prompt=input):
    while True:
        value = prompt(f"{what}: ")
        if shortest <= len(value.encode()) <= longest or (value == "" and shortest == 0):
            return value
        print(f"  {shortest} to {longest} characters, please")


def ask_file(what):
    while True:
        name = ask(what, 260).strip('"')
        text = pathlib.Path(name).read_text(encoding="utf-8") if name else ""
        if len(text.encode()) < 4000:  # what the board can keep under one key
            return text
        print("  too long: at most 4000 bytes")


def main():
    settings = {
        "code": ask("Controller code, as in the console", 32, 1),
        "location": ask("Location code", 32, 1),
        "app": ask("Subject app token (empty: acc)", 16),
        "ssid": ask("WiFi network, 2.4 GHz (empty: use the cable)", 32),
    }
    if settings["ssid"]:
        settings["wifi_pass"] = ask("WiFi password (not shown)", 63, 8, getpass.getpass)
    settings["nats"] = ask("NATS server, as tls://host:port (nats:// is NOT encrypted)", 128, 1)
    while not settings["nats"].startswith(("tls://", "nats://")):
        settings["nats"] = ask("  start it with tls:// or nats://", 128, 1)
    settings["platform"] = ask("Stone-Age platform to get the NATS login from, https://... (empty: a .creds file)", 128)
    if settings["platform"]:
        settings["identity"] = ask("The Thing's email", 128, 1)
        settings["password"] = ask("The Thing's password (not shown)", 128, 1, getpass.getpass)
    else:
        settings["creds"] = ask_file("NATS .creds file (empty: none)")
    if settings["platform"] or settings["nats"].startswith("tls://"):
        settings["ca"] = ask_file("CA certificate, a .pem file (empty: the servers have public ones)")
    write(sys.argv[1], settings)
    print("Done. The board has restarted with these settings.")


if __name__ == "__main__":
    main()
