// Package auth checks a person's email and password against the mail server, with throttling
// in front so that guessing is slow and blocked attempts never reach the server.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/store"
)

// Outcomes of a sign-in other than success.
var (
	ErrWrongPassword = errors.New("wrong email or password")
	ErrThrottled     = errors.New("too many attempts")
)

// The spec's limits: 5 failures for one address from one IP, or 20 from one IP across every
// address, within 15 minutes block further attempts for 15 minutes.
const (
	window          = 15 * time.Minute
	block           = 15 * time.Minute
	maxPerAccountIP = 5
	maxPerIP        = 20

	// The longest a sign-in may wait for the mail server. It also bounds how long one slow
	// attempt holds up the next from the same IP.
	loginTimeout = 30 * time.Second
)

// Authenticator signs people in.
type Authenticator struct {
	store  *store.Store
	clock  *clock.Clock
	server *mail.Server
	// One attempt at a time per client IP: checking the block, asking the mail server and
	// recording the result happen as one step, so parallel requests cannot all slip past the
	// check before the first failure is written.
	inFlight keyedMutex

	webauthn *webauthn.WebAuthn
	pending  ceremonies
	// serverKey is POSTBOX_PASSKEY_KEY: it locks the passwords of passkeys without PRF. Nil
	// refuses such passkeys.
	serverKey []byte
}

// New returns an Authenticator for Postbox served at public.
func New(st *store.Store, clk *clock.Clock, server *mail.Server, public *url.URL, serverKey []byte) (*Authenticator, error) {
	wa, err := newWebAuthn(public)
	if err != nil {
		return nil, fmt.Errorf("POSTBOX_PUBLIC_URL: %w", err)
	}
	return &Authenticator{store: st, clock: clk, server: server, webauthn: wa, serverKey: serverKey}, nil
}

