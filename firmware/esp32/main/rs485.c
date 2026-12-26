#include "rs485.h"

#include "driver/uart.h"
#include "esp_log.h"

static const char *TAG = "rs485";

#define PORT UART_NUM_1
#define PIN_TX 16
#define PIN_RX 17
#define BAUD 9600 // what OSDP readers come with, and the Linux controller's default

// The board lists no pin that says when to send, so its transceiver must turn
// round by itself. The controller skips an echo of what we sent.
QueueHandle_t rs485_start(void)
{
    const uart_config_t cfg = {
        .baud_rate = BAUD,
        .data_bits = UART_DATA_8_BITS,
        .parity = UART_PARITY_DISABLE,
        .stop_bits = UART_STOP_BITS_1,
        .flow_ctrl = UART_HW_FLOWCTRL_DISABLE,
        .source_clk = UART_SCLK_DEFAULT,
    };
    QueueHandle_t events;
    esp_err_t err = uart_driver_install(PORT, RS485_BUFFER, RS485_BUFFER, RS485_EVENTS, &events, 0);
    if (err == ESP_OK) {
        err = uart_param_config(PORT, &cfg);
    }
    if (err == ESP_OK) {
        err = uart_set_pin(PORT, PIN_TX, PIN_RX, UART_PIN_NO_CHANGE, UART_PIN_NO_CHANGE);
    }
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "no card readers: %s", esp_err_to_name(err));
        return NULL;
    }
    return events;
}

void rs485_send(const uint8_t *data, size_t len) { uart_write_bytes(PORT, data, len); }

size_t rs485_read(uint8_t buf[RS485_BUFFER])
{
    int n = uart_read_bytes(PORT, buf, RS485_BUFFER, 0);
    return n > 0 ? n : 0;
}
