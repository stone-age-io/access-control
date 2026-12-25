// F8 board test: the parts on the KinCony F8's I2C bus.
//
//   1. scan the bus;
//   2. read the DS3231 clock as it was found, before anything writes to it;
//   3. once a second, show the clock, its battery flag and the eight inputs on
//      the SSD1306 screen, and log them.
//
// Send "T<unix seconds>\n" on the USB console to set the clock (in UTC) and
// clear its lost-time flag. Then cut all power, USB included, and boot again:
// the flag still clear and the time right means the battery works.
//
// It never writes to the PCF8575, so it cannot switch a relay.

#include <inttypes.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "driver/i2c_master.h"
#include "driver/usb_serial_jtag.h"
#include "esp_log.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "screen.h"

static const char *TAG = "f8";

#define PIN_SDA 8
#define PIN_SCL 18
#define ADDR_PCF8575 0x24
#define ADDR_SCREEN 0x3C
#define ADDR_EEPROM 0x50
#define ADDR_CLOCK 0x68
#define TIMEOUT_MS 100

static i2c_master_bus_handle_t bus;
static i2c_master_dev_handle_t pcf, rtc;

static i2c_master_dev_handle_t add(uint16_t addr)
{
    i2c_device_config_t cfg = {
        .dev_addr_length = I2C_ADDR_BIT_LEN_7,
        .device_address = addr,
        .scl_speed_hz = 400000,
    };
    i2c_master_dev_handle_t dev;
    ESP_ERROR_CHECK(i2c_master_bus_add_device(bus, &cfg, &dev));
    return dev;
}

static const char *name(int addr)
{
    switch (addr) {
    case ADDR_PCF8575: return "PCF8575 relays and inputs";
    case ADDR_SCREEN: return "SSD1306 screen";
    case ADDR_EEPROM: return "24C02 EEPROM";
    case ADDR_CLOCK: return "DS3231 clock";
    }
    return "unknown";
}

static void scan(void)
{
    int n = 0;
    for (int addr = 0x08; addr < 0x78; addr++) {
        if (i2c_master_probe(bus, addr, TIMEOUT_MS) == ESP_OK) {
            ESP_LOGI(TAG, "found 0x%02x: %s", addr, name(addr));
            n++;
        }
    }
    ESP_LOGI(TAG, "scan: %d devices", n);
}

// ---- The clock (DS3231) ----------------------------------------------------

typedef struct {
    bool ok;       // the chip answered
    bool lost;     // OSF: its oscillator has stopped since the flag was cleared
    bool batt_off; // EOSC: told to stop on battery, so it would not keep time
    time_t utc;
    float celsius;
} clock_state_t;

static int bcd(uint8_t v) { return (v >> 4) * 10 + (v & 0x0f); }
static uint8_t to_bcd(int v) { return (uint8_t)((v / 10) << 4 | v % 10); }

// days_from_civil: days since 1970-01-01, for any Gregorian date.
static int64_t days_from_civil(int y, int m, int d)
{
    y -= m <= 2;
    int64_t era = y / 400;
    int yoe = y - era * 400;
    int doy = (153 * (m + (m > 2 ? -3 : 9)) + 2) / 5 + d - 1;
    int doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    return era * 146097 + doe - 719468;
}

static clock_state_t clock_read(void)
{
    clock_state_t c = {0};
    uint8_t reg = 0, r[0x13];
    if (i2c_master_transmit_receive(rtc, &reg, 1, r, sizeof(r), TIMEOUT_MS) != ESP_OK) {
        return c;
    }
    c.ok = true;
    c.batt_off = r[0x0e] & 0x80;
    c.lost = r[0x0f] & 0x80;
    int hour = r[2] & 0x40 ? bcd(r[2] & 0x1f) % 12 + (r[2] & 0x20 ? 12 : 0) : bcd(r[2] & 0x3f);
    int year = 2000 + bcd(r[6]) + (r[5] & 0x80 ? 100 : 0);
    c.utc = days_from_civil(year, bcd(r[5] & 0x1f), bcd(r[4] & 0x3f)) * 86400 + hour * 3600 +
            bcd(r[1] & 0x7f) * 60 + bcd(r[0] & 0x7f);
    c.celsius = (int8_t)r[0x11] + (r[0x12] >> 6) * 0.25f;
    return c;
}

// clock_set writes the time, has the oscillator run on battery, and only then
// clears the lost-time flag, so a failure part way leaves the flag set.
static esp_err_t clock_set(time_t utc)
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
    esp_err_t err = i2c_master_transmit(rtc, set, sizeof(set), TIMEOUT_MS);
    uint8_t reg = 0x0e, r[2];
    if (err == ESP_OK) {
        err = i2c_master_transmit_receive(rtc, &reg, 1, r, 2, TIMEOUT_MS);
    }
    if (err == ESP_OK) {
        uint8_t flags[] = {0x0e, r[0] & 0x7f, r[1] & 0x7f};
        err = i2c_master_transmit(rtc, flags, sizeof(flags), TIMEOUT_MS);
    }
    return err;
}

