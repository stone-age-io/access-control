// WAMR spike: run the access-control core, compiled to WASM by TinyGo, on an
// ESP32-S3, with its records in a log file in LittleFS in internal flash.
//
// It does what spike/wamr/run does under wazero, the same way:
//   1. boot on an empty log;
//   2. every "put" line of fixture.txt (a full sync);
//   3. every "put" again, as a reconnect re-delivers every key: the log
//      should find every record unchanged and grow by nothing;
//   4. every "check" line, comparing the reason, then every "event" line
//      from a fresh start (doors, commands, aux points, OSDP), comparing the result;
//   5. every "put" again with a space added: the same meaning in different
//      bytes, so every record is rewritten and the old copies are dead;
//   6. a compaction, which drops them; then every check;
//   7. a power cut mid-write (a few bytes of a record land, the rest do not),
//      then a reboot: a new instance reads the log back and cuts the torn tail;
//   8. every check again, against the rebuilt index.
// core.wasm and fixture.txt are embedded in the app image.
//
// The host and the module share one buffer inside the module's linear memory.
// The host copies the input in and calls an export with the lengths. The
// module owns the log's format and index; the host only provides two files,
// through five imports.

#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <pthread.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "esp_heap_caps.h"
#include "esp_littlefs.h"
#include "esp_log.h"
#include "esp_memory_utils.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "wasm_export.h"

static const char *TAG = "spike";

#ifndef SPIKE_KEEP
#define SPIKE_KEEP 0
#endif

// How many checks to skip for each one run. A kept store is for timing boots,
// so it samples; the full run does every one.
#define CHECK_EVERY (SPIKE_KEEP ? 20 : 1)

extern const uint8_t wasm_start[] asm("_binary_core_wasm_start");
extern const uint8_t wasm_end[] asm("_binary_core_wasm_end");
extern const uint8_t fixture_start[] asm("_binary_fixture_txt_start");
extern const uint8_t fixture_end[] asm("_binary_fixture_txt_end");

static void log_heap(const char *when)
{
    ESP_LOGI(TAG, "%s: internal free %u KB (lowest %u KB), PSRAM free %u KB", when,
             (unsigned)(heap_caps_get_free_size(MALLOC_CAP_INTERNAL) / 1024),
             (unsigned)(heap_caps_get_minimum_free_size(MALLOC_CAP_INTERNAL) / 1024),
             (unsigned)(heap_caps_get_free_size(MALLOC_CAP_SPIRAM) / 1024));
}

// ---- The files -------------------------------------------------------------
//
// The module asks for two files by number: 0 is the log, 1 is where a
// compaction writes the new log before file_replace renames it over the old.

#define STORE_LABEL "store"

static struct {
    const char *path;
    int fd;
    int32_t len; // the file's length, kept here as the module appends
} files[2] = {
    {"/store/log", -1, 0},
    {"/store/log.next", -1, 0},
};

// file_open opens file id for appending and reading, emptying it if empty is set.
static bool file_open(int id, bool empty)
{
    int flags = O_RDWR | O_CREAT | O_APPEND | (empty ? O_TRUNC : 0);
    files[id].fd = open(files[id].path, flags, 0644);
    if (files[id].fd < 0) {
        ESP_LOGE(TAG, "open %s: errno %d", files[id].path, errno);
        return false;
    }
    off_t end = lseek(files[id].fd, 0, SEEK_END);
    if (end < 0) {
        ESP_LOGE(TAG, "lseek %s: errno %d", files[id].path, errno);
        return false;
    }
    files[id].len = (int32_t)end;
    return true;
}

// files_open opens both files, as at boot. A compaction cut short by a power
// cut leaves file 1 half written; it is never read, so it is just emptied.
static bool files_open(void)
{
    return file_open(0, false) && file_open(1, true);
}

static void files_close(void)
{
    for (int id = 0; id < 2; id++) {
        close(files[id].fd);
        files[id].fd = -1;
    }
}

