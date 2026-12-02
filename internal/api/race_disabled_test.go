//go:build !race

package api

// raceDetectorEnabled reports whether this test binary was built with the
// race detector (-race). See race_enabled_test.go for the INT-CI-4201
// rationale: the race build scales the fixture-heavy tests down because the
// instrumented SQLite driver turns each seeded row into milliseconds, while
// the properties those tests assert are independent of row count.
const raceDetectorEnabled = false
