// The bench: with -DBENCH=1 the board does what bench.py tells it over USB, and
// says what the controller asked for. It lets anyone with a cable open a door, so
// it is not in a normal build.
#pragma once

#include <stdbool.h>

#ifdef BENCH

// bench_run plays calls until "live", which returns: the board then runs as
// normal, and bench_poll takes the calls that still come. It returns true if there
// was one.
void bench_run(void);
bool bench_poll(void);

void bench_effect(const char *format, ...) __attribute__((format(printf, 1, 2)));
extern bool bench_online;

#define BENCH_EFFECT(...) bench_effect(__VA_ARGS__)
#define BENCH_ONLINE bench_online

#else

#define BENCH_EFFECT(...) ((void)0)
#define BENCH_ONLINE false

#endif
