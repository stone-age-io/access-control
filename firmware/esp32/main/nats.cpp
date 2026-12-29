#include "nats.h"

#include <atomic>
#include <string>

#include "clock.h"
#include "control.h"
#include "net.h"
#include "esp_app_desc.h"
#include "esp_crt_bundle.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_random.h"
#include "esp_ota_ops.h"
#include "esp_timer.h"
// What `nats object put` cuts firmware into. The client allows less by itself.
#define NATS_OBJ_MAX_CHUNK (128 * 1024)
#include "espidf_nats.h"
#include "espidf_nats/ota.h"
#include "espidf_nats/service.h"
#include "nvs.h"
#include "stone_esp32.h"

static const char *TAG = "nats";

#define POLICY_BUCKET "ACC_POLICY"
#define STATUS_SUBJECT "$KV.ACC_STATUS."
#define PING_MS 20000 // a dead connection shows within two of these

// The client's own task calls every function that is given to it here. They may
// wait for the control thread, which never waits for them.
static NATS *client;
static NATSService *service;
static std::string url, bucket; // bucket: when the one our policy is from was made
static std::atomic<bool> connected, checked;
static std::atomic<uint32_t> connects;

// ---- Coming in ---------------------------------------------------------------

static void hand_over(nats_kind_t kind, const char *a = "", size_t alen = 0, const char *b = "", size_t blen = 0,
                      uint64_t revision = 0)
{
    nats_event_t *e = (nats_event_t *)heap_caps_malloc(sizeof(*e) + alen + blen, MALLOC_CAP_SPIRAM);
    if (e == NULL) {
        // Going on would leave a hole in the policy. A restart fetches it all.
        ESP_LOGE(TAG, "no memory for a message");
        abort();
    }
    e->kind = kind;
    e->revision = revision;
    e->alen = alen;
    e->blen = blen;
    memcpy(e->data, a, alen);
    memcpy(e->data + alen, b, blen);
    control_nats(e);
}

extern "C" void nats_subscribe(const char *subject, size_t len)
{
    if (client == NULL) {
        return;
    }
    client->subscribe(std::string(subject, len).c_str(), [](nats_msg_t m) {
        hand_over(NATS_MESSAGE, m.subject, strlen(m.subject), m.data, m.size);
    });
}

static uint64_t mirror_after; // the revision that the store has everything up to

static void start_mirror(void)
{
    static bool started; // after a reconnect the client carries on by itself
    if (started) {
        return;
    }
    started = client->kv_mirror(
                  POLICY_BUCKET, ">",
                  [](const nats_kv_entry_t &e) {
                      hand_over(e.op == NATS_KV_PUT ? NATS_PUT : NATS_DELETE, e.key, strlen(e.key), e.value, e.size,
                                e.revision);
                  },
                  []() { hand_over(NATS_SYNCED); }, mirror_after) >= 0;
}

// check_bucket asks when the policy bucket was made. A bucket that is not the one
// our policy came from has no delete markers for our keys, so a card revoked in
// between would stay: the store must start again from nothing.
static void check_bucket(void)
{
    client->request_with_timeout(
        "$JS.API.STREAM.INFO.KV_" POLICY_BUCKET, "",
        [](nats_msg_t m) {
            cJSON *root = cJSON_ParseWithLength(m.data, m.size);
            const char *created = cJSON_GetStringValue(cJSON_GetObjectItem(root, "created"));
            if (created == NULL) {
                ESP_LOGW(TAG, "no bucket " POLICY_BUCKET " yet: %.*s", m.size, m.data);
            } else if (bucket == created) {
                checked = true;
                cJSON *last = cJSON_GetObjectItem(cJSON_GetObjectItem(root, "state"), "last_seq");
                if (cJSON_GetNumberValue(last) < mirror_after) {
                    ESP_LOGW(TAG, "the policy bucket was put back to an older copy: reading it all");
                    mirror_after = 0;
                }
                start_mirror();
            } else {
                checked = true;
                hand_over(NATS_NEW_BUCKET, created, strlen(created));
            }
            cJSON_Delete(root);
        },
        3000);
}

extern "C" void nats_bucket_is(const char *created, size_t len)
{
    nvs_handle_t h;
    ESP_ERROR_CHECK(nvs_open("acc", NVS_READWRITE, &h));
    ESP_ERROR_CHECK(nvs_set_str(h, "bucket", std::string(created, len).c_str()));
    ESP_ERROR_CHECK(nvs_commit(h));
    nvs_close(h);
}

// ---- Going out -----------------------------------------------------------------

