package mailmcp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// The sign-in limits, Postbox's own figures (spec, "Sign-in"). Only logins the mail server
// refused count.
const (
	throttleWindow  = 15 * time.Minute
	throttleBlock   = 15 * time.Minute
	perMailboxFails = 5
	perCallerFails  = 20
)

// The throttle's memory is bounded. At the cap a sign-in that would need a new entry is
// refused, and nothing that is blocking or known good is ever dropped to make room.
var (
	maxThrottleEntries = 50_000
	maxGoodPairs       = 10_000
)

// throttle limits refused sign-ins per mailbox address and per caller address. A pair of
// mailbox and password that has signed in since the server started is exempt from both until
// the mail server refuses it, so one caller's failures cannot lock out the others behind a
// shared address. Passwords are never kept: a pair is known by an HMAC under a key made at
// start-up.
type throttle struct {
	now func() time.Time
	key [32]byte

	mu      sync.Mutex
	mailbox map[string]*window
	caller  map[string]*window
	good    map[[32]byte]time.Time
}

type window struct {
	fails    []time.Time
	inFlight int // sign-ins admitted and not yet answered
	until    time.Time
}

func newThrottle(now func() time.Time) *throttle {
	t := &throttle{now: now, mailbox: map[string]*window{}, caller: map[string]*window{}, good: map[[32]byte]time.Time{}}
	rand.Read(t.key[:])
	return t
}

// pair names a mailbox and password pair without keeping the password.
func (t *throttle) pair(mailbox, password string) [32]byte {
	m := hmac.New(sha256.New, t.key[:])
	m.Write([]byte(mailbox))
	m.Write([]byte{0})
	m.Write([]byte(password))
	var out [32]byte
	m.Sum(out[:0])
	return out
}

// callerKey is the address the per-caller limit counts against. An IPv6 address counts as its
// /64, because one connection is given a whole /64 and could use a fresh address each time.
func callerKey(ip netip.Addr) string {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

// attempt is one admitted sign-in, to be closed with done.
type attempt struct {
	t               *throttle
	mailbox, caller string
	pair            [32]byte
	good            bool
}

// admit decides whether a sign-in may reach the mail server. When it may, the attempt holds a
// place in both limits until done is called, so parallel attempts cannot slip past them.
func (t *throttle) admit(mailbox string, caller netip.Addr, pair [32]byte) (*attempt, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := &attempt{t: t, mailbox: mailbox, caller: callerKey(caller), pair: pair}
	if _, ok := t.good[pair]; ok {
		a.good = true
		return a, true
	}
	now := t.now()
	m, mok := t.mailbox[a.mailbox]
	c, cok := t.caller[a.caller]
	if (!mok || !cok) && len(t.mailbox)+len(t.caller) >= maxThrottleEntries {
		t.sweepLocked(now)
		m, mok = t.mailbox[a.mailbox]
		c, cok = t.caller[a.caller]
		if (!mok || !cok) && len(t.mailbox)+len(t.caller) >= maxThrottleEntries {
			return nil, false
		}
	}
	if !mok {
		m = &window{}
		t.mailbox[a.mailbox] = m
	}
	if !cok {
		c = &window{}
		t.caller[a.caller] = c
	}
	if m.blocked(now, perMailboxFails) || c.blocked(now, perCallerFails) {
		return nil, false
	}
	m.inFlight++
	c.inFlight++
	return a, true
}

// blocked reports whether one more attempt would pass the limit.
func (w *window) blocked(now time.Time, limit int) bool {
	if now.Before(w.until) {
		return true
	}
	return w.recent(now)+w.inFlight >= limit
}

func (w *window) recent(now time.Time) int {
	w.fails = slices.DeleteFunc(w.fails, func(f time.Time) bool { return now.Sub(f) >= throttleWindow })
	return len(w.fails)
}

func (w *window) fail(now time.Time, limit int) {
	w.fails = append(w.fails, now)
	if w.recent(now) >= limit {
		w.until = now.Add(throttleBlock)
	}
}

// Outcomes of a sign-in for done.
const (
	signedIn = iota
	refused
	noAnswer // the mail server did not answer: nothing is counted
)

// done records how the attempt ended.
func (a *attempt) done(outcome int) {
	t := a.t
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if !a.good {
		if w := t.mailbox[a.mailbox]; w != nil {
			w.inFlight--
		}
		if w := t.caller[a.caller]; w != nil {
			w.inFlight--
		}
	}
	switch outcome {
	case signedIn:
		if _, ok := t.good[a.pair]; ok || len(t.good) < maxGoodPairs {
			t.good[a.pair] = now
		}
	case refused:
		t.refusedLocked(now, a.mailbox, a.caller, a.pair)
	}
}

// refusedLater records a refusal met after sign-in, inside a tool call: the password stopped
// working, so it counts as a failure and the pair loses its standing.
func (t *throttle) refusedLater(mailbox string, caller netip.Addr, pair [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refusedLocked(t.now(), mailbox, callerKey(caller), pair)
}

func (t *throttle) refusedLocked(now time.Time, mailbox, caller string, pair [32]byte) {
	delete(t.good, pair)
	if w := t.mailbox[mailbox]; w != nil {
		w.fail(now, perMailboxFails)
	} else if len(t.mailbox)+len(t.caller) < maxThrottleEntries {
		w = &window{}
		w.fail(now, perMailboxFails)
		t.mailbox[mailbox] = w
	}
	if w := t.caller[caller]; w != nil {
		w.fail(now, perCallerFails)
	} else if len(t.mailbox)+len(t.caller) < maxThrottleEntries {
		w = &window{}
		w.fail(now, perCallerFails)
		t.caller[caller] = w
	}
}

// sweep drops windows with nothing left in them.
func (t *throttle) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked(t.now())
}

func (t *throttle) sweepLocked(now time.Time) {
	for _, m := range []map[string]*window{t.mailbox, t.caller} {
		for k, w := range m {
			if w.inFlight == 0 && !now.Before(w.until) && w.recent(now) == 0 {
				delete(m, k)
			}
		}
	}
}
