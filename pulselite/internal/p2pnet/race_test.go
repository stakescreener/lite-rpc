//go:build race

package p2pnet

// slow scales the time bounds of the data bomb tests: the race detector
// makes decoding about ten times slower.
const slow = 10
