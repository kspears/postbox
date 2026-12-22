//go:build race

package mailmcp

// slow is how many times slower the race detector makes the helper, which a test that converts
// a body of the largest size gives that much more time.
const slow = 4
