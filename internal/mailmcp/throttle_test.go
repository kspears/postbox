package mailmcp

import (
	"net/netip"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/clock"
)

var callerA = netip.MustParseAddr("203.0.113.7")

func TestThrottleBlocksAMailboxAfterFiveRefusals(t *testing.T) {
	clk := &clock.Clock{}
	th := newThrottle(clk.Now)
	for i := range perMailboxFails {
		a, ok := th.admit("a@example.test", callerA, th.pair("a@example.test", "bad"))
		if !ok {
			t.Fatalf("attempt %d refused early", i+1)
		}
		a.done(refused)
	}
	if _, ok := th.admit("a@example.test", callerA, th.pair("a@example.test", "new")); ok {
		t.Fatal("sixth attempt admitted")
	}
	clk.Advance(throttleBlock)
	if _, ok := th.admit("a@example.test", callerA, th.pair("a@example.test", "new")); !ok {
		t.Fatal("still blocked after the block ended")
	}
}

func TestThrottleExemptsKnownGoodPairs(t *testing.T) {
	clk := &clock.Clock{}
	th := newThrottle(clk.Now)
	good := th.pair("a@example.test", "good")
	a, _ := th.admit("a@example.test", callerA, good)
	a.done(signedIn)
	for range perMailboxFails {
		a, _ := th.admit("a@example.test", callerA, th.pair("a@example.test", "bad"))
		a.done(refused)
	}
	if _, ok := th.admit("a@example.test", callerA, good); !ok {
		t.Fatal("known-good pair blocked by another's refusals")
	}
	th.refusedLater("a@example.test", callerA, good)
	if _, ok := th.admit("a@example.test", callerA, good); ok {
		t.Fatal("pair kept its standing after the server refused it")
	}
}

func TestThrottleCountsInFlightAttempts(t *testing.T) {
	th := newThrottle((&clock.Clock{}).Now)
	for i := range perMailboxFails {
		if _, ok := th.admit("a@example.test", callerA, th.pair("a@example.test", string(rune('a'+i)))); !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if _, ok := th.admit("a@example.test", callerA, th.pair("a@example.test", "z")); ok {
		t.Fatal("parallel attempts slipped past the limit")
	}
}

func TestThrottleCallerLimitCountsIPv6By64(t *testing.T) {
	th := newThrottle((&clock.Clock{}).Now)
	for i := range perCallerFails {
		ip := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: byte(i + 1)})
		mb := string(rune('a'+i)) + "@example.test"
		a, ok := th.admit(mb, ip, th.pair(mb, "bad"))
		if !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
		a.done(refused)
	}
	ip := netip.MustParseAddr("2001:db8::ffff")
	if _, ok := th.admit("z@example.test", ip, th.pair("z@example.test", "x")); ok {
		t.Fatal("another address in the same /64 was admitted")
	}
	if _, ok := th.admit("z@example.test", callerA, th.pair("z@example.test", "x")); !ok {
		t.Fatal("a different caller was blocked")
	}
}

func TestThrottleUnansweredLoginsCountNothing(t *testing.T) {
	th := newThrottle((&clock.Clock{}).Now)
	for range 10 {
		a, ok := th.admit("a@example.test", callerA, th.pair("a@example.test", "x"))
		if !ok {
			t.Fatal("blocked by logins that got no answer")
		}
		a.done(noAnswer)
	}
	_ = time.Second
}

// At the cap, a sweep must not drop a window an attempt has just been given: its place in
// flight would be lost and a later done would release another attempt's.
func TestThrottleSweepAtTheCapKeepsInFlight(t *testing.T) {
	defer func(n int) { maxThrottleEntries = n }(maxThrottleEntries)
	maxThrottleEntries = 3
	clk := &clock.Clock{}
	th := newThrottle(clk.Now)
	// Fill the maps with two windows that the next sweep will drop.
	a, _ := th.admit("old@example.test", callerA, th.pair("old@example.test", "x"))
	a.done(noAnswer)
	callerB := netip.MustParseAddr("198.51.100.9")
	first, ok := th.admit("m@example.test", callerB, th.pair("m@example.test", "1"))
	if !ok {
		t.Fatal("first attempt refused")
	}
	if w := th.mailbox["m@example.test"]; w == nil || w.inFlight != 1 {
		t.Fatalf("the mailbox's window does not hold the attempt: %+v", w)
	}
	first.done(noAnswer)
	if w := th.mailbox["m@example.test"]; w != nil && w.inFlight != 0 {
		t.Fatalf("in flight after done: %d", w.inFlight)
	}
}
