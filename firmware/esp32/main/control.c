#include "control.h"

#include <inttypes.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/time.h>
#include <time.h>

#include "bench.h"
#include "clock.h"
#include "core.h"
#include "driver/uart.h"
#include "esp_app_desc.h"
#include "esp_log.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "nats.h"
#include "nvs.h"
#include "rs485.h"
#include "store.h"

static const char *TAG = "control";

#define TICK_MS 1000
#define QUIET_MS 5000   // no event for this long is a quiet moment
#define GC_AFTER 100    // events; fewer leave too little garbage to be worth it

#define HEARTBEAT_MS 15000
#define CURRENT_MS (10 * 60 * 1000) // how often to note that the policy is current

// Separate queues, so that a flood of policy cannot push out a door that opens.
#define INPUTS 32
#define MESSAGES 16
static QueueHandle_t inputs_queue;   // of uint8_t: the inputs, each time they change
static QueueHandle_t messages_queue; // of nats_event_t *
static QueueHandle_t rs485_queue;    // something came in from a card reader; NULL without a port
static QueueSetHandle_t queues;      // all of them, to wait on
static _Atomic(const char *) state = "STARTING";
static atomic_int readers, readers_online;
static char code[33]; // stays empty in the bench build

const char *control_state(void) { return state; }
const char *control_code(void) { return code; }
int control_readers(int *online)
{
    *online = readers_online;
    return readers;
}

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

// The last policy record that the store has, and whether one before it is missing
// because the store failed. The store keeps the revision, so that after a restart we
// ask only for what came later. It goes with the firmware that wrote it: another
// one may understand records that this one refused, so it reads them all.
static uint64_t revision;
static bool missing;

static void read_revision(void)
{
    char note[64], firmware[17];
    core_note(note, sizeof(note));
    if (sscanf(note, "%" SCNu64 " %16s", &revision, firmware) != 2 ||
        strncmp(firmware, esp_app_get_elf_sha256_str(), 16) != 0) {
        revision = 0;
    }
    ESP_LOGI(TAG, "the store has the policy up to revision %" PRIu64, revision);
}

static void note_current(void)
{
    char note[64] = ""; // with a record missing: read it all after a restart
    if (!missing) {
        snprintf(note, sizeof(note), "%" PRIu64 " %.16s", revision, esp_app_get_elf_sha256_str());
    }
    core_synced(clock_trusted() ? time(NULL) : 0, note);
}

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
        missing |= !core_put(a, e->alen, b, e->blen);
        revision = e->revision;
        break;
    case NATS_DELETE:
        missing |= !core_remove(a, e->alen);
        revision = e->revision;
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
    case NATS_UPDATED:
        ESP_LOGW(TAG, "restarting into the new firmware");
        store_sync();
        esp_restart();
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
        note_current();
        next_current = uptime_ms() + (clock_trusted() ? CURRENT_MS : TICK_MS);
    }
    if (nats_connected() && uptime_ms() >= next_heartbeat) {
        core_heartbeat(esp_app_get_description()->version);
        next_heartbeat = uptime_ms() + HEARTBEAT_MS;
    }
    int online;
    readers = core_readers(&online);
    readers_online = online;
    state = code[0] == 0       ? "NOT SET UP"
            : !clock_trusted() ? "WAITING FOR TIME"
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
    read_revision();
    uint8_t inputs;
    xQueueReceive(inputs_queue, &inputs, portMAX_DELAY); // the first: how things are now

#ifdef BENCH
    bench_run(); // returns when told to go on as normal, with the controller started
#else
    char location[33] = "", app[17] = "";
    read_identity(location, sizeof(location), app, sizeof(app));
    nats_open(code, location);
    core_start(code, location, app);
#endif
    while (xQueueReceive(inputs_queue, &inputs, 0) == pdTRUE) {
    }
    set_now();
    core_set_inputs(inputs);
    core_tick();
    on_time();
    ESP_LOGI(TAG, "running as \"%s\": %s", code, state);
    nats_start(revision);

    int64_t next = uptime_ms() + TICK_MS, last_event = uptime_ms();
    int64_t next_bus = 0; // when to see to the card readers, if nothing comes in from them
    int events = 0; // since the last collection
    bool compacting = false;
    for (;;) {
        int64_t wait = compacting ? 10 : (next < next_bus ? next : next_bus) - uptime_ms();
        // Rounded up to a whole tick, or the last few ms would be a busy loop.
        TickType_t ticks = wait > 0 ? (wait + portTICK_PERIOD_MS - 1) / portTICK_PERIOD_MS : 0;
        QueueSetMemberHandle_t from = xQueueSelectFromSet(queues, ticks);
        set_now();
        bool happened = false; // something that a reader being polled is not
        nats_event_t *event;
        uart_event_t came_in;
        // A queue can be empty: its input was the last one taken before the loop.
        if (from == inputs_queue && xQueueReceive(inputs_queue, &inputs, 0) == pdTRUE) {
            core_set_inputs(inputs);
            happened = true;
        } else if (from == messages_queue && xQueueReceive(messages_queue, &event, 0) == pdTRUE) {
            on_nats(event);
            free(event);
            happened = true;
        } else if (from != NULL && from == rs485_queue) {
            xQueueReceive(rs485_queue, &came_in, 0);
            next_bus = 0;
        }
        if (rs485_queue != NULL && uptime_ms() >= next_bus) {
            static uint8_t buf[RS485_BUFFER];
            int wait_bus = core_bus(buf, rs485_read(buf));
            next_bus = uptime_ms() + wait_bus;
            happened |= wait_bus == 0; // a card
        }
#ifdef BENCH
        happened |= bench_poll();
#endif
        if (happened) {
            events++;
            last_event = uptime_ms();
        }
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
    queues = xQueueCreateSet(INPUTS + MESSAGES + RS485_EVENTS);
    rs485_queue = rs485_start();
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, 32 * 1024);
    pthread_t thread; // WAMR needs a pthread
    if (inputs_queue == NULL || messages_queue == NULL || queues == NULL ||
        xQueueAddToSet(inputs_queue, queues) != pdPASS || xQueueAddToSet(messages_queue, queues) != pdPASS ||
        (rs485_queue != NULL && xQueueAddToSet(rs485_queue, queues) != pdPASS) ||
        pthread_create(&thread, &attr, control, NULL) != 0) {
        ESP_LOGE(TAG, "no memory for the control thread");
        abort();
    }
}
