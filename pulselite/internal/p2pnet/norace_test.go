//go:build !race

package p2pnet

// slow scales the time bounds of the data bomb tests (see race_test.go).
const slow = 1
