cmake_minimum_required(VERSION 3.16)
include($ENV{IDF_PATH}/tools/cmake/project.cmake)
# Only what main needs, so a full build is quick.
idf_build_set_property(MINIMAL_BUILD ON)
project(access_controller)
