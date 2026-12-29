// The controller itself: Go (internal/board), as WebAssembly, run by WAMR. Its
// exports, one function each; module/main.go says what they do.
//
// Call it from one thread only, a pthread. What the controller wants done comes
// back during a call: relays through io.h, card readers through rs485.h, files through store.h, and the rest
// through nats.h.
//
// If the module fails, nothing can be decided any more: every relay is locked
// and the board restarts. No call returns after that.
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

// core_open starts the module, which reads the log. It returns how many keys
// the log holds, or -1 if it cannot be read.
int core_open(void);

// core_start gives the controller its identity, and subscribes.
void core_start(const char *code, const char *location, const char *app);

void core_now(int64_t unix_ms, int64_t since_ms);
void core_set_inputs(uint8_t inputs);
void core_message(const char *subject, size_t subject_len, const char *data, size_t data_len);
void core_tick(void);

// core_bus runs the card readers. data is what came in on RS485 since the last
// call. It returns how many ms to wait for the next call, if nothing comes in; 0
// means that a card was read.
int core_bus(const uint8_t *data, size_t len);

// core_readers returns how many card readers there are, and how many answer.
int core_readers(int *online);
void core_resend(void);

// core_put and core_remove change one policy record. False if the store failed, so
// it is not kept. A record we do not understand is only logged.
bool core_put(const char *key, size_t key_len, const char *value, size_t value_len);
bool core_remove(const char *key, size_t key_len);

// core_synced says that the policy is whole and current now; 0 is a time not known.
// The store keeps the note with the time, after every record put before it.
bool core_synced(int64_t unix, const char *note);

// core_note reads the last note, or "".
void core_note(char *note, size_t size);

// core_ready is whether taps can be decided: there is a policy, and the time.
bool core_ready(void);

void core_heartbeat(const char *version);

// core_health answers a health request, through nats_health_reply.
void core_health(bool connected, uint32_t reconnects, const char *url, const char *version);

void core_gc(void);

// core_fail locks every relay and restarts the board. It does not return.
void core_fail(const char *what, const char *why);

// core_compact starts a compaction if one is worth it, and then moves it on by
// a few records a call. True while there is more to do.
bool core_compact(void);
