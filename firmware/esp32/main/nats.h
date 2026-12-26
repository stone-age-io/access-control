// The board's NATS connection. The controller's messages go out through it, and
// what comes in goes to control_nats, in order.
//
// Nothing here waits for the network: a door must not wait for a dying
// connection, so a task of its own does the sending.
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef enum {
    NATS_MESSAGE,    // a is the subject, b the data
    NATS_PUT,        // a policy record: a is the key, b the value
    NATS_DELETE,     // a is the key
    NATS_SYNCED,     // the policy is whole and current
    NATS_OFFLINE,    // the connection is gone
    NATS_HEALTH,     // answer with nats_health_reply
    NATS_UPDATED,    // new firmware is installed: restart into it
    NATS_NEW_BUCKET, // the policy in the store is from another bucket: a says which one is there now
} nats_kind_t;

typedef struct {
    nats_kind_t kind;
    uint64_t revision; // of NATS_PUT and NATS_DELETE: its place in the bucket
    size_t alen, blen;
    char data[]; // a, then b
} nats_event_t; // the receiver frees it

// nats_open reads the server and credentials from NVS, namespace "acc": "nats" is
// tls://host:port, "creds" the text of a .creds file and "ca" a PEM certificate, or
// nothing for a public one. "platform", "identity" and "password" get the login from
// the platform instead of "creds". Without a server, everything
// here does nothing.
void nats_open(const char *code, const char *location);

// Call these three between nats_open and nats_start. They need no terminated strings.
void nats_subscribe(const char *subject, size_t len);
void nats_health_subject(const char *subject, size_t len);
void nats_update_subject(const char *subject, size_t len);

// nats_trial gives new firmware some minutes to reach the server. Call it first of
// all, so that firmware that gets nowhere is on trial too.
void nats_trial(void);

// nats_start connects, and keeps connecting. The policy comes from after that
// revision, or whole if it is 0.
void nats_start(uint64_t after);

// nats_publish sends a message. An event waits for the connection if there is none,
// up to 256 of them; anything else is dropped.
void nats_publish(const char *subject, size_t subject_len, const char *data, size_t len, bool event);

// nats_status puts a key in ACC_STATUS, or deletes it when len is 0. False if there
// is no connection. core_resend puts right what was lost.
bool nats_status(const char *key, size_t key_len, const char *value, size_t len);

void nats_health_reply(const char *data, size_t len);

// nats_bucket_is remembers the bucket that the store's policy comes from.
void nats_bucket_is(const char *created, size_t len);

bool nats_connected(void);
const char *nats_url(void);
uint32_t nats_reconnects(void);

// nats_state is one line for the screen.
const char *nats_state(void);

#ifdef __cplusplus
}
#endif
