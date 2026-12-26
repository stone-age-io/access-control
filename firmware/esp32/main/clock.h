// The time, and whether to believe it.
//
// At boot it comes from the F8's DS3231, if that has kept time without power.
// SNTP then corrects both. Until one of them has given the time, nothing may
// be decided: a schedule or a card's dates cannot be judged.
#pragma once

#include <stdbool.h>

#include "driver/i2c_master.h"

#ifdef __cplusplus
extern "C" {
#endif

// clock_start sets the system time from the DS3231 if it can be believed.
void clock_start(i2c_master_bus_handle_t bus);

// clock_from_network says that SNTP has just set the system time. It writes
// the DS3231.
void clock_from_network(void);

// clock_trusted is false until the time is known.
bool clock_trusted(void);

#ifdef __cplusplus
}
#endif
