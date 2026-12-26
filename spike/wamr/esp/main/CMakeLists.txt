idf_component_register(SRCS "main.c" "../../../../firmware/esp32/main/screen.c"
                       INCLUDE_DIRS "../../../../firmware/esp32/main"
                       EMBED_FILES "../../../../firmware/esp32/core.wasm" "../../fixture.txt")

# idf.py -DSPIKE_KEEP=1 build: boot from the store a full run left in flash,
# instead of formatting it. -DSPIKE_KEEP=0 goes back to the full run.
if(SPIKE_KEEP)
    target_compile_definitions(${COMPONENT_LIB} PRIVATE SPIKE_KEEP=1)
endif()

# idf.py -DSPIKE_PULL=1 build: the power-pull test (see pull_run in main.c).
if(SPIKE_PULL)
    target_compile_definitions(${COMPONENT_LIB} PRIVATE SPIKE_PULL=1)
endif()