// file_sync makes a file's appends so far survive a power cut. The module
// cuts off anything after the last whole record, so between syncs a power cut
// costs only the records since the last one, which the next sync re-delivers.
static bool file_sync(int id)
{
    int64_t t = esp_timer_get_time();
    if (fsync(files[id].fd) != 0) {
        ESP_LOGE(TAG, "fsync %s: errno %d", files[id].path, errno);
        return false;
    }
    ESP_LOGI(TAG, "fsync %s: %lld ms", files[id].path, (esp_timer_get_time() - t) / 1000);
    return true;
}

// store_open formats the partition, so every run measures a sync from empty
// (unless SPIKE_KEEP), mounts it, and opens the files.
static bool store_open(void)
{
    int64_t t = esp_timer_get_time();
    esp_err_t err = SPIKE_KEEP ? ESP_OK : esp_littlefs_format(STORE_LABEL);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "format: %s", esp_err_to_name(err));
        return false;
    }
    esp_vfs_littlefs_conf_t conf = {
        .base_path = "/store",
        .partition_label = STORE_LABEL,
    };
    err = esp_vfs_littlefs_register(&conf);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "mount: %s", esp_err_to_name(err));
        return false;
    }
    if (!files_open()) {
        return false;
    }
    ESP_LOGI(TAG, "store %s in %lld ms", SPIKE_KEEP ? "mounted" : "formatted and mounted",
             (esp_timer_get_time() - t) / 1000);
    return true;
}

static void log_store(void)
{
    size_t total = 0, used = 0;
    if (esp_littlefs_info(STORE_LABEL, &total, &used) == ESP_OK) {
        ESP_LOGI(TAG, "flash: %u KB used of %u KB, for a %" PRId32 " KB log", (unsigned)(used / 1024),
                 (unsigned)(total / 1024), files[0].len / 1024);
    }
}

// The module's five imports. WAMR checks that each buffer lies inside linear
// memory ("*~" in a signature: a pointer, then its length).

static int32_t imp_file_size(wasm_exec_env_t e, int32_t id)
{
    (void)e;
    return id == 0 || id == 1 ? files[id].len : -1;
}

// What file_read has cost since boot() last cleared it.
static int reads;
static int64_t read_us;

static int32_t imp_file_read(wasm_exec_env_t e, int32_t id, int32_t off, uint8_t *dst, int32_t n)
{
    (void)e;
    if (id != 0 && id != 1) {
        return -1;
    }
    if (off < 0 || off >= files[id].len) {
        return 0;
    }
    int64_t t = esp_timer_get_time();
    ssize_t got = pread(files[id].fd, dst, n, off);
    read_us += esp_timer_get_time() - t;
    reads++;
    return got < 0 ? -1 : (int32_t)got;
}

static int32_t imp_file_append(wasm_exec_env_t e, int32_t id, const uint8_t *src, int32_t n)
{
    (void)e;
    if ((id != 0 && id != 1) || write(files[id].fd, src, n) != n) {
        return -1;
    }
    files[id].len += n;
    return 0;
}

static int32_t imp_file_truncate(wasm_exec_env_t e, int32_t id, int32_t size)
{
    (void)e;
    if ((id != 0 && id != 1) || size < 0 || size > files[id].len || ftruncate(files[id].fd, size) != 0) {
        return -1;
    }
    files[id].len = size;
    return 0;
}

// imp_file_replace makes file 1 the log. LittleFS renames atomically, so a
// power cut leaves the old log or the new one, whole.
static int32_t imp_file_replace(wasm_exec_env_t e)
{
    (void)e;
    if (!file_sync(1)) {
        return -1;
    }
    files_close();
    int64_t t = esp_timer_get_time();
    int renamed = rename(files[1].path, files[0].path);
    if (renamed != 0) {
        ESP_LOGE(TAG, "rename: errno %d", errno);
    } else {
        ESP_LOGI(TAG, "rename: %lld ms", (esp_timer_get_time() - t) / 1000);
    }
    // Reopen whichever log there now is: the module rebuilds its index from it.
    return (files_open() && renamed == 0) ? 0 : -1;
}

