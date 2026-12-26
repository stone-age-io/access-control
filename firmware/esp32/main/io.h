// The F8's eight relays and eight inputs, on its PCF8575.
//
// Relays and inputs are numbered from 1, as on a portal record.
#pragma once

#include <stdbool.h>
#include <stdint.h>

#include "driver/i2c_master.h"

// The highest relay or input number.
#define IO_COUNT 8

// io_start runs the relays and inputs from a task of its own, so that nothing
// slow elsewhere can hold a strike open. It switches nothing: until a relay is
// armed or disarmed it stays as it was before the restart, so a maglock stays
// locked. on_inputs is called from that task with the inputs (as io_read gives
// them) when they are first read, and on every change; it must not block.
esp_err_t io_start(i2c_master_bus_handle_t bus, void (*on_inputs)(uint8_t inputs));

// io_arm takes a relay over and puts it in its idle, locked state: off for a
// strike, on for a maglock. False if the board has no such relay.
bool io_arm(int relay, bool maglock);

// io_disarm lets a relay go, and turns it off.
void io_disarm(int relay);

// io_pulse unlocks for some seconds, and io_hold until told otherwise. They
// add up: a pulse that ends during a hold leaves the lock open. 0 seconds or
// less means the default, 5. False if the relay is not armed.
bool io_pulse(int relay, int seconds);
bool io_hold(int relay, bool held);

// io_lock_all ends every pulse and hold: each armed relay goes to its locked
// state.
void io_lock_all(void);

// io_read gives the last state read: a bit per input, set when its contact is
// made, and a bit per relay, set when it is on. Bit 0 is number 1. False when
// the chip does not answer; the state is then the last one known.
bool io_read(uint8_t *inputs, uint8_t *relays);
