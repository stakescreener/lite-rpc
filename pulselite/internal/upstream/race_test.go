//go:build race

package upstream

// slow scales the time bounds of the data bomb tests: the race detector
// makes decoding about ten times slower.
const slow = 10
