#include "control.h"

#include <pthread.h>
#include <stdatomic.h>
#include <string.h>
#include <sys/time.h>

#include "bench.h"
#include "clock.h"
#include "core.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "nvs.h"
#include "outbox.h"
#include "store.h"

static const char *TAG = "control";

#define TICK_MS 1000
#define QUIET_MS 5000   // no event for this long is a quiet moment
#define GC_AFTER 100    // events; fewer leave too little garbage to be worth it

static QueueHandle_t queue; // of uint8_t: the inputs, each time they change
static _Atomic(const char *) state = "STARTING";
static char code[33]; // stays empty in the bench build

const char *control_state(void) { return state; }
const char *control_code(void) { return code; }

void control_inputs(uint8_t inputs)
{
    if (xQueueSend(queue, &inputs, 0) != pdTRUE) {
        ESP_LOGE(TAG, "too busy: an input change is lost");
    }
}

// Until there is a network, nothing goes out.
void outbox_publish(const char *subject, int subject_len, const char *data, int data_len)
{
    ESP_LOGI(TAG, "not sent, no NATS yet: %.*s", subject_len, subject);
}

bool outbox_status(const char *key, int key_len, const char *value, int value_len)
{
    return BENCH_ONLINE; // so false, but for the bench
}

static int64_t uptime_ms(void) { return esp_timer_get_time() / 1000; }

static void set_now(void)
{
    struct timeval tv;
    gettimeofday(&tv, NULL);
    core_now(clock_trusted() ? tv.tv_sec * 1000LL + tv.tv_usec / 1000 : 0, uptime_ms());
}

#ifndef BENCH
// read_identity reads who this board is from NVS, namespace "acc". Without a
// code it drives nothing.
static void read_identity(char *location, size_t location_size, char *app, size_t app_size)
{
    nvs_handle_t h;
    if (nvs_open("acc", NVS_READONLY, &h) != ESP_OK) {
        return;
    }
    size_t n = sizeof(code);
    nvs_get_str(h, "code", code, &n);
    n = location_size;
    nvs_get_str(h, "location", location, &n);
    n = app_size;
    nvs_get_str(h, "app", app, &n);
    nvs_close(h);
}
#endif

static void *control(void *arg)
{
    if (!store_open() || core_open() < 0) {
        ESP_LOGE(TAG, "the store cannot be read: no door is driven");
        state = "STORE FAULT";
        return NULL;
    }
    uint8_t inputs;
    xQueueReceive(queue, &inputs, portMAX_DELAY); // the first: how things are now

#ifdef BENCH
    bench_run(); // returns when told to go on as normal, with the controller started
#else
    char location[33] = "", app[17] = "";
    read_identity(location, sizeof(location), app, sizeof(app));
    bool policy = core_start(code, location, app);
    state = code[0] == 0 ? "NOT SET UP" : policy ? "POLICY OK" : "NO POLICY YET";
#endif
    while (xQueueReceive(queue, &inputs, 0) == pdTRUE) {
    }
    set_now();
    core_set_inputs(inputs);
    core_tick();
    ESP_LOGI(TAG, "running as \"%s\": %s", code, state);

    int64_t next = uptime_ms() + TICK_MS, last_event = uptime_ms();
    int events = 0; // since the last collection
    bool compacting = false;
    for (;;) {
        int64_t wait = compacting ? 10 : next - uptime_ms();
        bool got = xQueueReceive(queue, &inputs, pdMS_TO_TICKS(wait > 0 ? wait : 0)) == pdTRUE;
        set_now();
        if (got) {
            core_set_inputs(inputs);
            events++;
            last_event = uptime_ms();
        }
#ifdef BENCH
        if (bench_poll()) {
            events++;
            last_event = uptime_ms();
        }
#endif
        if (uptime_ms() >= next) {
            next += TICK_MS;
            core_tick();
            store_sync();
        }
        // In a quiet moment, tidy up, so that it does not have to happen while
        // somebody waits at a door.
        if (uptime_ms() - last_event >= QUIET_MS) {
            if (events >= GC_AFTER) {
                core_gc();
                events = 0;
            } else {
                compacting = core_compact();
            }
        } else {
            compacting = false; // it stands still, and goes on in the next quiet moment
        }
    }
}

void control_start(void)
{
    queue = xQueueCreate(32, sizeof(uint8_t));
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, 32 * 1024);
    pthread_t thread; // WAMR needs a pthread
    if (queue == NULL || pthread_create(&thread, &attr, control, NULL) != 0) {
        ESP_LOGE(TAG, "no memory for the control thread");
        abort();
    }
}
