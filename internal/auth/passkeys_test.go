package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/secret"
	"github.com/kspears/postbox/internal/store"
)

func TestCeremonies(t *testing.T) {
	var c ceremonies
	now := time.Unix(1_800_000_000, 0)
	put := func(cer ceremony) string {
		t.Helper()
		nonce, err := c.put(now, cer)
		if err != nil {
			t.Fatal(err)
		}
		return nonce
	}
	nonce := put(ceremony{kind: signIn})
	if _, err := c.take(now.Add(ceremonyLife), nonce, signIn); !errors.Is(err, ErrExpired) {
		t.Errorf("after its life: %v", err)
	}
	nonce = put(ceremony{kind: newPassword, account: "a"})
	if cer, err := c.get(now, nonce, newPassword); err != nil || cer.account != "a" {
		t.Fatalf("get: %+v, %v", cer, err)
	}
	// A nonce finishes only its own kind of ceremony.
	for _, kind := range []ceremonyKind{enrolment, signIn} {
		if _, err := c.take(now, nonce, kind); !errors.Is(err, ErrExpired) {
			t.Errorf("as kind %d: %v", kind, err)
		}
	}
	if _, err := c.take(now, nonce, newPassword); err != nil {
		t.Fatalf("take: %v", err)
	}
	if _, err := c.take(now, nonce, newPassword); !errors.Is(err, ErrExpired) {
		t.Errorf("used nonce: %v", err)
	}

	// Full of live ceremonies, the one nearest expiry makes room for the next; once they all
	// expire, they are all swept out.
	first, err := c.put(now.Add(-time.Second), ceremony{kind: signIn})
	if err != nil {
		t.Fatal(err)
	}
	for range maxCeremonies - len(c.byID) {
		c.put(now.Add(time.Second), ceremony{kind: signIn})
	}
	if _, err := c.put(now.Add(time.Second), ceremony{kind: signIn}); err != nil || len(c.byID) != maxCeremonies {
		t.Errorf("full: %v, %d held", err, len(c.byID))
	}
	if _, err := c.get(now.Add(time.Second), first, signIn); !errors.Is(err, ErrExpired) {
		t.Errorf("the oldest ceremony was kept when the table was full: %v", err)
	}
	if _, err := c.put(now.Add(time.Second+ceremonyLife), ceremony{kind: signIn}); err != nil || len(c.byID) != 1 {
		t.Errorf("after expiry: %v, %d held", err, len(c.byID))
	}
}