typedef struct {
    bool event;
    char headers[64];
    size_t len;
    char *data;     // after the subject
    char subject[]; // terminated
} out_t;

static QueueHandle_t out; // of out_t *

static bool enqueue(const char *prefix, const char *subject, size_t subject_len, const char *data, size_t len,
                    bool event, const char *headers)
{
    size_t p = strlen(prefix);
    out_t *o = (out_t *)heap_caps_calloc(1, sizeof(*o) + p + subject_len + 1 + len, MALLOC_CAP_SPIRAM);
    if (o == NULL) {
        return false;
    }
    o->event = event;
    strlcpy(o->headers, headers, sizeof(o->headers));
    memcpy(o->subject, prefix, p);
    memcpy(o->subject + p, subject, subject_len);
    o->data = o->subject + p + subject_len + 1;
    o->len = len;
    memcpy(o->data, data, len);
    if (xQueueSend(out, &o, 0) != pdTRUE) {
        free(o);
        return false;
    }
    return true;
}

extern "C" void nats_publish(const char *subject, size_t subject_len, const char *data, size_t len, bool event)
{
    if (client == NULL || (!event && !connected)) {
        return;
    }
    char headers[64] = "";
    if (event) { // so that ACC_EVENTS stores it once, however often we send it
        snprintf(headers, sizeof(headers), "NATS/1.0\r\nNats-Msg-Id: %08lx%08lx%08lx\r\n\r\n", (unsigned long)esp_random(),
                 (unsigned long)esp_random(), (unsigned long)esp_random());
    }
    if (!enqueue("", subject, subject_len, data, len, event, headers)) {
        ESP_LOGE(TAG, "too much waits to be sent; lost: %.*s", (int)subject_len, subject);
    }
}

extern "C" bool nats_status(const char *key, size_t key_len, const char *value, size_t len)
{
    return connected &&
           enqueue(STATUS_SUBJECT, key, key_len, value, len, false, len == 0 ? "NATS/1.0\r\nKV-Operation: DEL\r\n\r\n" : "");
}

// ---- Our login, from the platform ------------------------------------------------

static StonePlatform platform; // without a url, the login is the .creds that board-setup wrote
static std::string creds, our_code;
static std::atomic<bool> no_login; // the platform gave none, last time we asked

// sign_in gets our NATS login from the platform, and keeps it for the next start. It
// takes some seconds.
static void sign_in(void)
{
    StoneConfig got;
    got.code = our_code; // it must be this Thing's
    const char *why = "";
    no_login = !stone_platform_bootstrap(platform, &got, &why);
    if (no_login) {
        ESP_LOGE(TAG, "no login from the platform: %s", why);
        return;
    }
    if (got.creds == creds) {
        return;
    }
    if (!client->set_creds(got.creds.c_str())) {
        ESP_LOGE(TAG, "the platform's login is no .creds file");
        return;
    }
    ESP_LOGI(TAG, "a new login from the platform");
    bool first = creds.empty();
    creds = got.creds;
    nvs_handle_t h;
    ESP_ERROR_CHECK(nvs_open("acc", NVS_READWRITE, &h));
    ESP_ERROR_CHECK(nvs_set_str(h, "creds", creds.c_str()));
    ESP_ERROR_CHECK(nvs_commit(h));
    nvs_close(h);
    if (first) {
        client->connect(0);
    }
}

// The sender. Sending can take ten seconds when a connection dies.
static void sender(void *arg)
{
    TickType_t asked = 0, signed_in = 0;
    for (;;) {
        // We have no login, or it was revoked or has expired: ask for another.
        if (!platform.url.empty() && !connected && net_up() && clock_trusted() &&
            (creds.empty() || client->last_error() == NATS_ERR_AUTH_FAILED) &&
            (signed_in == 0 || xTaskGetTickCount() - signed_in > pdMS_TO_TICKS(30000))) {
            sign_in();
            signed_in = xTaskGetTickCount();
        }
        if (connected && !checked && xTaskGetTickCount() - asked > pdMS_TO_TICKS(3000)) {
            asked = xTaskGetTickCount();
            check_bucket();
        }
        out_t *o;
        if (xQueuePeek(out, &o, pdMS_TO_TICKS(500)) != pdTRUE) {
            continue;
        }
        if (o->event && !connected) {
            vTaskDelay(pdMS_TO_TICKS(500));
            continue;
        }
        bool sent = client->publish_binary_with_headers(o->subject, o->headers[0] ? o->headers : NULL, o->data, o->len);
        if (sent || !o->event || connected) { // refused while connected: it will never go
            if (!sent) {
                ESP_LOGW(TAG, "not sent: %s", o->subject);
            }
            xQueueReceive(out, &o, 0);
            free(o);
        }
    }
}