static void log_clock(const char *when, clock_state_t c)
{
    if (!c.ok) {
        ESP_LOGE(TAG, "%s: the clock does not answer", when);
        return;
    }
    struct tm t;
    char s[32];
    gmtime_r(&c.utc, &t);
    strftime(s, sizeof(s), "%Y-%m-%d %H:%M:%S", &t);
    ESP_LOGI(TAG, "%s: %s UTC (%lld), lost time: %s, runs on battery: %s, %.2f C", when, s, (long long)c.utc,
             c.lost ? "YES" : "no", c.batt_off ? "NO" : "yes", c.celsius);
}

// poll_console sets the clock when a whole "T<unix>" line has arrived.
static void poll_console(void)
{
    static char line[24];
    static size_t len;
    char ch;
    while (usb_serial_jtag_read_bytes(&ch, 1, 0) == 1) {
        if (ch != '\n' && ch != '\r') {
            if (len < sizeof(line) - 1) {
                line[len++] = ch;
            }
            continue;
        }
        line[len] = 0;
        len = 0;
        long long v = line[0] == 'T' ? strtoll(line + 1, NULL, 10) : 0;
        if (v < 1700000000 || v >= 4102444800) { // 2023 to 2099
            continue;
        }
        esp_err_t err = clock_set((time_t)v);
        ESP_LOGI(TAG, "set the clock: %s", esp_err_to_name(err));
        log_clock("after the set", clock_read());
    }
}

static esp_err_t show(clock_state_t c, bool pcf_ok, uint16_t pins)
{
    char l[8][32] = {"STONE ACCESS  F8 TEST"};
    if (c.ok) {
        struct tm t;
        gmtime_r(&c.utc, &t);
        strftime(l[2], sizeof(l[2]), "%Y-%m-%d", &t);
        strftime(l[3], sizeof(l[3]), "%H:%M:%S UTC", &t);
        strcpy(l[4], c.lost ? "CLOCK: LOST TIME" : "CLOCK: OK");
    } else {
        strcpy(l[2], "NO CLOCK");
    }
    if (pcf_ok) {
        char *p = l[6] + sprintf(l[6], "INPUTS: ");
        for (int i = 0; i < 8; i++) {
            *p++ = pins & (1 << i) ? '-' : (char)('1' + i); // low is active
        }
    } else {
        strcpy(l[6], "NO INPUT CHIP");
    }
    snprintf(l[7], sizeof(l[7]), "UP %lld S", (long long)(esp_timer_get_time() / 1000000));
    for (int i = 0; i < 8; i++) {
        esp_err_t err = screen_line(i, l[i]);
        if (err != ESP_OK) {
            return err;
        }
    }
    return ESP_OK;
}

void app_main(void)
{
    ESP_LOGI(TAG, "reset reason: %d (1 is power on)", esp_reset_reason());
    usb_serial_jtag_driver_config_t usb = USB_SERIAL_JTAG_DRIVER_CONFIG_DEFAULT();
    ESP_ERROR_CHECK(usb_serial_jtag_driver_install(&usb));

    i2c_master_bus_config_t cfg = {
        .i2c_port = I2C_NUM_0,
        .sda_io_num = PIN_SDA,
        .scl_io_num = PIN_SCL,
        .clk_source = I2C_CLK_SRC_DEFAULT,
        .glitch_ignore_cnt = 7,
        .flags.enable_internal_pullup = true,
    };
    ESP_ERROR_CHECK(i2c_new_master_bus(&cfg, &bus));
    scan();
    pcf = add(ADDR_PCF8575);
    rtc = add(ADDR_CLOCK);

    log_clock("clock as found", clock_read());
    esp_err_t err = screen_init(bus);
    ESP_LOGI(TAG, "screen: %s", esp_err_to_name(err));

    for (int n = 0;; n++) {
        poll_console();
        clock_state_t c = clock_read();
        uint8_t in[2] = {0};
        bool pcf_ok = i2c_master_receive(pcf, in, sizeof(in), TIMEOUT_MS) == ESP_OK;
        int64_t t = esp_timer_get_time();
        err = show(c, pcf_ok, in[0]);
        t = esp_timer_get_time() - t;
        if (n % 5 == 0) {
            log_clock("clock", c);
            ESP_LOGI(TAG, "PCF8575: %s, inputs 0x%02x, relays 0x%02x; screen: %s, drawn in %lld ms",
                     pcf_ok ? "ok" : "NO ANSWER", in[0], in[1], esp_err_to_name(err), (long long)(t / 1000));
        }
        vTaskDelay(pdMS_TO_TICKS(1000));
    }
}
