// The access controller on a KinCony F8 (see docs/plan-esp32.md, Phase 4).
//
// It starts the parts, and then only draws the screen. The controller runs in
// control.c.

#include <stdio.h>
#include <time.h>

#include "clock.h"
#include "control.h"
#include "driver/gpio.h"
#include "driver/i2c_master.h"
#include "esp_log.h"
#include "esp_system.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "io.h"
#include "net.h"
#include "nats.h"
#include "nvs_flash.h"
#include "screen.h"

static const char *TAG = "main";

#define PIN_SDA 8
#define PIN_SCL 18
#define PIN_BUTTON 0 // the one marked Download; it only means that during a reset

// The screen goes dark after a while, or its picture burns in. The button
// lights it again.
#define LIT_S (10 * 60)

// show draws the status page. It returns at the first line that fails.
static void show(void)
{
    char l[8][64] = {0};
    snprintf(l[0], sizeof(l[0]), "STONE ACCESS %s", control_code());
    snprintf(l[1], sizeof(l[1]), "%s", control_state());

    net_state(l[2], sizeof(l[2]));
    if (clock_trusted()) {
        time_t now = time(NULL);
        struct tm t;
        gmtime_r(&now, &t);
        strftime(l[3], sizeof(l[3]), "%Y-%m-%d %H:%M UTC", &t);
    } else {
        snprintf(l[3], sizeof(l[3]), "TIME NOT KNOWN");
    }
    snprintf(l[4], sizeof(l[4]), "%s", nats_state());
    uint8_t in, out;
    if (io_read(&in, &out)) {
        char i_on[9] = "--------", o_on[9] = "--------";
        for (int i = 0; i < 8; i++) {
            if (in & 1 << i) {
                i_on[i] = '1' + i;
            }
            if (out & 1 << i) {
                o_on[i] = '1' + i;
            }
        }
        snprintf(l[5], sizeof(l[5]), "INPUTS  %s", i_on);
        snprintf(l[6], sizeof(l[6]), "RELAYS  %s", o_on);
    } else {
        snprintf(l[5], sizeof(l[5]), "RELAY CHIP FAULT");
    }
    int online, readers = control_readers(&online);
    if (readers > 0) {
        snprintf(l[7], sizeof(l[7]), "READERS %d OF %d", online, readers);
    }
    for (int i = 0; i < 8; i++) {
        if (screen_line(i, l[i]) != ESP_OK) {
            return;
        }
    }
}

void app_main(void)
{
    ESP_LOGI(TAG, "reset reason: %d", esp_reset_reason());
    vTaskPrioritySet(NULL, CONTROL_PRIORITY + 1); // we draw the screen, over I2C
    i2c_master_bus_config_t cfg = {
        .i2c_port = I2C_NUM_0,
        .sda_io_num = PIN_SDA,
        .scl_io_num = PIN_SCL,
        .clk_source = I2C_CLK_SRC_DEFAULT,
        .glitch_ignore_cnt = 7,
        .flags.enable_internal_pullup = true,
    };
    i2c_master_bus_handle_t bus;
    ESP_ERROR_CHECK(i2c_new_master_bus(&cfg, &bus));

    // The relays and the time first, then the doors, and only then the rest.
    esp_err_t nvs = nvs_flash_init();
    if (nvs != ESP_OK) {
        ESP_LOGE(TAG, "NVS: %s", esp_err_to_name(nvs));
    }
    nats_trial();
    clock_start(bus);
    control_start();
    ESP_ERROR_CHECK(io_start(bus, control_inputs));
    esp_err_t screen = screen_init(bus);
    if (screen != ESP_OK) {
        ESP_LOGW(TAG, "no screen: %s", esp_err_to_name(screen));
    }
    esp_err_t net = net_start(clock_from_network);
    if (net != ESP_OK) {
        ESP_LOGE(TAG, "no network: %s", esp_err_to_name(net));
    }

    if (screen != ESP_OK) {
        return;
    }
    gpio_config_t button = {.pin_bit_mask = 1ULL << PIN_BUTTON, .mode = GPIO_MODE_INPUT, .pull_up_en = GPIO_PULLUP_ENABLE};
    ESP_ERROR_CHECK(gpio_config(&button));
    int lit = LIT_S * 10;
    for (int n = 0;; n++) {
        if (gpio_get_level(PIN_BUTTON) == 0) {
            if (lit == 0) {
                screen_on(true);
            }
            lit = LIT_S * 10;
        } else if (lit > 0 && --lit == 0) {
            screen_on(false);
        }
        if (lit > 0 && n % 10 == 0) {
            show();
        }
        vTaskDelay(pdMS_TO_TICKS(100));
    }
}
