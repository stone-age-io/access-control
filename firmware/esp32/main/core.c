#include "core.h"

#include <inttypes.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "bench.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "io.h"
#include "nats.h"
#include "rs485.h"
#include "store.h"
#include "wasm_export.h"

static const char *TAG = "core";

#define STACK (64 * 1024)
#define COMPACT_RECORDS 16 // one step, about 50 ms

extern const uint8_t wasm_start[] asm("_binary_core_wasm_start");
extern const uint8_t wasm_end[] asm("_binary_core_wasm_end");

static wasm_module_inst_t inst;
static wasm_exec_env_t env;
static uint32_t buf_app, buf_size; // the buffer we share with the module

static struct {
    wasm_function_inst_t open, start, now, set_inputs, message, tick, resend, heartbeat, health, ready, bus, readers, apply, remove, synced, note, gc,
        compact, compact_step;
} fn;

// ---- What the module calls -------------------------------------------------
//
// WAMR checks that each buffer lies inside the module's memory ("*~" in a
// signature: a pointer, then its length).

static int32_t imp_file_size(wasm_exec_env_t e, int32_t id) { return store_size(id); }
static int32_t imp_file_read(wasm_exec_env_t e, int32_t id, int32_t off, uint8_t *dst, int32_t n)
{
    return store_read(id, off, dst, n);
}
static int32_t imp_file_append(wasm_exec_env_t e, int32_t id, const uint8_t *src, int32_t n)
{
    return store_append(id, src, n);
}
static int32_t imp_file_truncate(wasm_exec_env_t e, int32_t id, int32_t size) { return store_truncate(id, size); }
static int32_t imp_file_replace(wasm_exec_env_t e) { return store_replace(); }

static int32_t imp_relay_arm(wasm_exec_env_t e, int32_t relay, int32_t maglock)
{
    BENCH_EFFECT("arm %" PRId32 " %s", relay, maglock ? "maglock" : "strike");
    return io_arm(relay, maglock);
}
static void imp_relay_disarm(wasm_exec_env_t e, int32_t relay)
{
    BENCH_EFFECT("disarm %" PRId32, relay);
    io_disarm(relay);
}
static void imp_relay_pulse(wasm_exec_env_t e, int32_t relay, int32_t seconds)
{
    BENCH_EFFECT("pulse %" PRId32 " %" PRId32, relay, seconds);
    io_pulse(relay, seconds);
}
static void imp_relay_hold(wasm_exec_env_t e, int32_t relay, int32_t held)
{
    BENCH_EFFECT("hold %" PRId32 " %s", relay, held ? "on" : "off");
    io_hold(relay, held);
}
static void imp_rs485_send(wasm_exec_env_t e, const uint8_t *frame, int32_t n)
{
#ifdef BENCH
    char hex[65] = "";
    for (int i = 0; i < n && i < 32; i++) {
        snprintf(hex + 2 * i, 3, "%02x", frame[i]);
    }
    BENCH_EFFECT("rs485 %s", hex);
#endif
    rs485_send(frame, n);
}
static void imp_publish(wasm_exec_env_t e, const char *subject, int32_t slen, const char *data, int32_t dlen,
                        int32_t event)
{
    BENCH_EFFECT("publish %.*s %.*s", (int)slen, subject, (int)dlen, data);
    nats_publish(subject, slen, data, dlen, event);
}
static void imp_subscribe(wasm_exec_env_t e, const char *subject, int32_t n) { nats_subscribe(subject, n); }
static void imp_health_subject(wasm_exec_env_t e, const char *subject, int32_t n) { nats_health_subject(subject, n); }
static void imp_update_subject(wasm_exec_env_t e, const char *subject, int32_t n) { nats_update_subject(subject, n); }
static void imp_health_reply(wasm_exec_env_t e, const char *data, int32_t n)
{
    BENCH_EFFECT("health %.*s", (int)n, data);
    nats_health_reply(data, n);
}
static int32_t imp_status_put(wasm_exec_env_t e, const char *key, int32_t klen, const char *value, int32_t vlen)
{
    BENCH_EFFECT("status %.*s%s%.*s", (int)klen, key, vlen > 0 ? " " : "", (int)vlen, value);
    return nats_status(key, klen, value, vlen) || BENCH_ONLINE;
}
static void imp_log(wasm_exec_env_t e, const char *msg, int32_t n)
{
    BENCH_EFFECT("log %.*s", (int)n, msg);
    ESP_LOGW(TAG, "%.*s", (int)n, msg);
}

