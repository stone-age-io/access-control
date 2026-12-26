#include "io.h"

#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"

static const char *TAG = "io";

#define ADDR_PCF8575 0x24
#define TIMEOUT_MS 100
#define TICK_MS 50 // as the Linux I2C driver polls
#define DEFAULT_PULSE_S 5
#define COUNT IO_COUNT

typedef struct {
    bool armed;
    bool maglock;
    bool held;
    int64_t pulse_until; // esp_timer time
    bool before;         // not armed: what the chip had when we started
} relay_t;

static i2c_master_dev_handle_t chip;
static SemaphoreHandle_t lock; // over everything below
static relay_t relay[COUNT];
static uint8_t last_inputs, last_relays;
static bool seen; // the chip has answered at least once
static bool ok;   // it answered last time
static void (*inputs_cb)(uint8_t);

// wanted is what each relay should be at a moment, a bit each. There are no
// timers: a pulse ends because the time has passed.
static uint8_t wanted(int64_t now)
{
    uint8_t bits = 0;
    for (int i = 0; i < COUNT; i++) {
        const relay_t *r = &relay[i];
        bool unlocked = r->held || now < r->pulse_until;
        if (r->armed ? unlocked != r->maglock : r->before) {
            bits |= 1 << i;
        }
    }
    return bits;
}

// tick reads the chip and puts right any relay that is not as wanted. So a
// write that failed is tried again, and a chip that lost power recovers.
// The chip is active low both ways: inputs on P0 to P7, relays on P8 to P15.
static esp_err_t tick(void)
{
    uint8_t in[2];
    esp_err_t err = i2c_master_receive(chip, in, sizeof(in), TIMEOUT_MS);
    if (err != ESP_OK) {
        return err;
    }
    last_inputs = ~in[0];
    last_relays = ~in[1];
    if (!seen) {
        seen = true;
        for (int i = 0; i < COUNT; i++) {
            relay[i].before = last_relays & 1 << i;
        }
    }
    uint8_t want = wanted(esp_timer_get_time());
    if (want == last_relays) {
        return ESP_OK;
    }
    uint8_t out[2] = {0xff, ~want}; // an input pin must be written high to be read
    err = i2c_master_transmit(chip, out, sizeof(out), TIMEOUT_MS);
    if (err == ESP_OK) {
        last_relays = want;
    }
    return err;
}

static void tick_locked(void)
{
    esp_err_t err = tick();
    if ((err == ESP_OK) != ok) {
        ok = err == ESP_OK;
        if (ok) {
            ESP_LOGI(TAG, "the relay and input chip answers");
        } else {
            ESP_LOGE(TAG, "the relay and input chip does not answer: %s", esp_err_to_name(err));
        }
    }
}

static void task(void *arg)
{
    (void)arg;
    TickType_t at = xTaskGetTickCount();
    bool told = false;
    uint8_t told_inputs = 0;
    for (;;) {
        xSemaphoreTake(lock, portMAX_DELAY);
        tick_locked();
        uint8_t inputs = last_inputs;
        bool have = seen;
        xSemaphoreGive(lock);
        if (have && (!told || inputs != told_inputs)) {
            told = true;
            told_inputs = inputs;
            inputs_cb(inputs);
        }
        xTaskDelayUntil(&at, pdMS_TO_TICKS(TICK_MS));
    }
}

esp_err_t io_start(i2c_master_bus_handle_t bus, void (*on_inputs)(uint8_t inputs))
{
    inputs_cb = on_inputs;
    i2c_device_config_t cfg = {
        .dev_addr_length = I2C_ADDR_BIT_LEN_7,
        .device_address = ADDR_PCF8575,
        .scl_speed_hz = 400000,
    };
    esp_err_t err = i2c_master_bus_add_device(bus, &cfg, &chip);
    if (err != ESP_OK) {
        return err;
    }
    lock = xSemaphoreCreateMutex();
    if (lock == NULL || xTaskCreate(task, "io", 4096, NULL, 10, NULL) != pdPASS) {
        return ESP_ERR_NO_MEM;
    }
    return ESP_OK;
}

// take locks and returns relay n, or NULL, not locked, if there is none.
static relay_t *take(int n)
{
    if (n < 1 || n > COUNT) {
        ESP_LOGE(TAG, "there is no relay %d", n);
        return NULL;
    }
    xSemaphoreTake(lock, portMAX_DELAY);
    return &relay[n - 1];
}

// give acts on the change at once and unlocks.
static void give(void)
{
    tick_locked();
    xSemaphoreGive(lock);
}

bool io_arm(int n, bool maglock)
{
    relay_t *r = take(n);
    if (r == NULL) {
        return false;
    }
    *r = (relay_t){.armed = true, .maglock = maglock};
    give();
    return true;
}

void io_disarm(int n)
{
    relay_t *r = take(n);
    if (r != NULL) {
        *r = (relay_t){0};
        give();
    }
}

bool io_pulse(int n, int seconds)
{
    relay_t *r = take(n);
    if (r == NULL) {
        return false;
    }
    bool armed = r->armed;
    if (armed) {
        r->pulse_until = esp_timer_get_time() + (seconds > 0 ? seconds : DEFAULT_PULSE_S) * 1000000LL;
    }
    give();
    return armed;
}

bool io_hold(int n, bool held)
{
    relay_t *r = take(n);
    if (r == NULL) {
        return false;
    }
    bool armed = r->armed;
    if (armed) {
        r->held = held;
    }
    give();
    return armed;
}

void io_lock_all(void)
{
    xSemaphoreTake(lock, portMAX_DELAY);
    for (int i = 0; i < COUNT; i++) {
        relay[i].held = false;
        relay[i].pulse_until = 0;
    }
    give();
}

bool io_read(uint8_t *inputs, uint8_t *relays)
{
    xSemaphoreTake(lock, portMAX_DELAY);
    *inputs = last_inputs;
    *relays = last_relays;
    bool answered = ok;
    xSemaphoreGive(lock);
    return answered;
}