static NativeSymbol natives[] = {
    {"file_size", (void *)imp_file_size, "(i)i", NULL},
    {"file_read", (void *)imp_file_read, "(ii*~)i", NULL},
    {"file_append", (void *)imp_file_append, "(i*~)i", NULL},
    {"file_truncate", (void *)imp_file_truncate, "(ii)i", NULL},
    {"file_replace", (void *)imp_file_replace, "()i", NULL},
};

// ---- The module ------------------------------------------------------------

static wasm_module_t mod;
static wasm_module_inst_t inst;
static wasm_exec_env_t env;
static wasm_function_inst_t fn_apply, fn_decide, fn_heap_bytes, fn_log_dead, fn_compact, fn_compact_step, fn_event, fn_events_reset;
static uint32_t buf_app; // the shared buffer, as an address in linear memory
static uint32_t buf_size;

// call runs an export. argv carries the arguments in and the result out, in
// argv[0]. On a trap it logs the exception and returns false.
static bool call(wasm_function_inst_t fn, uint32_t argc, uint32_t *argv)
{
    if (!wasm_runtime_call_wasm(env, fn, argc, argv)) {
        ESP_LOGE(TAG, "trap: %s", wasm_runtime_get_exception(inst));
        return false;
    }
    return true;
}

// buf returns the shared buffer's native address. Ask every time: a
// memory.grow can move linear memory, and the old pointer with it.
static uint8_t *buf(void)
{
    return wasm_runtime_addr_app_to_native(inst, buf_app);
}

// copy_in copies a and b back to back into the shared buffer.
static bool copy_in(const char *a, size_t alen, const char *b, size_t blen)
{
    if (alen + blen > buf_size) {
        ESP_LOGE(TAG, "record too big for the buffer: %u bytes", (unsigned)(alen + blen));
        return false;
    }
    uint8_t *p = buf();
    memcpy(p, a, alen);
    memcpy(p + alen, b, blen);
    return true;
}

static void *psram_malloc(unsigned int size)
{
    return heap_caps_malloc(size, MALLOC_CAP_SPIRAM);
}

static void *psram_realloc(void *p, unsigned int size)
{
    return heap_caps_realloc(p, size, MALLOC_CAP_SPIRAM);
}

// load starts the runtime and loads the module, once.
static bool load(void)
{
    RuntimeInitArgs init;
    memset(&init, 0, sizeof(init));
    // Everything WAMR allocates goes in PSRAM. Loading the module makes
    // thousands of small allocations, and plain malloc puts those in internal
    // RAM until none is left for the network stack.
    init.mem_alloc_type = Alloc_With_Allocator;
    init.mem_alloc_option.allocator.malloc_func = (void *)psram_malloc;
    init.mem_alloc_option.allocator.realloc_func = (void *)psram_realloc;
    init.mem_alloc_option.allocator.free_func = (void *)free;
    if (!wasm_runtime_full_init(&init)) {
        ESP_LOGE(TAG, "wasm_runtime_full_init failed");
        return false;
    }
    if (!wasm_runtime_register_natives("env", natives, sizeof(natives) / sizeof(natives[0]))) {
        ESP_LOGE(TAG, "register_natives failed");
        return false;
    }

    // WAMR may write to the module buffer, and the embedded copy is in flash.
    uint32_t size = wasm_end - wasm_start;
    uint8_t *code = malloc(size);
    if (code == NULL) {
        ESP_LOGE(TAG, "no memory for a %" PRIu32 " byte module", size);
        return false;
    }
    memcpy(code, wasm_start, size);

    char err[128];
    int64_t t = esp_timer_get_time();
    mod = wasm_runtime_load(code, size, err, sizeof(err));
    if (mod == NULL) {
        ESP_LOGE(TAG, "load: %s", err);
        return false;
    }
    ESP_LOGI(TAG, "module: %" PRIu32 " KB, loaded in %lld ms", size / 1024,
             (esp_timer_get_time() - t) / 1000);
    log_heap("loaded");
    return true;
}

