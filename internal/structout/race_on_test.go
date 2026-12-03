//go:build race

package structout

// the race detector makes the validator several times slower: the timing assertions are scaled
const slowdown = 12
