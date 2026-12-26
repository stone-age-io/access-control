// The control thread: it takes one thing at a time, and gives it to the
// controller (core.h).
#pragma once

#include <stdint.h>

#include "nats.h"
#include "sdkconfig.h"

#ifdef __cplusplus
extern "C" {
#endif

// control_start starts the thread. It opens the store, which can take ten
// seconds, and then arms what policy gives this board.
void control_start(void);

// Its priority, the default for a pthread. It can compute for a second without
// a break, so any other task that uses the I2C bus must have a higher one: a
// task that waits while it holds the bus keeps the relays waiting too.
#define CONTROL_PRIORITY CONFIG_PTHREAD_TASK_PRIO_DEFAULT

// control_inputs hands over the inputs, for io_start.
void control_inputs(uint8_t inputs);

// control_nats hands over what came in over NATS. It waits while the control
// thread is behind, which holds up the server and nothing else.
void control_nats(nats_event_t *event);

// control_state is one line for the screen.
const char *control_state(void);

// control_readers returns how many card readers there are, and how many answer.
int control_readers(int *online);

// control_code is this board's controller code, "" if it has none.
const char *control_code(void);

#ifdef __cplusplus
}
#endif