// boot starts an instance of the module and has it open the log.
static bool boot(const char *name)
{
    char err[128];
    inst = wasm_runtime_instantiate(mod, 64 * 1024, 0, err, sizeof(err));
    if (inst == NULL) {
        ESP_LOGE(TAG, "instantiate: %s", err);
        return false;
    }
    env = wasm_runtime_create_exec_env(inst, 64 * 1024);
    if (env == NULL) {
        ESP_LOGE(TAG, "create_exec_env failed");
        return false;
    }

    // A reactor module wants _initialize before anything else.
    wasm_function_inst_t fn_init = wasm_runtime_lookup_function(inst, "_initialize");
    uint32_t argv[4] = {0};
    if (fn_init != NULL && !call(fn_init, 0, argv)) {
        return false;
    }

    wasm_function_inst_t fn_buf_ptr = wasm_runtime_lookup_function(inst, "buf_ptr");
    wasm_function_inst_t fn_buf_size = wasm_runtime_lookup_function(inst, "buf_size");
    wasm_function_inst_t fn_open = wasm_runtime_lookup_function(inst, "open");
    fn_apply = wasm_runtime_lookup_function(inst, "apply");
    fn_decide = wasm_runtime_lookup_function(inst, "decide");
    fn_heap_bytes = wasm_runtime_lookup_function(inst, "heap_bytes");
    fn_log_dead = wasm_runtime_lookup_function(inst, "log_dead");
    fn_compact = wasm_runtime_lookup_function(inst, "compact");
    fn_compact_step = wasm_runtime_lookup_function(inst, "compact_step");
    fn_event = wasm_runtime_lookup_function(inst, "event");
    fn_events_reset = wasm_runtime_lookup_function(inst, "events_reset");
    if (!fn_buf_ptr || !fn_buf_size || !fn_open || !fn_apply || !fn_decide || !fn_heap_bytes || !fn_log_dead || !fn_compact || !fn_compact_step
        || !fn_event || !fn_events_reset) {
        ESP_LOGE(TAG, "the module is missing an export");
        return false;
    }
    if (!call(fn_buf_ptr, 0, argv)) {
        return false;
    }
    buf_app = argv[0];
    if (!call(fn_buf_size, 0, argv)) {
        return false;
    }
    buf_size = argv[0];

    int32_t before = files[0].len;
    reads = 0;
    read_us = 0;
    int64_t t = esp_timer_get_time();
    if (!call(fn_open, 0, argv) || (int32_t)argv[0] < 0) {
        ESP_LOGE(TAG, "open: the log cannot be read");
        return false;
    }
    ESP_LOGI(TAG, "%s boot: opened a %" PRId32 " KB log in %lld ms: %" PRId32 " keys, cut %" PRId32
                  " bytes of torn tail",
             name, before / 1024, (esp_timer_get_time() - t) / 1000, (int32_t)argv[0], before - files[0].len);
    ESP_LOGI(TAG, "%s boot: %d file reads took %lld ms of that", name, reads, read_us / 1000);
    return true;
}

// reboot drops the instance and starts a fresh one, as a power cycle would.
static bool reboot(void)
{
    wasm_runtime_destroy_exec_env(env);
    wasm_runtime_deinstantiate(inst);
    files_close();
    return files_open() && boot("reboot");
}

// ---- The fixture -----------------------------------------------------------

// field returns the next tab-delimited field of a line and moves *p past it.
static const char *field(const char **p, const char *eol, size_t *len)
{
    const char *start = *p;
    const char *q = start;
    while (q < eol && *q != '\t') {
        q++;
    }
    *len = q - start;
    *p = q < eol ? q + 1 : q;
    return start;
}

// next_line returns the line at *p, sets *eol to its end, and moves *p past it.
static const char *next_line(const char **p, const char **eol)
{
    const char *end = (const char *)fixture_end;
    const char *line = *p;
    const char *e = memchr(line, '\n', end - line);
    *eol = e ? e : end;
    *p = e ? e + 1 : end;
    return line;
}

// yield_sometimes lets the idle task run about once a second, so the watchdog
// stays fed however slow a call is, at a cost of 1% of the time measured.
static void yield_sometimes(void)
{
    static int64_t last;
    if (esp_timer_get_time() - last > 1000000) {
        vTaskDelay(1);
        last = esp_timer_get_time();
    }
}

