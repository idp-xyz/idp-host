//go:build race

package imagein

// The race detector inflates allocation: byte counts are not comparable.
const raceEnabled = true
