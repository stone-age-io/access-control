cmake_minimum_required(VERSION 3.16)
include($ENV{IDF_PATH}/tools/cmake/project.cmake)
# Only what main needs, so a full build takes seconds, not minutes.
idf_build_set_property(MINIMAL_BUILD ON)
project(f8_board)
