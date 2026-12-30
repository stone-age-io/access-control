#include "bench.h"

#ifdef BENCH

#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "core.h"
#include "driver/usb_serial_jtag.h"
#include "driver/usb_serial_jtag_vfs.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "io.h"
#include "nats.h"
#include "nvs.h"
#include "store.h"

// Each line in is a call, as in internal/board/scenario.txt, or one of our own:
//
//   nats      take the NATS settings, before "start", with the same two words
//   relays    say which relays are on
//   live      go on as normal, with the real time and inputs
//   gc        collect, and say how long it took
//   restart   lose nothing
//   fail      do what a failed module does
//   wipe      empty the store, and restart
//   tear      leave half a record at the end of the log, as a power cut does, and
//             restart
//   set       write a setting (see nats.h) to NVS; "\n" is a new line
//
// Each line out starts with '@': "@=" and an effect, or "@done" and how long
// the call took.

bool bench_online = true;
static bool live;

void bench_effect(const char *format, ...)
{
    va_list args;
    va_start(args, format);
    printf("@= ");
    vprintf(format, args);
    printf("\n");
    va_end(args);
}

// next_line returns the next whole line, or NULL if none has come within wait.
static char *next_line(TickType_t wait)
{
    static char line[4096];
    static size_t len;
    char ch;
    while (usb_serial_jtag_read_bytes(&ch, 1, wait) == 1) {
        if (ch == '\n') {
            line[len] = 0;
            len = 0;
            return line;
        }
        if (len < sizeof(line) - 1) {
            line[len++] = ch;
        }
    }
    return NULL;
}

static void say_relays(void)
{
    uint8_t inputs, relays;
    bool ok = io_read(&inputs, &relays);
    char on[IO_COUNT + 1];
    int n = 0;
    for (int i = 0; i < IO_COUNT; i++) {
        if (relays & 1 << i) {
            on[n++] = '1' + i;
        }
    }
    on[n] = 0;
    bench_effect("relays %s%s", ok ? "" : "FAULT ", n > 0 ? on : "-");
}

static void set(const char *key, char *value)
{
    char *to = value;
    for (const char *from = value; *from; from++) {
        if (from[0] == '\\' && from[1] == 'n') {
            *to++ = '\n';
            from++;
        } else {
            *to++ = *from;
        }
    }
    *to = 0;
    nvs_handle_t h;
    ESP_ERROR_CHECK(nvs_open("acc", NVS_READWRITE, &h));
    ESP_ERROR_CHECK(nvs_set_str(h, key, value));
    ESP_ERROR_CHECK(nvs_commit(h));
    nvs_close(h);
}

static void play(char *line)
{
    int64_t t = esp_timer_get_time();
    char *call = strsep(&line, " ");
    char *a = strsep(&line, " ");
    static char none[1];
    char *b = line;
    a = a ? a : "";
    b = b ? b : none;
    if (strcmp(call, "start") == 0) {
        core_start(a, b, "");
    } else if (strcmp(call, "nats") == 0) {
        nats_open(a, b);
    } else if (strcmp(call, "now") == 0) {
        core_now(strtoll(a, NULL, 10) * 1000, strtoll(b, NULL, 10) * 1000); // "-" is 0: not known
    } else if (strcmp(call, "inputs") == 0) {
        uint8_t bits = 0;
        for (; *a >= '1' && *a <= '8'; a++) {
            bits |= 1 << (*a - '1');
        }
        core_set_inputs(bits);
    } else if (strcmp(call, "put") == 0) {
        if (!core_put(a, strlen(a), b, strlen(b))) {
            bench_effect("put failed");
        }
    } else if (strcmp(call, "del") == 0) {
        if (!core_remove(a, strlen(a))) {
            bench_effect("del failed");
        }
    } else if (strcmp(call, "synced") == 0) {
        core_synced(*a ? strtoll(a, NULL, 10) : time(NULL), "");
    } else if (strcmp(call, "msg") == 0) {
        core_message(a, strlen(a), b, strlen(b));
    } else if (strcmp(call, "bus") == 0) {
        uint8_t data[64];
        size_t n = 0;
        for (unsigned byte; n < sizeof(data) && sscanf(a, "%2x", &byte) == 1; a += 2) {
            data[n++] = byte;
        }
        core_bus(data, n);
    } else if (strcmp(call, "tick") == 0) {
        core_tick();
    } else if (strcmp(call, "heartbeat") == 0) {
        core_heartbeat("v1");
    } else if (strcmp(call, "health") == 0) {
        core_health(true, 0, "nats://test", "v1");
    } else if (strcmp(call, "set") == 0) {
        set(a, b);
    } else if (strcmp(call, "resend") == 0) {
        core_resend();
    } else if (strcmp(call, "offline") == 0 || strcmp(call, "online") == 0) {
        bench_online = strcmp(call, "online") == 0;
    } else if (strcmp(call, "relays") == 0) {
        say_relays();
    } else if (strcmp(call, "gc") == 0) {
        core_gc();
    } else if (strcmp(call, "live") == 0) {
        live = true;
    } else if (strcmp(call, "restart") == 0) {
        store_sync();
        esp_restart();
    } else if (strcmp(call, "fail") == 0) {
        core_fail("the bench", "asked for it");
    } else if (strcmp(call, "tear") == 0) {
        store_append(0, (const uint8_t *)"torn", 4);
        store_sync();
        esp_restart();
    } else if (strcmp(call, "wipe") == 0) {
        store_wipe();
        esp_restart();
    } else {
        bench_effect("unknown call %s", call);
    }
    printf("@done %lld us\n", esp_timer_get_time() - t);
}

void bench_run(void)
{
    usb_serial_jtag_driver_config_t cfg = {.tx_buffer_size = 4096, .rx_buffer_size = 4096};
    ESP_ERROR_CHECK(usb_serial_jtag_driver_install(&cfg));
    usb_serial_jtag_vfs_use_driver();
    printf("@ready\n");
    while (!live) {
        char *line = next_line(portMAX_DELAY);
        if (line != NULL) {
            play(line);
        }
    }
}

bool bench_poll(void)
{
    char *line = next_line(0);
    if (line != NULL) {
        play(line);
    }
    return line != NULL;
}

#endif
