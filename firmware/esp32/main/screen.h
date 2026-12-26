// The F8's screen: an SSD1306, 128x64, as eight lines of 21 characters. The logo is
// beside the first two, which have room for 18.
#pragma once

#include <stdbool.h>

#include "driver/i2c_master.h"

// screen_init finds the screen on the bus, clears it and turns it on.
esp_err_t screen_init(i2c_master_bus_handle_t bus);

// screen_on lights the screen or turns it dark. It keeps what is on it.
esp_err_t screen_on(bool on);

// screen_line writes line row (0 to 7), padded with spaces. Capitals, digits
// and punctuation only; small letters become capitals.
esp_err_t screen_line(int row, const char *s);