// put_pass runs every put line once, then syncs the log. With add_space, it
// adds a space to each value: the same meaning in different bytes.
static bool put_pass(const char *pass, bool add_space)
{
    const char *p = (const char *)fixture_start;
    const char *end = (const char *)fixture_end;
    int n = 0, written = 0, unchanged = 0, removed = 0, refused = 0, failed = 0;
    int32_t before = files[0].len;
    int64_t t = esp_timer_get_time(), progress = t;

    while (p < end) {
        const char *eol;
        const char *q = next_line(&p, &eol);
        size_t kind_len, klen, vlen;
        const char *kind = field(&q, eol, &kind_len);
        if (kind_len != 3 || memcmp(kind, "put", 3) != 0) {
            continue;
        }
        const char *key = field(&q, eol, &klen);
        const char *val = field(&q, eol, &vlen);
        if (!copy_in(key, klen, val, vlen)) {
            return false;
        }
        if (add_space) {
            if (klen + vlen + 1 > buf_size) {
                return false;
            }
            buf()[klen + vlen] = ' ';
            vlen++;
        }
        uint32_t argv[2] = {klen, vlen};
        if (!call(fn_apply, 2, argv)) {
            return false;
        }
        switch ((int32_t)argv[0]) {
        case 1: written++; break;
        case 2: unchanged++; break;
        case 3: removed++; break;
        case -1:
            refused++;
            ESP_LOGW(TAG, "refused: %.*s", (int)klen, key);
            break;
        default:
            failed++;
            ESP_LOGE(TAG, "log write failed: %.*s", (int)klen, key);
            break;
        }
        n++;
        yield_sometimes();
        if (esp_timer_get_time() - progress > 10000000) {
            progress = esp_timer_get_time();
            ESP_LOGI(TAG, "%s: %d puts", pass, n);
        }
    }
    file_sync(0);

    int64_t us = esp_timer_get_time() - t;
    ESP_LOGI(TAG,
             "%s: %d puts in %lld ms, %lld us each; %d written, %d unchanged, %d removed, %d refused, "
             "%d failed; the log grew %" PRId32 " KB",
             pass, n, us / 1000, n ? us / n : 0, written, unchanged, removed, refused, failed,
             (files[0].len - before) / 1024);
    return refused == 0 && failed == 0;
}

// event_pass plays every event line, in order, from a fresh start, and
// compares each result. An event line is "event", the event's fields, then
// the result native Go gave: the event is everything up to the last tab.
static bool event_pass(void)
{
    const char *p = (const char *)fixture_start;
    const char *end = (const char *)fixture_end;
    int n = 0, mismatched = 0;
    int64_t us = 0, worst = 0;
    uint32_t argv[1] = {0};

    if (!call(fn_events_reset, 0, argv)) {
        return false;
    }
    while (p < end) {
        const char *eol;
        const char *q = next_line(&p, &eol);
        size_t kind_len;
        const char *kind = field(&q, eol, &kind_len);
        if (kind_len != 5 || memcmp(kind, "event", 5) != 0) {
            continue;
        }
        const char *last = eol;
        while (last > q && last[-1] != '\t') {
            last--;
        }
        if (last == q) {
            ESP_LOGE(TAG, "event line with no result: %.*s", (int)(eol - kind), kind);
            return false;
        }
        const char *event = q, *want = last;
        size_t elen = (last - 1) - q, wlen = eol - last;

        if (!copy_in(event, elen, "", 0)) {
            return false;
        }
        argv[0] = elen;
        int64_t t = esp_timer_get_time();
        if (!call(fn_event, 1, argv)) {
            return false;
        }
        int64_t d = esp_timer_get_time() - t;
        us += d;
        if (d > worst) {
            worst = d;
        }
        uint32_t got = argv[0];
        if (got != wlen || memcmp(buf(), want, got) != 0) {
            mismatched++;
            ESP_LOGE(TAG, "MISMATCH event %.*s: got %.*s, want %.*s", (int)elen, event, (int)got,
                     (const char *)buf(), (int)wlen, want);
        }
        n++;
        yield_sometimes();
    }

    ESP_LOGI(TAG, "events: %d (%d mismatched), %lld us each, worst %lld us", n, mismatched,
             n ? us / n : 0, worst);
    return mismatched == 0 && n > 0;
}

