#include "control.h"

#include <pthread.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <sys/time.h>
#include <time.h>

#include "bench.h"
#include "clock.h"
#include "core.h"
#include "esp_app_desc.h"
#include "esp_log.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "nats.h"
#include "nvs.h"
#include "store.h"

static const char *TAG = "control";

#define TICK_MS 1000
#define QUIET_MS 5000   // no event for this long is a quiet moment
#define GC_AFTER 100    // events; fewer leave too little garbage to be worth it

#define HEARTBEAT_MS 15000
#define CURRENT_MS (10 * 60 * 1000) // how often to note that the policy is current

// Two queues, so that a flood of policy cannot push out a door that opens.
#define INPUTS 32
#define MESSAGES 16
static QueueHandle_t inputs_queue;   // of uint8_t: the inputs, each time they change
static QueueHandle_t messages_queue; // of nats_event_t *
static QueueSetHandle_t queues;      // both, to wait on
static _Atomic(const char *) state = "STARTING";
static char code[33]; // stays empty in the bench build

const char *control_state(void) { return state; }
const char *control_code(void) { return code; }

void control_inputs(uint8_t inputs)
{
    if (xQueueSend(inputs_queue, &inputs, 0) != pdTRUE) {
        ESP_LOGE(TAG, "too busy: an input change is lost");
    }
}

void control_nats(nats_event_t *event) { xQueueSend(messages_queue, &event, portMAX_DELAY); }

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

static bool current;          // NATS has given us the whole policy, and we are connected
static int64_t next_current;  // when to note it again
static int64_t next_heartbeat;

static void on_nats(const nats_event_t *e)
{
    const char *a = e->data, *b = e->data + e->alen;
    switch (e->kind) {
    case NATS_MESSAGE:
        core_message(a, e->alen, b, e->blen);
        break;
    case NATS_PUT:
        core_put(a, e->alen, b, e->blen);
        break;
    case NATS_DELETE:
        core_remove(a, e->alen);
        break;
    case NATS_SYNCED:
        ESP_LOGI(TAG, "the policy is current");
        current = true;
        next_current = 0;
        core_resend();
        break;
    case NATS_OFFLINE:
        current = false;
        next_heartbeat = 0;
        break;
    case NATS_HEALTH:
        core_health(nats_connected(), nats_reconnects(), nats_url(), esp_app_get_description()->version);
        break;
    case NATS_NEW_BUCKET:
        ESP_LOGW(TAG, "a policy bucket we do not know: emptying the store and restarting");
        store_wipe();
        nats_bucket_is(a, e->alen);
        esp_restart();
    }
}

// on_time does what is due. The times are uptimes.
static void on_time(void)
{
    if (current && uptime_ms() >= next_current) {
        // The store keeps the time, to know after a restart how old its policy is.
        time_t now = clock_trusted() ? time(NULL) : 0;
        core_synced(now);
        next_current = uptime_ms() + (now ? CURRENT_MS : TICK_MS);
    }
    if (nats_connected() && uptime_ms() >= next_heartbeat) {
        core_heartbeat();
        next_heartbeat = uptime_ms() + HEARTBEAT_MS;
    }
    state = code[0] == 0       ? "NOT SET UP"
            : !clock_trusted() ? "WAITING FOR THE TIME"
            : !core_ready()    ? "NO POLICY YET"
            : current          ? "POLICY OK"
                               : "POLICY OK, OFFLINE";
}

static void *control(void *arg)
{
    if (!store_open() || core_open() < 0) {
        ESP_LOGE(TAG, "the store cannot be read: no door is driven");
        state = "STORE FAULT";
        return NULL;
    }
    uint8_t inputs;
    xQueueSelectFromSet(queues, portMAX_DELAY); // nothing but inputs comes before nats_start
    xQueueReceive(inputs_queue, &inputs, 0);    // the first: how things are now

#ifdef BENCH
    bench_run(); // returns when told to go on as normal, with the controller started
#else
    char location[33] = "", app[17] = "";
    read_identity(location, sizeof(location), app, sizeof(app));
    nats_open(code, location);
    core_start(code, location, app);
#endif
    while (xQueueSelectFromSet(queues, 0) != NULL) {
        xQueueReceive(inputs_queue, &inputs, 0);
    }
    set_now();
    core_set_inputs(inputs);
    core_tick();
    on_time();
    ESP_LOGI(TAG, "running as \"%s\": %s", code, state);
    nats_start();

    int64_t next = uptime_ms() + TICK_MS, last_event = uptime_ms();
    int events = 0; // since the last collection
    bool compacting = false;
    for (;;) {
        int64_t wait = compacting ? 10 : next - uptime_ms();
        QueueSetMemberHandle_t from = xQueueSelectFromSet(queues, pdMS_TO_TICKS(wait > 0 ? wait : 0));
        set_now();
        if (from != NULL) {
            nats_event_t *event;
            if (from == inputs_queue) {
                xQueueReceive(inputs_queue, &inputs, 0);
                core_set_inputs(inputs);
            } else {
                xQueueReceive(messages_queue, &event, 0);
                on_nats(event);
                free(event);
            }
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
            on_time();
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
    inputs_queue = xQueueCreate(INPUTS, sizeof(uint8_t));
    messages_queue = xQueueCreate(MESSAGES, sizeof(nats_event_t *));
    queues = xQueueCreateSet(INPUTS + MESSAGES);
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, 32 * 1024);
    pthread_t thread; // WAMR needs a pthread
    if (inputs_queue == NULL || messages_queue == NULL || queues == NULL ||
        xQueueAddToSet(inputs_queue, queues) != pdPASS || xQueueAddToSet(messages_queue, queues) != pdPASS ||
        pthread_create(&thread, &attr, control, NULL) != 0) {
        ESP_LOGE(TAG, "no memory for the control thread");
        abort();
    }
}
