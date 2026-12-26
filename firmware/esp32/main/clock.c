#include "clock.h"

#include <stdatomic.h>
#include <sys/time.h>
#include <time.h>

#include "esp_log.h"

static const char *TAG = "clock";

#define ADDR_DS3231 0x68
#define TIMEOUT_MS 100
#define EARLIEST 1767225600 // 2026-01-01, before this firmware existed

static i2c_master_dev_handle_t chip;
static atomic_bool trusted;

static int bcd(uint8_t v) { return (v >> 4) * 10 + (v & 0x0f); }
static uint8_t to_bcd(int v) { return (uint8_t)((v / 10) << 4 | v % 10); }

// chip_read returns the DS3231's time, or 0 if it cannot be believed: it does
// not answer, or its lost-time flag (OSF) says that it has stopped.
static time_t chip_read(void)
{
    uint8_t reg = 0, r[0x10];
    esp_err_t err = i2c_master_transmit_receive(chip, &reg, 1, r, sizeof(r), TIMEOUT_MS);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "the DS3231 does not answer: %s", esp_err_to_name(err));
        return 0;
    }
    if (r[0x0f] & 0x80) {
        ESP_LOGW(TAG, "the DS3231 lost the time: is its battery missing or flat?");
        return 0;
    }
    struct tm t = {
        .tm_sec = bcd(r[0] & 0x7f),
        .tm_min = bcd(r[1] & 0x7f),
        .tm_hour = bcd(r[2] & 0x3f), // chip_write sets 24-hour mode
        .tm_mday = bcd(r[4] & 0x3f),
        .tm_mon = bcd(r[5] & 0x1f) - 1,
        .tm_year = bcd(r[6]) + 100,
    };
    time_t utc = mktime(&t); // this app never sets a time zone, so UTC
    return utc >= EARLIEST ? utc : 0;
}

// chip_write sets the time, has the chip run on its battery, and only then
// clears the lost-time flag, so that a failure part way leaves it set.
static esp_err_t chip_write(time_t utc)
{
    struct tm t;
    gmtime_r(&utc, &t);
    uint8_t set[] = {0,
                     to_bcd(t.tm_sec),
                     to_bcd(t.tm_min),
                     to_bcd(t.tm_hour),
                     (uint8_t)(t.tm_wday + 1),
                     to_bcd(t.tm_mday),
                     to_bcd(t.tm_mon + 1),
                     to_bcd(t.tm_year - 100)};
    esp_err_t err = i2c_master_transmit(chip, set, sizeof(set), TIMEOUT_MS);
    uint8_t reg = 0x0e, r[2];
    if (err == ESP_OK) {
        err = i2c_master_transmit_receive(chip, &reg, 1, r, sizeof(r), TIMEOUT_MS);
    }
    if (err == ESP_OK) {
        uint8_t flags[] = {0x0e, r[0] & 0x7f, r[1] & 0x7f};
        err = i2c_master_transmit(chip, flags, sizeof(flags), TIMEOUT_MS);
    }
    return err;
}

void clock_start(i2c_master_bus_handle_t bus)
{
    i2c_device_config_t cfg = {
        .dev_addr_length = I2C_ADDR_BIT_LEN_7,
        .device_address = ADDR_DS3231,
        .scl_speed_hz = 400000,
    };
    ESP_ERROR_CHECK(i2c_master_bus_add_device(bus, &cfg, &chip));
    time_t utc = chip_read();
    if (utc == 0) {
        ESP_LOGW(TAG, "no time yet: waiting for the network");
        return;
    }
    struct timeval tv = {.tv_sec = utc};
    settimeofday(&tv, NULL);
    trusted = true;
    ESP_LOGI(TAG, "time from the DS3231: %lld", (long long)utc);
}

void clock_from_network(void)
{
    time_t now = time(NULL);
    if (now < EARLIEST) {
        ESP_LOGE(TAG, "the network gave a time in the past: %lld", (long long)now);
        trusted = false;
        return;
    }
    trusted = true;
    esp_err_t err = chip_write(now);
    ESP_LOGI(TAG, "time from the network: %lld; DS3231 set: %s", (long long)now, esp_err_to_name(err));
}

bool clock_trusted(void) { return trusted; }