static NativeSymbol natives[] = {
    {"file_size", (void *)imp_file_size, "(i)i", NULL},
    {"file_read", (void *)imp_file_read, "(ii*~)i", NULL},
    {"file_append", (void *)imp_file_append, "(i*~)i", NULL},
    {"file_truncate", (void *)imp_file_truncate, "(ii)i", NULL},
    {"file_replace", (void *)imp_file_replace, "()i", NULL},
    {"relay_arm", (void *)imp_relay_arm, "(ii)i", NULL},
    {"relay_disarm", (void *)imp_relay_disarm, "(i)", NULL},
    {"relay_pulse", (void *)imp_relay_pulse, "(ii)", NULL},
    {"relay_hold", (void *)imp_relay_hold, "(ii)", NULL},
    {"rs485_send", (void *)imp_rs485_send, "(*~)", NULL},
    {"publish", (void *)imp_publish, "(*~*~i)", NULL},
    {"subscribe", (void *)imp_subscribe, "(*~)", NULL},
    {"health_subject", (void *)imp_health_subject, "(*~)", NULL},
    {"update_subject", (void *)imp_update_subject, "(*~)", NULL},
    {"health_reply", (void *)imp_health_reply, "(*~)", NULL},
    {"status_put", (void *)imp_status_put, "(*~*~)i", NULL},
    {"log", (void *)imp_log, "(*~)", NULL},
};

// ---- Calling the module ----------------------------------------------------

void core_fail(const char *what, const char *why)
{
    ESP_LOGE(TAG, "%s: %s; locking every door and restarting", what, why);
    io_lock_all();
    esp_restart();
}

// call runs an export and returns its result, if it has one. argv holds the
// arguments, 32 bits each, and must have room for the result.
static int32_t call(wasm_function_inst_t f, uint32_t argc, uint32_t *argv)
{
    if (!wasm_runtime_call_wasm(env, f, argc, argv)) {
        core_fail("the module failed", wasm_runtime_get_exception(inst));
    }
    return (int32_t)argv[0];
}

static wasm_function_inst_t find(const char *name)
{
    wasm_function_inst_t f = wasm_runtime_lookup_function(inst, name);
    if (f == NULL) {
        core_fail("the module has no export", name);
    }
    return f;
}

// copy_in puts a and b back to back in the shared buffer. False if they do not
// fit.
static bool copy_in(const char *a, size_t alen, const char *b, size_t blen)
{
    if (alen > buf_size || blen > buf_size - alen) {
        ESP_LOGE(TAG, "too big: %u bytes", (unsigned)(alen + blen));
        return false;
    }
    // Ask every time: the module's memory can move when it grows.
    char *p = wasm_runtime_addr_app_to_native(inst, buf_app);
    memcpy(p, a, alen);
    memcpy(p + alen, b, blen);
    return true;
}

// Everything WAMR allocates goes in PSRAM: loading makes thousands of small
// allocations, which would use up the internal RAM the network needs.
static void *psram_malloc(unsigned int size) { return heap_caps_malloc(size, MALLOC_CAP_SPIRAM); }
static void *psram_realloc(void *p, unsigned int size) { return heap_caps_realloc(p, size, MALLOC_CAP_SPIRAM); }

int core_open(void)
{
    int64_t t = esp_timer_get_time();
    RuntimeInitArgs init = {
        .mem_alloc_type = Alloc_With_Allocator,
        .mem_alloc_option.allocator =
            {
                .malloc_func = (void *)psram_malloc,
                .realloc_func = (void *)psram_realloc,
                .free_func = (void *)free,
            },
    };
    if (!wasm_runtime_full_init(&init) ||
        !wasm_runtime_register_natives("env", natives, sizeof(natives) / sizeof(natives[0]))) {
        core_fail("WAMR", "did not start");
    }
    uint32_t size = wasm_end - wasm_start;
    uint8_t *code = heap_caps_malloc(size, MALLOC_CAP_SPIRAM); // WAMR writes to it, and keeps it
    if (code == NULL) {
        core_fail("the module", "no memory");
    }
    memcpy(code, wasm_start, size);
    char err[128];
    wasm_module_t mod = wasm_runtime_load(code, size, err, sizeof(err));
    if (mod == NULL) {
        core_fail("loading the module", err);
    }
    inst = wasm_runtime_instantiate(mod, STACK, 0, err, sizeof(err));
    if (inst == NULL) {
        core_fail("starting the module", err);
    }
    env = wasm_runtime_create_exec_env(inst, STACK);
    if (env == NULL) {
        core_fail("starting the module", "no memory for its stack");
    }

    uint32_t argv[1] = {0};
    call(find("_initialize"), 0, argv);
    buf_app = call(find("buf_ptr"), 0, argv);
    buf_size = call(find("buf_size"), 0, argv);
    fn.open = find("open");
    fn.start = find("start");
    fn.now = find("now");
    fn.set_inputs = find("set_inputs");
    fn.message = find("message");
    fn.tick = find("tick");
    fn.resend = find("resend");
    fn.heartbeat = find("heartbeat");
    fn.health = find("health");
    fn.ready = find("ready");
    fn.bus = find("bus");
    fn.readers = find("readers");
    fn.apply = find("apply");
    fn.remove = find("remove");
    fn.synced = find("synced");
    fn.note = find("note");
    fn.gc = find("gc");
    fn.compact = find("compact");
    fn.compact_step = find("compact_step");

    int keys = call(fn.open, 0, argv);
    ESP_LOGI(TAG, "open in %lld ms: %d keys in a %" PRId32 " KB log; internal free %u KB, PSRAM free %u KB",
             (esp_timer_get_time() - t) / 1000, keys, store_size(0) / 1024,
             (unsigned)(heap_caps_get_free_size(MALLOC_CAP_INTERNAL) / 1024),
             (unsigned)(heap_caps_get_free_size(MALLOC_CAP_SPIRAM) / 1024));
    return keys;
}

