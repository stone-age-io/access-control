// The RS485 port, for the card readers. What to send, and when, is the
// controller's business (Board.Bus).
#pragma once

#include <stddef.h>
#include <stdint.h>

#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"

#define RS485_EVENTS 16

// rs485_start opens the port. The queue it returns gets a uart_event_t, up to
// RS485_EVENTS of them, whenever something came in. NULL if it failed.
QueueHandle_t rs485_start(void);

void rs485_send(const uint8_t *data, size_t len);

// rs485_read takes everything that has come in, and does not wait.
#define RS485_BUFFER 1024
size_t rs485_read(uint8_t buf[RS485_BUFFER]);