// ---- Health --------------------------------------------------------------------

static std::string health_subject;
static QueueHandle_t replies; // of char *, one deep

extern "C" void nats_health_subject(const char *subject, size_t len) { health_subject.assign(subject, len); }

extern "C" void nats_health_reply(const char *data, size_t len)
{
    if (client == NULL) {
        return;
    }
    char *r = (char *)heap_caps_calloc(1, len + 1, MALLOC_CAP_SPIRAM);
    if (r != NULL) {
        memcpy(r, data, len);
        if (xQueueSend(replies, &r, 0) != pdTRUE) {
            free(r);
        }
    }
}

static void on_health(NATSServiceRequest &request)
{
    char *r;
    if (xQueueReceive(replies, &r, 0) == pdTRUE) {
        free(r); // it came too late for an earlier request
    }
    hand_over(NATS_HEALTH);
    if (xQueueReceive(replies, &r, pdMS_TO_TICKS(4000)) != pdTRUE) {
        request.respond_error("503", "the controller is busy");
        return;
    }
    request.respond(r);
    free(r);
}

// version is ours as semver, which the service protocol insists on.
static const char *version(void)
{
    const char *v = esp_app_get_description()->version;
    v += *v == 'v';
    int major, minor, patch;
    return sscanf(v, "%d.%d.%d", &major, &minor, &patch) == 3 ? v : "0.0.0-dev";
}

// ---- Updates --------------------------------------------------------------------

#define FIRMWARE_BUCKET "ACC_FIRMWARE"
#define TRIAL_MIN 10

static std::string update_subject;
static esp_timer_handle_t trial; // set while new firmware has not proved itself

extern "C" void nats_update_subject(const char *subject, size_t len) { update_subject.assign(subject, len); }

// on_update installs the firmware that the message names, from the bucket. Only an
// image signed with the key of the firmware that is running is accepted. It tells
// the sender, if they want to know, how it went.
static void on_update(nats_msg_t m)
{
    static bool busy; // only the client's task comes here
    std::string name(m.data, m.size), reply = m.reply != NULL ? m.reply : "";
    auto say = [reply](const std::string &text) {
        ESP_LOGW(TAG, "update: %s", text.c_str());
        if (!reply.empty()) {
            client->publish(reply.c_str(), text.c_str());
        }
    };
    if (busy) {
        say("busy with an update");
        return;
    }
    if (name.empty()) {
        say("which firmware? Send the name of an object in " FIRMWARE_BUCKET);
        return;
    }
    busy = nats_ota_update(*client, FIRMWARE_BUCKET, name.c_str(),
                           [say, name](nats_obj_result_t result, esp_err_t err, const char *why) {
                               busy = false;
                               if (result != NATS_OBJ_OK || err != ESP_OK) {
                                   say("not installed: " + name + ": " + why);
                                   return;
                               }
                               say("installed " + name + ", restarting");
                               vTaskDelay(pdMS_TO_TICKS(500)); // for the answer to leave
                               hand_over(NATS_UPDATED);
                           });
    if (!busy) {
        say("not installed: " + name + ": " + client->last_error_string());
    }
}

// New firmware is on trial until it reaches the server. If it cannot, a restart
// brings back the firmware before it, and so does a crash.
extern "C" void nats_trial(void)
{
    esp_ota_img_states_t state;
    if (esp_ota_get_state_partition(esp_ota_get_running_partition(), &state) != ESP_OK ||
        state != ESP_OTA_IMG_PENDING_VERIFY) {
        return;
    }
    ESP_LOGW(TAG, "new firmware: it has %d minutes to reach the server", TRIAL_MIN);
    esp_timer_create_args_t args = {};
    args.callback = [](void *) { esp_restart(); };
    ESP_ERROR_CHECK(esp_timer_create(&args, &trial));
    ESP_ERROR_CHECK(esp_timer_start_once(trial, TRIAL_MIN * 60 * 1000000LL));
}

static void trial_passed(void)
{
    if (trial != NULL && esp_timer_stop(trial) == ESP_OK) {
        esp_err_t err = esp_ota_mark_app_valid_cancel_rollback();
        ESP_LOGW(TAG, "the new firmware works, and stays: %s", esp_err_to_name(err));
    }
}

// ---- The connection --------------------------------------------------------------