// next_check finds the next check line at or after *p, moves *p past it, and
// sets *fields and *eol to what follows "check". False at the fixture's end.
static bool next_check(const char **p, const char **fields, const char **eol)
{
    while (*p < (const char *)fixture_end) {
        const char *q = next_line(p, eol);
        size_t len;
        const char *kind = field(&q, *eol, &len);
        if (len == 5 && memcmp(kind, "check", 5) == 0) {
            *fields = q;
            return true;
        }
    }
    return false;
}

// check_line decides one check line's tap, and compares the reason. *us is
// how long the decide took.
static bool check_line(const char *q, const char *eol, int64_t *us)
{
    size_t clen, plen, ulen, wlen;
    const char *cred = field(&q, eol, &clen);
    const char *portal = field(&q, eol, &plen);
    const char *u = field(&q, eol, &ulen);
    const char *want = field(&q, eol, &wlen);
    char num[24];
    snprintf(num, sizeof(num), "%.*s", (int)ulen, u);
    int64_t at = strtoll(num, NULL, 10);

    if (!copy_in(cred, clen, portal, plen)) {
        return false;
    }
    uint32_t argv[4] = {clen, plen};
    memcpy(&argv[2], &at, sizeof(at)); // an i64 takes two cells
    int64_t t = esp_timer_get_time();
    if (!call(fn_decide, 4, argv)) {
        return false;
    }
    *us = esp_timer_get_time() - t;
    uint32_t got = argv[0];
    if (got != wlen || memcmp(buf(), want, got) != 0) {
        ESP_LOGE(TAG, "MISMATCH %.*s at %.*s: got %.*s, want %.*s", (int)clen, cred, (int)plen, portal,
                 (int)got, (const char *)buf(), (int)wlen, want);
        return false;
    }
    return true;
}

// check_pass runs every check line, then plays the event lines.
static bool check_pass(void)
{
    const char *p = (const char *)fixture_start, *q, *eol;
    int n = 0, mismatched = 0, seen = 0;
    int64_t us = 0, worst = 0;

    while (next_check(&p, &q, &eol)) {
        if (seen++ % CHECK_EVERY != 0) {
            continue;
        }
        int64_t d = 0;
        if (!check_line(q, eol, &d)) {
            mismatched++;
        }
        us += d;
        if (d > worst) {
            worst = d;
        }
        n++;
        yield_sometimes();
    }

    ESP_LOGI(TAG, "checks: %d (%d mismatched), %lld us each, worst %lld us", n, mismatched,
             n ? us / n : 0, worst);
    return event_pass() && mismatched == 0 && n > 0;
}

// How many records each step of a compaction covers. A tap can wait for one
// step, so keep it small.
#define COMPACT_RECORDS 16

