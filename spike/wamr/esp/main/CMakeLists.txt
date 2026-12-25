idf_component_register(SRCS "main.c"
                       EMBED_FILES "../../core.wasm" "../../fixture.txt")

# idf.py -DSPIKE_KEEP=1 build: boot from the store a full run left in flash,
# instead of formatting it. -DSPIKE_KEEP=0 goes back to the full run.
if(SPIKE_KEEP)
    target_compile_definitions(${COMPONENT_LIB} PRIVATE SPIKE_KEEP=1)
endif()