func TestCeremoniesPerVisitor(t *testing.T) {
	var c ceremonies
	now := time.Unix(1_800_000_000, 0)
	for range maxCeremoniesPerVisitor {
		if _, err := c.put(now, ceremony{kind: signIn, visitor: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.put(now, ceremony{kind: signIn, visitor: "a"}); !errors.Is(err, ErrVisitorBusy) {
		t.Errorf("over the cap: %v", err)
	}
	if _, err := c.put(now, ceremony{kind: signIn, visitor: "b"}); err != nil {
		t.Errorf("another visitor: %v", err)
	}
	if _, err := c.put(now, ceremony{kind: enrolment}); err != nil {
		t.Errorf("uncounted: %v", err)
	}
	// Finishing one gives the visitor room for another, without waiting for a sweep.
	for id, cer := range c.byID {
		if cer.visitor == "a" {
			c.drop(id)
			break
		}
	}
	if _, err := c.put(now, ceremony{kind: signIn, visitor: "a"}); err != nil {
		t.Errorf("after one finished: %v", err)
	}
}

func TestCeremoniesVisitorCapUntilTheSweep(t *testing.T) {
	var c ceremonies
	now := time.Unix(1_800_000_000, 0)
	for range maxCeremoniesPerVisitor {
		if _, err := c.put(now, ceremony{kind: signIn, visitor: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	// Expired, but no sweep is due yet: refused without a scan.
	expired := now.Add(ceremonyLife)
	c.purged = expired
	if _, err := c.put(expired, ceremony{kind: signIn, visitor: "a"}); !errors.Is(err, ErrVisitorBusy) {
		t.Errorf("over the cap: %v", err)
	}
	if len(c.byID) != maxCeremoniesPerVisitor {
		t.Errorf("a refused put swept the table: %d held", len(c.byID))
	}
	// Once the sweep is due, the visitor's own request runs it and gets in, even with no one
	// else signing in to trigger it.
	if _, err := c.put(expired.Add(purgeEvery), ceremony{kind: signIn, visitor: "a"}); err != nil {
		t.Errorf("after the sweep: %v", err)
	}
	if len(c.byID) != 1 || c.byVisitor["a"] != 1 {
		t.Errorf("after the sweep: %d held, %d for the visitor", len(c.byID), c.byVisitor["a"])
	}
}

func TestCeremoniesFullEvictsNearestExpiry(t *testing.T) {
	var c ceremonies
	now := time.Unix(1_800_000_000, 0)
	c.byID, c.byVisitor = map[string]ceremony{}, map[string]int{}
	c.purged = now
	for i := range maxCeremonies {
		c.byID[fmt.Sprint(i)] = ceremony{kind: signIn, expires: now.Add(time.Hour + time.Duration(i)*time.Second)}
	}
	c.byID["soon"] = ceremony{kind: signIn, expires: now.Add(time.Minute)}
	delete(c.byID, "0")
	if _, err := c.put(now, ceremony{kind: signIn}); err != nil || len(c.byID) != maxCeremonies {
		t.Fatalf("full: %v, %d held", err, len(c.byID))
	}
	if _, ok := c.byID["soon"]; ok {
		t.Error("the ceremony nearest expiry was kept")
	}
	if _, ok := c.byID["1"]; !ok {
		t.Error("a later ceremony was evicted")
	}
}

func TestCeremoniesFullPurgesExpiredFirst(t *testing.T) {
	var c ceremonies
	now := time.Unix(1_800_000_000, 0)
	c.byID, c.byVisitor = map[string]ceremony{}, map[string]int{}
	c.purged = now
	for i := range maxCeremonies {
		exp := now.Add(time.Hour)
		if i%2 == 0 {
			exp = now.Add(-time.Second)
		}
		c.byID[fmt.Sprint(i)] = ceremony{kind: signIn, expires: exp}
	}
	if _, err := c.put(now, ceremony{kind: signIn}); err != nil || len(c.byID) != maxCeremonies/2+1 {
		t.Errorf("full of half expired: %v, %d held", err, len(c.byID))
	}
	if _, ok := c.byID["1"]; !ok {
		t.Error("a live ceremony was evicted though expired ones made room")
	}
}

func TestCeremoniesPurgeExpiredWhenNotFull(t *testing.T) {
	var c ceremonies
	now := time.Unix(1_800_000_000, 0)
	for range 3 {
		if _, err := c.put(now, ceremony{kind: signIn}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.put(now.Add(ceremonyLife+purgeEvery), ceremony{kind: signIn}); err != nil || len(c.byID) != 1 {
		t.Errorf("after expiry: %v, %d held", err, len(c.byID))
	}
}

func TestLockKey(t *testing.T) {
	a := &Authenticator{}
	prf := make([]byte, 32)
	k1, err := a.lockKey(store.LockPRF, prf, []byte("one"))
	if err != nil || len(k1) != 32 {
		t.Fatalf("key: %x, %v", k1, err)
	}
	k2, _ := a.lockKey(store.LockPRF, prf, []byte("two"))
	if string(k1) == string(k2) {
		t.Error("two passkeys with one PRF output share a key")
	}
	sealed, _ := secret.Seal(k1, bound([]byte("one"), "a@example.test"), "pw")
	if _, err := secret.Open(k1, bound([]byte("one"), "b@example.test"), sealed); err == nil {
		t.Error("a sealed password opened for another account")
	}
	if _, err := a.lockKey(store.LockPRF, nil, []byte("one")); !errors.Is(err, ErrNoPRF) {
		t.Errorf("no PRF output: %v", err)
	}

	// A passkey without PRF needs POSTBOX_PASSKEY_KEY, and gets a key unlike a PRF one's.
	if _, err := a.lockKey(store.LockServer, nil, []byte("one")); !errors.Is(err, ErrNoPRF) {
		t.Errorf("no server key: %v", err)
	}
	a.serverKey = prf
	k3, err := a.lockKey(store.LockServer, nil, []byte("one"))
	if err != nil || string(k3) == string(k1) {
		t.Errorf("server key: %x, %v", k3, err)
	}
}

// A passkey sign-in that found its stored password refused takes the new one, checked like a
// password sign-in, and seals it for the passkey.
func TestNewPassword(t *testing.T) {
	a, _, _ := newFakeAuth(t)
	ctx := context.Background()
	const account = "a@example.test"
	id := []byte("credential")
	key := make([]byte, 32)
	old, _ := secret.Seal(key, bound(id, account), "old")
	p := store.Passkey{ID: id, Account: account, UserHandle: []byte("h"), Credential: []byte(`{}`), Sealed: old, Lock: store.LockPRF, CreatedAt: a.clock.Now()}
	if err := a.store.AddPasskey(ctx, p); err != nil {
		t.Fatal(err)
	}
	nonce, _ := a.pending.put(a.clock.Now(), ceremony{kind: newPassword, account: account, passkeyID: id, key: key})

	if _, err := a.NewPassword(ctx, client, nonce, "wrong"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	// An app password is refused by its form and never sealed for the passkey.
	if _, err := a.NewPassword(ctx, client, nonce, "abcd-efgh-ijkl-mnop"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("app password: %v", err)
	}
	if saved, _ := a.store.PasskeyByID(ctx, id); !bytes.Equal(saved.Sealed, old) {
		t.Fatal("a refused password changed the sealed one")
	}
	got, err := a.NewPassword(ctx, client, nonce, rightPassword)
	if err != nil || got != account {
		t.Fatalf("right password: %q, %v", got, err)
	}
	saved, _ := a.store.PasskeyByID(ctx, id)
	if pw, err := secret.Open(key, bound(id, account), saved.Sealed); err != nil || pw != rightPassword {
		t.Errorf("stored password %q, %v", pw, err)
	}
	if _, err := a.NewPassword(ctx, client, nonce, rightPassword); !errors.Is(err, ErrExpired) {
		t.Errorf("nonce reused: %v", err)
	}
	// An enrolment nonce is not a new-password one.
	enrol, _ := a.pending.put(a.clock.Now(), ceremony{kind: enrolment, account: account})
	if _, err := a.NewPassword(ctx, client, enrol, rightPassword); !errors.Is(err, ErrExpired) {
		t.Errorf("enrolment nonce: %v", err)
	}
}

func TestSignInOptions(t *testing.T) {
	a, _, _ := newFakeAuth(t)
	nonce, options, err := a.SignInOptions(client)
	if err != nil || nonce == "" {
		t.Fatal(err)
	}
	if options.Response.RelyingPartyID != "mail.example.test" || options.Response.Extensions.PRF == nil {
		t.Errorf("options: %+v", options.Response)
	}
	// Garbage for an answer fails, and counts against the throttle.
	if _, _, err := a.SignIn(context.Background(), client, nonce, []byte(`{}`), nil); !errors.Is(err, ErrUnknownPasskey) {
		t.Errorf("garbage: %v", err)
	}
	if _, _, err := a.SignIn(context.Background(), client, nonce, []byte(`{}`), nil); !errors.Is(err, ErrExpired) {
		t.Errorf("reused nonce: %v", err)
	}
}

func TestEnrolOptions(t *testing.T) {
	a, _, _ := newFakeAuth(t)
	nonce, options, err := a.EnrolOptions(context.Background(), "a@example.test")
	if err != nil || nonce == "" {
		t.Fatal(err)
	}
	sel := options.Response.AuthenticatorSelection
	if sel.ResidentKey != "required" || sel.UserVerification != "required" || options.Response.Extensions.PRF == nil {
		t.Errorf("options: %+v", options.Response)
	}
	if _, err := a.Enrol(context.Background(), "b@example.test", "pw", nonce, nil, nil); !errors.Is(err, ErrExpired) {
		t.Errorf("another account's nonce: %v", err)
	}
}

func TestPasswordSignInRequiresPasskey(t *testing.T) {
	a, _, _ := newFakeAuth(t)
	ctx := context.Background()
	const account = "a@example.test"
	if err := a.store.AddPasskey(ctx, store.Passkey{ID: []byte("k"), Account: account, UserHandle: []byte("h"), Credential: []byte(`{}`), Sealed: []byte("s"), Lock: store.LockPRF, CreatedAt: a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.RequirePasskey(ctx, account, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.PasswordSignIn(ctx, client, account, "wrong"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong password: %v", err)
	}
	if err := a.PasswordSignIn(ctx, client, account, rightPassword); !errors.Is(err, ErrPasskeyRequired) {
		t.Errorf("right password: %v", err)
	}
	// A passkey's new password is not a password sign-in.
	if err := a.CheckPassword(ctx, client, account, rightPassword); err != nil {
		t.Errorf("check: %v", err)
	}
}

// Failures of passkeys Postbox does not know count against the IP's limit, not against a shared
// account: five of them do not block a password sign-in from the same address.
func TestUnknownPasskeysDoNotBlockTheIP(t *testing.T) {
	a, _, _ := newFakeAuth(t)
	ctx := context.Background()
	for range maxPerAccountIP {
		nonce, _, err := a.SignInOptions(client)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.SignIn(ctx, client, nonce, []byte(`{}`), nil); !errors.Is(err, ErrUnknownPasskey) {
			t.Fatalf("garbage: %v", err)
		}
	}
	if err := a.CheckPassword(ctx, client, "a@example.test", rightPassword); err != nil {
		t.Errorf("password sign-in after unknown passkeys: %v", err)
	}
}

// Entering the password again is checked against the session's own; wrong ones count against
// the throttle.
func TestConfirmPassword(t *testing.T) {
	a, logins, _ := newFakeAuth(t)
	ctx := context.Background()
	const account = "a@example.test"
	if err := a.ConfirmPassword(ctx, client, account, "pw", "pw"); err != nil {
		t.Errorf("right: %v", err)
	}
	for range maxPerAccountIP {
		if err := a.ConfirmPassword(ctx, client, account, "guess", "pw"); !errors.Is(err, ErrWrongPassword) {
			t.Fatalf("wrong: %v", err)
		}
	}
	if err := a.ConfirmPassword(ctx, client, account, "pw", "pw"); !errors.Is(err, ErrThrottled) {
		t.Errorf("after five wrong: %v", err)
	}
	if n := logins.Load(); n != 0 {
		t.Errorf("asked the mail server %d times", n)
	}
}
