#include "store.h"

#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <unistd.h>

#include "esp_littlefs.h"
#include "esp_log.h"

static const char *TAG = "store";

#define LABEL "store"

static struct {
    const char *path;
    int fd;
    int32_t len; // kept here as the module appends
} files[2] = {
    {"/store/log", -1, 0},
    {"/store/log.next", -1, 0},
};
static bool unsynced; // the log has changes that a power cut would lose

static bool file_open(int id, bool empty)
{
    files[id].fd = open(files[id].path, O_RDWR | O_CREAT | O_APPEND | (empty ? O_TRUNC : 0), 0644);
    off_t end = files[id].fd < 0 ? -1 : lseek(files[id].fd, 0, SEEK_END);
    if (end < 0) {
        ESP_LOGE(TAG, "open %s: errno %d", files[id].path, errno);
        return false;
    }
    files[id].len = (int32_t)end;
    return true;
}

// files_open opens both. File 1 is only ever a compaction that a power cut
// ended, so it is emptied.
static bool files_open(void) { return file_open(0, false) && file_open(1, true); }

bool store_open(void)
{
    esp_vfs_littlefs_conf_t conf = {
        .base_path = "/store",
        .partition_label = LABEL,
        .format_if_mount_failed = true,
    };
    esp_err_t err = esp_vfs_littlefs_register(&conf);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "mount: %s", esp_err_to_name(err));
        return false;
    }
    return files_open();
}

void store_wipe(void) { ESP_ERROR_CHECK(esp_littlefs_format(LABEL)); }

bool store_sync(void)
{
    if (unsynced && fsync(files[0].fd) != 0) {
        ESP_LOGE(TAG, "fsync: errno %d", errno);
        return false;
    }
    unsynced = false;
    return true;
}

static bool valid(int32_t id) { return id == 0 || id == 1; }

int32_t store_size(int32_t id) { return valid(id) ? files[id].len : -1; }

int32_t store_read(int32_t id, int32_t off, uint8_t *dst, int32_t n)
{
    if (!valid(id)) {
        return -1;
    }
    if (off < 0 || off >= files[id].len) {
        return 0;
    }
    ssize_t got = pread(files[id].fd, dst, n, off);
    return got < 0 ? -1 : (int32_t)got;
}

int32_t store_append(int32_t id, const uint8_t *src, int32_t n)
{
    if (!valid(id) || write(files[id].fd, src, n) != n) {
        return -1;
    }
    files[id].len += n;
    unsynced = unsynced || id == 0;
    return 0;
}

int32_t store_truncate(int32_t id, int32_t size)
{
    if (!valid(id) || size < 0 || size > files[id].len || ftruncate(files[id].fd, size) != 0) {
        return -1;
    }
    // LittleFS leaves the position where it was, past the new end, and the next
    // write would fill the gap with zeros, even with O_APPEND.
    if (lseek(files[id].fd, size, SEEK_SET) != size) {
        return -1;
    }
    files[id].len = size;
    unsynced = unsynced || id == 0;
    return 0;
}

// store_replace makes file 1 the log. LittleFS renames atomically, so a power
// cut leaves the old log or the new one, whole.
int32_t store_replace(void)
{
    if (fsync(files[1].fd) != 0) {
        ESP_LOGE(TAG, "fsync: errno %d", errno);
        return -1;
    }
    close(files[0].fd);
    close(files[1].fd);
    int renamed = rename(files[1].path, files[0].path);
    if (renamed != 0) {
        ESP_LOGE(TAG, "rename: errno %d", errno);
    }
    // Open whichever log there now is: the module reads its index from it.
    if (!files_open() || renamed != 0) {
        return -1;
    }
    unsynced = false;
    return 0;
}
