idf_component_register(SRCS "main.c" "bench.c" "clock.c" "control.c" "core.c" "io.c" "nats.cpp" "net.c" "rs485.c" "screen.c" "store.c"
                       PRIV_REQUIRES esp_driver_i2c esp_driver_spi esp_driver_gpio esp_driver_uart esp_driver_usb_serial_jtag esp_eth
                                     esp_netif esp_event esp_timer esp_app_format esp_wifi nvs_flash pthread
                       EMBED_FILES "../core.wasm")

# idf.py -DBENCH=1 build: the board does what bench.py tells it over USB.
# NEVER on a board with a door wired to it: anyone with a cable can open it.
if(BENCH)
    target_compile_definitions(${COMPONENT_LIB} PRIVATE BENCH=1)
endif()