// Account turns what a person typed into the account name used everywhere else.
func Account(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// throttleKey is the address the limits count against. An IPv6 address counts as its /64,
// because one ordinary connection is given a whole /64 and could otherwise use a fresh address
// for every attempt.
func throttleKey(ip netip.Addr) string {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

// appPasswordForm is the form mailctl gives every app password: 16 lower-case letters in four
// hyphenated groups. mailctl refuses an account password of this form.
var appPasswordForm = regexp.MustCompile(`^[a-z]{4}(-[a-z]{4}){3}$`)

// IsAppPasswordForm reports whether password has the form of an app password.
func IsAppPasswordForm(password string) bool { return appPasswordForm.MatchString(password) }

// CheckPassword confirms account and password with the mail server. The error is
// ErrThrottled, ErrWrongPassword, or wraps mail.ErrUnreachable.
//
// A password of the form of an app password is a failed attempt without asking the mail
// server, which would accept it: Postbox seals what it signs in with and sends it to the
// account API as the account password, and an app password must never take that place.
func (a *Authenticator) CheckPassword(ctx context.Context, clientIP netip.Addr, account, password string) error {
	ip := throttleKey(clientIP)
	unlock := a.inFlight.lock(ip)
	defer unlock()

	if err := a.checkBlocked(ctx, account, ip); err != nil {
		return err
	}
	if account == "" || password == "" || IsAppPasswordForm(password) {
		return a.fail(ctx, account, ip)
	}

	loginCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	c, err := a.server.Login(loginCtx, clientIP, account, password)
	if errors.Is(err, mail.ErrRefused) {
		return a.fail(ctx, account, ip)
	}
	if err != nil {
		return err
	}
	a.server.Logout(c)
	// The password is right; failing to tidy the counters must not turn that into an error.
	if err := a.store.ClearFailures(context.WithoutCancel(ctx), account, ip); err != nil {
		log.Printf("sign-in: clear failures: %v", err)
	}
	return nil
}

// PasswordSignIn is CheckPassword for the sign-in screen: an account that requires a passkey
// is refused with ErrPasskeyRequired, but only once the password has proved right, so a guess
// learns nothing.
func (a *Authenticator) PasswordSignIn(ctx context.Context, clientIP netip.Addr, account, password string) error {
	if err := a.CheckPassword(ctx, clientIP, account, password); err != nil {
		return err
	}
	required, err := a.store.PasskeyRequired(ctx, account)
	if err != nil {
		return err
	}
	if required {
		return ErrPasskeyRequired
	}
	return nil
}

// ConfirmPassword checks typed against actual, the signed-in session's own password, before an
// action that needs it entered again. No mail server is asked; a wrong password counts against
// the throttle like a failed sign-in.
func (a *Authenticator) ConfirmPassword(ctx context.Context, clientIP netip.Addr, account, typed, actual string) error {
	ip := throttleKey(clientIP)
	unlock := a.inFlight.lock(ip)
	defer unlock()
	if err := a.checkBlocked(ctx, account, ip); err != nil {
		return err
	}
	// Hashed first, so the comparison takes as long whatever the lengths.
	t, want := sha256.Sum256([]byte(typed)), sha256.Sum256([]byte(actual))
	if subtle.ConstantTimeCompare(t[:], want[:]) != 1 {
		// The mail server never sees these guesses, so the log is the operator's only trace.
		log.Printf("confirm password: wrong password for %s from %s", account, ip)
		return a.fail(ctx, account, ip)
	}
	if err := a.store.ClearFailures(context.WithoutCancel(ctx), account, ip); err != nil {
		log.Printf("confirm password: clear failures: %v", err)
	}
	return nil
}

// CheckedElsewhere runs check, which verifies account's password somewhere other than the mail
// server (the account API), under the same per-IP lock and limits as a sign-in: a blocked
// address is refused with ErrThrottled before check runs, and check reporting the password
// wrong counts as a failed attempt and returns ErrWrongPassword. Any error of check's own is
// returned as it is and counts for nothing.
func (a *Authenticator) CheckedElsewhere(ctx context.Context, clientIP netip.Addr, account string, check func() (wrong bool, err error)) error {
	ip := throttleKey(clientIP)
	unlock := a.inFlight.lock(ip)
	defer unlock()
	if err := a.checkBlocked(ctx, account, ip); err != nil {
		return err
	}
	wrong, err := check()
	if err != nil {
		return err
	}
	if wrong {
		// mailctl logs only the address; this is the trace of where the guess came from.
		log.Printf("check password: wrong password for %s from %s", account, ip)
		return a.fail(ctx, account, ip)
	}
	if err := a.store.ClearFailures(context.WithoutCancel(ctx), account, ip); err != nil {
		log.Printf("check password: clear failures: %v", err)
	}
	return nil
}

// StillValid asks the mail server whether a signed-in session's own password still works, with
// one login, outside the limits: it is no guess. The error is nil, mail.ErrRefused, or wraps
// mail.ErrUnreachable.
func (a *Authenticator) StillValid(ctx context.Context, clientIP netip.Addr, account, password string) error {
	loginCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	c, err := a.server.Login(loginCtx, clientIP, account, password)
	if err != nil {
		return err
	}
	a.server.Logout(c)
	return nil
}

// checkBlocked returns ErrThrottled when account may not sign in from ip now.
func (a *Authenticator) checkBlocked(ctx context.Context, account, ip string) error {
	blocked, err := a.store.Blocked(ctx, a.clock.Now(), account, ip)
	if err != nil {
		return err
	}
	if blocked {
		return ErrThrottled
	}
	return nil
}

func (a *Authenticator) fail(ctx context.Context, account, ip string) error {
	// The mail server has answered; the failure counts even if the browser has gone away.
	err := a.store.RecordFailure(context.WithoutCancel(ctx), a.clock.Now(), account, ip, store.Limits{
		PerAccountIP: maxPerAccountIP, PerIP: maxPerIP, Window: window, Block: block,
	})
	if err != nil {
		return err
	}
	return ErrWrongPassword
}

// keyedMutex is a set of mutexes created on demand and dropped when no one holds or waits for
// them.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	sync.Mutex
	users int
}

func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedLock{}
	}
	l := k.locks[key]
	if l == nil {
		l = &keyedLock{}
		k.locks[key] = l
	}
	l.users++
	k.mu.Unlock()

	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		if l.users--; l.users == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}
