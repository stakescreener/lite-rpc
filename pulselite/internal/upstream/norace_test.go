//go:build !race

package upstream

// slow scales the time bounds of the data bomb tests (see race_test.go).
const slow = 1
