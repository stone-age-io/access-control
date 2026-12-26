idf_component_register(SRCS "main.c" "../../../firmware/esp32/main/screen.c"
                       INCLUDE_DIRS "../../../firmware/esp32/main"
                       PRIV_REQUIRES esp_driver_i2c esp_driver_usb_serial_jtag esp_timer)