// compact has the module compact the log, if it judges it worth it, or always
// with force. It runs a check between steps, as a tap would come.
static bool compact(bool force)
{
    const char *p = (const char *)fixture_start, *q, *eol;
    int32_t before = files[0].len;
    int steps = 0, slow = 0, mismatched = 0;
    int64_t worst = 0, step_us = 0;

    uint32_t argv[1] = {force};
    int64_t t = esp_timer_get_time();
    if (!call(fn_compact, 1, argv)) {
        return false;
    }
    ESP_LOGI(TAG, "compact: start returned %" PRId32 " in %lld ms", (int32_t)argv[0],
             (esp_timer_get_time() - t) / 1000);
    if ((int32_t)argv[0] != 1) {
        return false;
    }

    int32_t done = 0;
    while (done == 0) {
        argv[0] = COMPACT_RECORDS;
        int64_t s = esp_timer_get_time();
        if (!call(fn_compact_step, 1, argv)) {
            return false;
        }
        s = esp_timer_get_time() - s;
        done = (int32_t)argv[0];
        steps++;
        step_us += s;
        if (s > worst) {
            worst = s;
        }
        if (s > 200000) {
            slow++;
        }
        if (!next_check(&p, &q, &eol)) {
            p = (const char *)fixture_start; // start over from the first
            next_check(&p, &q, &eol);
        }
        int64_t d;
        if (!check_line(q, eol, &d)) {
            mismatched++;
        }
        yield_sometimes();
    }
    ESP_LOGI(TAG, "compact: %s in %lld ms; the log went from %" PRId32 " KB to %" PRId32 " KB",
             done == 1 ? "done" : "FAILED", (esp_timer_get_time() - t) / 1000, before / 1024,
             files[0].len / 1024);
    ESP_LOGI(TAG, "compact: %d steps, %lld ms each, worst %lld ms, %d over 200 ms; a check after each (%d mismatched)",
             steps, step_us / steps / 1000, worst / 1000, slow, mismatched);
    return done == 1 && mismatched == 0;
}

static void report(void)
{
    uint32_t argv[1] = {0};
    log_store();
    if (call(fn_log_dead, 0, argv)) {
        ESP_LOGI(TAG, "log: %" PRIu32 " KB of it dead", argv[0] / 1024);
    }
    wasm_memory_inst_t mem = wasm_runtime_get_default_memory(inst);
    uint64_t mem_bytes = wasm_memory_get_cur_page_count(mem) * wasm_memory_get_bytes_per_page(mem);
    ESP_LOGI(TAG, "linear memory: %" PRIu32 " KB, in %s", (uint32_t)(mem_bytes / 1024),
             esp_ptr_external_ram(buf()) ? "PSRAM" : "internal RAM");
    int64_t t = esp_timer_get_time();
    if (call(fn_heap_bytes, 0, argv)) {
        ESP_LOGI(TAG, "heap in use after a GC: %" PRIu32 " KB; the GC took %lld ms", argv[0] / 1024,
                 (esp_timer_get_time() - t) / 1000);
    }
    log_heap("now");
}

static void run(void)
{
    log_heap("before");
    if (!store_open() || !load() || !boot("first")) {
        ESP_LOGE(TAG, "FAIL");
        return;
    }

#if SPIKE_KEEP
    bool kept = check_pass();
    kept = compact(true) && kept;
    kept = check_pass() && kept;
    kept = reboot() && check_pass() && kept;
    report();
    ESP_LOGI(TAG, "%s", kept ? "PASS" : "FAIL");
    return;
#endif

    bool ok = put_pass("sync   ", false);
    ok = put_pass("resync ", false) && ok;
    ok = check_pass() && ok;
    report();
    ok = put_pass("rewrite", true) && ok;
    report();
    ok = compact(false) && ok;
    ok = check_pass() && ok;
    report();

    // A power cut, five bytes into a record.
    static const uint8_t torn[] = {0x5a, 0x17, 0x00, 0x09, 0x00};
    if (write(files[0].fd, torn, sizeof(torn)) == sizeof(torn)) {
        files[0].len += sizeof(torn);
    }
    file_sync(0);
    if (!reboot()) {
        ESP_LOGE(TAG, "FAIL");
        return;
    }
    ok = check_pass() && ok;
    report();
    ESP_LOGI(TAG, "%s", ok ? "PASS" : "FAIL");
}

static void *run_thread(void *arg)
{
    (void)arg;
    run();
    return NULL;
}

// WAMR asks for pthread_self(), which on ESP-IDF asserts on any task that
// pthread_create did not start, the main task included. So the run gets a
// pthread, with a stack big enough for the interpreter.
void app_main(void)
{
    pthread_attr_t attr;
    pthread_t thread;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, 32 * 1024);
    int err = pthread_create(&thread, &attr, run_thread, NULL);
    if (err != 0) {
        ESP_LOGE(TAG, "FAIL");
        ESP_LOGE(TAG, "pthread_create: %d", err);
        return;
    }
    pthread_join(thread, NULL);
}
