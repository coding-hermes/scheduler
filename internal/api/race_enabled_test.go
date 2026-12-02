//go:build race

package api

// raceDetectorEnabled reports whether this test binary was built with the
// race detector (-race).
//
// INT-CI-4201: the race-instrumented modernc.org/sqlite driver executes a
// seeded INSERT at roughly 1ms per row, so the package's scale fixtures
// (100k ticks in PERF009, 73.6k in the failure-rate pair) spent minutes
// each under -race and blew the API race job's budget. Those tests assert
// structural properties (query count, window arithmetic, index use), not
// insert throughput, so the race build seeds the same SHAPE at a smaller
// scale; the normal (non-race) build keeps the full live-fleet fixture.
const raceDetectorEnabled = true