void core_start(const char *code, const char *location, const char *app)
{
    char both[128];
    int n = snprintf(both, sizeof(both), "%s%s", code, location);
    if (n >= (int)sizeof(both) || !copy_in(both, n, app, strlen(app))) {
        core_fail("the settings", "too long");
    }
    uint32_t argv[3] = {strlen(code), strlen(location), strlen(app)};
    call(fn.start, 3, argv);
}

void core_now(int64_t unix_ms, int64_t since_ms)
{
    uint32_t argv[4]; // a 64-bit argument takes two
    memcpy(&argv[0], &unix_ms, 8);
    memcpy(&argv[2], &since_ms, 8);
    call(fn.now, 4, argv);
}

void core_set_inputs(uint8_t inputs)
{
    uint32_t argv[1] = {inputs};
    call(fn.set_inputs, 1, argv);
}

void core_message(const char *subject, size_t subject_len, const char *data, size_t data_len)
{
    if (copy_in(subject, subject_len, data, data_len)) {
        uint32_t argv[2] = {subject_len, data_len};
        call(fn.message, 2, argv);
    }
}

static int32_t call0(wasm_function_inst_t f)
{
    uint32_t argv[1] = {0};
    return call(f, 0, argv);
}

void core_tick(void) { call0(fn.tick); }
void core_resend(void) { call0(fn.resend); }

void core_heartbeat(const char *version)
{
    if (copy_in(version, strlen(version), "", 0)) {
        uint32_t argv[1] = {strlen(version)};
        call(fn.heartbeat, 1, argv);
    }
}

bool core_ready(void) { return call0(fn.ready) != 0; }

int core_bus(const uint8_t *data, size_t len)
{
    if (!copy_in((const char *)data, len, "", 0)) {
        return 1000;
    }
    uint32_t argv[1] = {len};
    return call(fn.bus, 1, argv);
}

int core_readers(int *online)
{
    int32_t n = call0(fn.readers);
    *online = n >> 8;
    return n & 0xff;
}

void core_health(bool connected, uint32_t reconnects, const char *url, const char *version)
{
    if (copy_in(url, strlen(url), version, strlen(version))) {
        const uint32_t ram = MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT;
        uint32_t argv[8] = {connected,
                            reconnects,
                            strlen(url),
                            strlen(version),
                            heap_caps_get_free_size(ram),
                            heap_caps_get_minimum_free_size(ram),
                            heap_caps_get_free_size(MALLOC_CAP_SPIRAM),
                            esp_reset_reason()};
        call(fn.health, 8, argv);
    }
}
void core_gc(void) { call0(fn.gc); }

bool core_put(const char *key, size_t key_len, const char *value, size_t value_len)
{
    if (!copy_in(key, key_len, value, value_len)) {
        return false;
    }
    uint32_t argv[2] = {key_len, value_len};
    int32_t r = call(fn.apply, 2, argv);
    if (r < 0) {
        ESP_LOGE(TAG, "%s: a record under %.*s", r == -2 ? "the store failed" : "refused", (int)key_len, key);
    }
    return r != -2;
}

bool core_remove(const char *key, size_t key_len)
{
    if (!copy_in(key, key_len, "", 0)) {
        return false;
    }
    uint32_t argv[1] = {key_len};
    int32_t r = call(fn.remove, 1, argv);
    if (r < 0) {
        ESP_LOGE(TAG, "a delete failed: %" PRId32, r);
    }
    return r != -2;
}

bool core_synced(int64_t unix, const char *note)
{
    if (!copy_in(note, strlen(note), "", 0)) {
        return false;
    }
    uint32_t argv[3];
    memcpy(argv, &unix, 8);
    argv[2] = strlen(note);
    return call(fn.synced, 3, argv) >= 0;
}

void core_note(char *note, size_t size)
{
    size_t n = call0(fn.note);
    n = n < size ? n : size - 1;
    memcpy(note, wasm_runtime_addr_app_to_native(inst, buf_app), n);
    note[n] = 0;
}

bool core_compact(void)
{
    static bool running;
    uint32_t argv[1] = {running ? COMPACT_RECORDS : 0}; // how many; or, to start, no force
    int32_t r = call(running ? fn.compact_step : fn.compact, 1, argv);
    if (r < 0) {
        ESP_LOGE(TAG, "a compaction failed; the old log stands");
    } else if (running && r == 1) {
        ESP_LOGI(TAG, "compacted: the log is %" PRId32 " KB", store_size(0) / 1024);
    }
    running = running ? r == 0 : r == 1;
    return running;
}
