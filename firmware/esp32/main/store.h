// The module's two files, in LittleFS in internal flash: 0 is its log, and 1
// is where a compaction writes the new log.
#pragma once

#include <stdbool.h>
#include <stdint.h>

// store_open mounts the store and opens both files. A store that cannot be
// mounted, as on a new board, is formatted: NATS has the policy.
bool store_open(void);

// store_wipe empties the store. The caller must restart.
void store_wipe(void);

// store_sync makes every change so far survive a power cut. Without changes it
// does nothing.
bool store_sync(void);

// What the module asks for; its imports in module/main.go say what each does.
int32_t store_size(int32_t id);
int32_t store_read(int32_t id, int32_t off, uint8_t *dst, int32_t n);
int32_t store_append(int32_t id, const uint8_t *src, int32_t n);
int32_t store_truncate(int32_t id, int32_t size);
int32_t store_replace(void);
