// The board's network: WiFi if board-setup gave it a network name, and the wired
// port (a W5500) if not. Never both. The address comes from DHCP and the time
// from SNTP.
#pragma once

#include <stdbool.h>
#include <stddef.h>

#include "esp_err.h"

#ifdef __cplusplus
extern "C" {
#endif

// net_start brings the network up and returns without waiting for it. An error
// means it cannot work; the controller must carry on without it. on_time is
// called, from another task, each time SNTP has set the time.
esp_err_t net_start(void (*on_time)(void));

// net_up is true while we have an address.
bool net_up(void);

// net_state writes one line for the screen: the IP address, or what is missing.
void net_state(char *buf, size_t size);

#ifdef __cplusplus
}
#endif
