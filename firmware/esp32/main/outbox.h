// What the controller sends out. It keeps every status itself, so one that is
// not sent now is sent again by core_resend; an event that is not sent is lost.
#pragma once

#include <stdbool.h>

// The strings are not terminated, and are gone after the call.
void outbox_publish(const char *subject, int subject_len, const char *data, int data_len);

// outbox_status puts a status key, or deletes it when value_len is 0. False if
// it was not sent.
bool outbox_status(const char *key, int key_len, const char *value, int value_len);
