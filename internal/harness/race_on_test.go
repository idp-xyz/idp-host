//go:build race

package harness

// raceOn is true when the tests run under the race detector, which makes the regexp work twenty times slower: a timing target is not asserted then.
const raceOn = true
