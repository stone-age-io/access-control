#include "net.h"

#include <stdatomic.h>
#include <stdio.h>
#include <string.h>
#include <sys/time.h>

#include "driver/gpio.h"
#include "driver/spi_master.h"
#include "esp_check.h"
#include "esp_eth.h"
#include "esp_eth_mac_w5500.h"
#include "esp_eth_phy_w5500.h"
#include "esp_event.h"
#include "esp_log.h"
#include "esp_mac.h"
#include "esp_netif.h"
#include "esp_netif_sntp.h"
#include "esp_timer.h"
#include "esp_wifi.h"
#include "nvs.h"

static const char *TAG = "net";

#define PIN_CLK 42
#define PIN_MOSI 43
#define PIN_MISO 44
#define PIN_CS 41
#define PIN_INT 2
#define PIN_RST 1
#define SPI_HZ (20 * 1000 * 1000)
#define SNTP_SERVER "pool.ntp.org"
#define WIFI_RETRY_US (5 * 1000 * 1000)

static esp_netif_t *netif;
static atomic_bool link_up;
static char ssid[33]; // empty: use the cable
static esp_timer_handle_t wifi_retry;
static atomic_int wifi_reason; // why the last try failed, a wifi_err_reason_t; 0 before that
static void (*time_cb)(void);

static void on_eth(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    if (id == ETHERNET_EVENT_CONNECTED) {
        link_up = true;
        ESP_LOGI(TAG, "cable in");
    } else if (id == ETHERNET_EVENT_DISCONNECTED) {
        link_up = false;
        ESP_LOGW(TAG, "cable out");
    }
}

static void on_address(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    esp_netif_sntp_start(); // again, if it was running: it then asks at once
}

static void on_sntp(struct timeval *tv)
{
    (void)tv;
    time_cb();
}

static void wifi_connect(void *arg)
{
    (void)arg;
    esp_wifi_connect();
}

static void on_wifi(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    if (id == WIFI_EVENT_STA_START) {
        wifi_connect(NULL);
    } else if (id == WIFI_EVENT_STA_CONNECTED) {
        link_up = true;
        wifi_ap_record_t ap = {0};
        esp_wifi_sta_get_ap_info(&ap);
        ESP_LOGI(TAG, "WiFi connected, signal %d dBm", ap.rssi);
    } else if (id == WIFI_EVENT_STA_DISCONNECTED) {
        // Also how a failed try ends. Try again for ever.
        link_up = false;
        wifi_event_sta_disconnected_t *why = data;
        wifi_reason = why->reason;
        ESP_LOGW(TAG, "WiFi not connected: reason %d", why->reason);
        esp_timer_start_once(wifi_retry, WIFI_RETRY_US);
    }
}

static esp_err_t start_wifi(const char *password)
{
    netif = esp_netif_create_default_wifi_sta();
    ESP_RETURN_ON_FALSE(netif != NULL, ESP_ERR_NO_MEM, TAG, "netif");
    esp_timer_create_args_t timer = {.callback = wifi_connect, .name = "wifi"};
    ESP_RETURN_ON_ERROR(esp_timer_create(&timer, &wifi_retry), TAG, "timer");
    wifi_init_config_t init = WIFI_INIT_CONFIG_DEFAULT();
    ESP_RETURN_ON_ERROR(esp_wifi_init(&init), TAG, "wifi");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(WIFI_EVENT, ESP_EVENT_ANY_ID, on_wifi, NULL), TAG, "events");
    // Our own setting is the only copy of the password in flash.
    ESP_RETURN_ON_ERROR(esp_wifi_set_storage(WIFI_STORAGE_RAM), TAG, "wifi storage");
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_STA), TAG, "wifi mode");

    // Of several access points with this name, the strongest. With a password
    // set, never join one that has less than WPA2.
    wifi_config_t cfg = {
        .sta = {
            .scan_method = WIFI_ALL_CHANNEL_SCAN,
            .sort_method = WIFI_CONNECT_AP_BY_SIGNAL,
            .threshold.authmode = password[0] ? WIFI_AUTH_WPA2_PSK : WIFI_AUTH_OPEN,
            .sae_pwe_h2e = WPA3_SAE_PWE_BOTH,
        },
    };
    memcpy(cfg.sta.ssid, ssid, strlen(ssid));
    memcpy(cfg.sta.password, password, strlen(password));
    ESP_RETURN_ON_ERROR(esp_wifi_set_config(WIFI_IF_STA, &cfg), TAG, "wifi settings");
    ESP_RETURN_ON_ERROR(esp_wifi_start(), TAG, "wifi start");
    return esp_wifi_set_ps(WIFI_PS_NONE); // power saving delays what is sent to us
}