static std::string setting(nvs_handle_t h, const char *key)
{
    size_t n = 0;
    if (nvs_get_str(h, key, NULL, &n) != ESP_OK || n == 0) {
        return "";
    }
    std::string s(n, 0);
    nvs_get_str(h, key, s.data(), &n);
    s.resize(n - 1); // without the terminator
    return s;
}

extern "C" void nats_open(const char *code, const char *location)
{
    nvs_handle_t h;
    if (nvs_open("acc", NVS_READONLY, &h) != ESP_OK) {
        return;
    }
    std::string server = setting(h, "nats"), ca = setting(h, "ca");
    creds = setting(h, "creds");
    platform.url = setting(h, "platform");
    platform.identity = setting(h, "identity");
    platform.password = setting(h, "password");
    platform.ca = ca;
    our_code = code;
    bucket = setting(h, "bucket");
    nvs_close(h);
    if (server.empty() || code[0] == 0) {
        return;
    }
    // Only nats:// goes without TLS, and it must be asked for.
    size_t scheme = server.find("://");
    bool secure = server.compare(0, 7, "nats://") != 0;
    server.erase(0, scheme == std::string::npos ? 0 : scheme + 3);
    size_t colon = server.find(':');
    int port = colon == std::string::npos ? NATS_DEFAULT_PORT : atoi(server.c_str() + colon + 1);
    server.resize(colon == std::string::npos ? server.size() : colon);
    url = (secure ? "tls://" : "nats://") + server + ":" + std::to_string(port);

    out = xQueueCreate(256, sizeof(out_t *));
    replies = xQueueCreate(1, sizeof(char *));
    // The server's certificate must be for the name we connect to, in date, and
    // signed by our CA, or by a public one if we were not given any.
    nats_tls_config_t tls = {};
    tls.enabled = secure;
    tls.server_name = server.c_str(); // the client keeps its own copies
    if (ca.empty()) {
        tls.crt_bundle_attach = (void *)esp_crt_bundle_attach;
    } else {
        tls.ca_cert = ca.c_str();
        tls.ca_cert_len = ca.size() + 1; // mbedTLS wants the terminator
    }
    client = new NATS(server.c_str(), port, NULL, NULL, &tls);
    if (!creds.empty() && !client->set_creds(creds.c_str())) {
        ESP_LOGE(TAG, "the credentials are no .creds file");
    }
    client->set_ping_interval(PING_MS);
    client->on_connect = []() {
        connects++;
        checked = false;
        connected = true;
        ESP_LOGI(TAG, "connected to %s", url.c_str());
        trial_passed();
    };
    client->on_disconnect = [](nats_disconnect_reason_t, const char *text) {
        bool was = connected.exchange(false);
        ESP_LOGW(TAG, "not connected: %s", text != NULL ? text : "");
        if (was) {
            hand_over(NATS_OFFLINE);
        }
    };
    client->on_error = [](nats_error_code_t, const char *text) { ESP_LOGW(TAG, "the server says: %s", text); };

    service = new NATSService(client, "access-controller", version(), "Stone-Age.io access controller");
    service->add_metadata("code", code);
    service->add_metadata("location", location);
}

extern "C" void nats_start(uint64_t after)
{
    mirror_after = after;
    if (client == NULL) {
        ESP_LOGW(TAG, "no server set");
        return;
    }
    // Not in a queue group: two boards with one code must both answer.
    if (!service->add_endpoint("health", on_health, health_subject.c_str(), "") || !service->start()) {
        ESP_LOGE(TAG, "no service discovery");
    }
    client->subscribe(update_subject.c_str(), on_update);
    if (out == NULL || replies == NULL ||
        xTaskCreate(sender, "nats_out", 10240, NULL, CONTROL_PRIORITY, NULL) != pdPASS) {
        ESP_LOGE(TAG, "no memory");
        abort();
    }
    if (platform.url.empty() || !creds.empty()) { // or sign_in connects
        client->connect(0);
    }
}

extern "C" bool nats_connected(void) { return connected; }
extern "C" const char *nats_url(void) { return url.c_str(); }
extern "C" uint32_t nats_reconnects(void) { return connects > 0 ? connects - 1 : 0; }

extern "C" const char *nats_state(void)
{
    if (client == NULL) {
        return "NO NATS SERVER SET";
    }
    if (connected) {
        return "NATS CONNECTED";
    }
    if (no_login) {
        return "NO PLATFORM LOGIN";
    }
    switch (client->last_error()) {
    case NATS_ERR_AUTH_FAILED: return "NATS REFUSES US";
    case NATS_ERR_TLS_CONNECTION_FAILED: return "NATS TLS FAILED";
    default: return "NATS NOT CONNECTED";
    }
}
