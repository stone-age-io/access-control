cmake_minimum_required(VERSION 3.16)
# The libraries that come from git, with the line endings they have there: their
# hashes are in dependencies.lock, and git on Windows would change them.
set(ENV{GIT_CONFIG_COUNT} 1)
set(ENV{GIT_CONFIG_KEY_0} core.autocrlf)
set(ENV{GIT_CONFIG_VALUE_0} false)
include($ENV{IDF_PATH}/tools/cmake/project.cmake)
# Only what main needs, so a full build is quick.
idf_build_set_property(MINIMAL_BUILD ON)
project(access_controller)