static esp_err_t start_wired(void)
{
    ESP_RETURN_ON_ERROR(gpio_install_isr_service(0), TAG, "gpio interrupts");

    spi_bus_config_t spi = {
        .sclk_io_num = PIN_CLK,
        .mosi_io_num = PIN_MOSI,
        .miso_io_num = PIN_MISO,
        .quadwp_io_num = -1,
        .quadhd_io_num = -1,
    };
    ESP_RETURN_ON_ERROR(spi_bus_initialize(SPI2_HOST, &spi, SPI_DMA_CH_AUTO), TAG, "spi");
    spi_device_interface_config_t dev = {
        .mode = 0,
        .clock_speed_hz = SPI_HZ,
        .queue_size = 20,
        .spics_io_num = PIN_CS,
    };
    eth_w5500_config_t w5500 = ETH_W5500_DEFAULT_CONFIG(SPI2_HOST, &dev);
    w5500.base.int_gpio_num = PIN_INT;
    eth_mac_config_t mac_cfg = ETH_MAC_DEFAULT_CONFIG();
    eth_phy_config_t phy_cfg = ETH_PHY_DEFAULT_CONFIG();
    phy_cfg.reset_gpio_num = PIN_RST;
    esp_eth_config_t cfg = ETH_DEFAULT_CONFIG(esp_eth_mac_new_w5500(&w5500, &mac_cfg), esp_eth_phy_new_w5500(&phy_cfg));
    esp_eth_handle_t eth;
    ESP_RETURN_ON_ERROR(esp_eth_driver_install(&cfg, &eth), TAG, "the W5500 does not answer");

    uint8_t mac[6]; // the W5500 has none of its own
    ESP_RETURN_ON_ERROR(esp_read_mac(mac, ESP_MAC_ETH), TAG, "mac");
    ESP_RETURN_ON_ERROR(esp_eth_ioctl(eth, ETH_CMD_S_MAC_ADDR, mac), TAG, "mac");

    esp_netif_config_t netif_cfg = ESP_NETIF_DEFAULT_ETH();
    netif = esp_netif_new(&netif_cfg);
    ESP_RETURN_ON_FALSE(netif != NULL, ESP_ERR_NO_MEM, TAG, "netif");
    ESP_RETURN_ON_ERROR(esp_netif_attach(netif, esp_eth_new_netif_glue(eth)), TAG, "attach");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(ETH_EVENT, ESP_EVENT_ANY_ID, on_eth, NULL), TAG, "events");
    return esp_eth_start(eth);
}

static esp_err_t start_sntp(void)
{
    // on_address starts it. Started before there is an address, its first try
    // fails and the next is 15 s later. It asks again every hour.
    esp_sntp_config_t sntp = ESP_NETIF_SNTP_DEFAULT_CONFIG(SNTP_SERVER);
    sntp.start = false;
    sntp.wait_for_sync = false;
    sntp.sync_cb = on_sntp;
    ESP_RETURN_ON_ERROR(esp_netif_sntp_init(&sntp), TAG, "sntp");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(IP_EVENT, IP_EVENT_STA_GOT_IP, on_address, NULL), TAG, "events");
    return esp_event_handler_register(IP_EVENT, IP_EVENT_ETH_GOT_IP, on_address, NULL);
}

esp_err_t net_start(void (*on_time)(void))
{
    time_cb = on_time;
    ESP_RETURN_ON_ERROR(esp_netif_init(), TAG, "netif");
    ESP_RETURN_ON_ERROR(esp_event_loop_create_default(), TAG, "event loop");

    char password[64] = "";
    nvs_handle_t h;
    if (nvs_open("acc", NVS_READONLY, &h) == ESP_OK) {
        size_t n = sizeof(ssid);
        nvs_get_str(h, "ssid", ssid, &n);
        n = sizeof(password);
        nvs_get_str(h, "wifi_pass", password, &n);
        nvs_close(h);
    }
    ESP_RETURN_ON_ERROR(start_sntp(), TAG, "time");
    return ssid[0] ? start_wifi(password) : start_wired();
}

bool net_up(void)
{
    esp_netif_ip_info_t ip;
    return link_up && esp_netif_get_ip_info(netif, &ip) == ESP_OK && ip.ip.addr != 0;
}

void net_state(char *buf, size_t size)
{
    esp_netif_ip_info_t ip;
    if (!link_up && ssid[0] == 0) {
        snprintf(buf, size, "NO NETWORK CABLE");
    } else if (!link_up && wifi_reason == WIFI_REASON_NO_AP_FOUND) {
        snprintf(buf, size, "WIFI NOT FOUND");
    } else if (!link_up) {
        snprintf(buf, size, "NO WIFI, REASON %d", wifi_reason);
    } else if (esp_netif_get_ip_info(netif, &ip) != ESP_OK || ip.ip.addr == 0) {
        snprintf(buf, size, "WAITING FOR ADDRESS");
    } else {
        esp_ip4addr_ntoa(&ip.ip, buf, size);
    }
}
