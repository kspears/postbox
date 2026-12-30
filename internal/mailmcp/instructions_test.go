package mailmcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
)

type fakeStore struct {
	in     account.StoredInstructions
	err    error
	copies int
}

func (f *fakeStore) Instructions(context.Context, string) (account.StoredInstructions, error) {
	return f.in, f.err
}
func (f *fakeStore) Suggest(context.Context, string, string) error { return nil }
func (f *fakeStore) Copy(context.Context, string, account.InstructionsCopy) error {
	f.copies++
	return nil
}

// With a store that knows the mailbox, no mail server is asked.
func TestInstructionsFromTheStore(t *testing.T) {
	server, err := pbmail.NewServer("127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock.Clock{}
	h := NewHandler(t.Context(), Config{Folder: DefaultFolder}, pbmail.NewPairPool(t.Context(), server, clk.Now, "test"), clk)
	changed, suggested := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	store := &fakeStore{in: account.StoredInstructions{Known: true, Text: "- Ads\u200b to Trash", Changed: changed, Suggested: suggested}}
	h.store = store
	got, err := h.getInstructions(t.Context(), &session{mailbox: "a@example.test"}, noArgs{})
	if err != nil {
		t.Fatal(err)
	}
	out := got.(map[string]any)
	if out["text"] != "- Ads to Trash" || out["changed"] != "2026-12-29T10:00:00Z" || out["pending"] != "2026-12-30T10:00:00Z" || store.copies != 0 {
		t.Errorf("%v, copies %d", out, store.copies)
	}
	store.in = account.StoredInstructions{} // unknown: the mailbox has to be read
	if _, err := h.getInstructions(t.Context(), &session{mailbox: "a@example.test"}, noArgs{}); err == nil || store.copies != 0 {
		t.Errorf("mail server down: %v, copies %d", err, store.copies)
	}
	// An older mailctl keeps none: the mailbox is read, as without one.
	store.err = account.ErrNotFound
	if _, err := h.getInstructions(t.Context(), &session{mailbox: "a@example.test"}, noArgs{}); err == nil || errors.Is(err, account.ErrNotFound) {
		t.Errorf("older mailctl: %v", err)
	}
}

func TestNotices(t *testing.T) {
	n := suggestedNotice("https://mail.example.test")
	if !strings.Contains(n.body, "\nhttps://mail.example.test/#triage\n") || !strings.Contains(n.body, "not used until you accept them") {
		t.Errorf("%s", n.body)
	}
	if n = suggestedNotice(""); strings.Contains(n.body, "://") || !strings.Contains(n.body, "Settings, Daily triage") {
		t.Errorf("%s", n.body)
	}
	n = changedNotice("https://mail.example.test", "admin@example.test", time.Date(2026, 12, 30, 21, 5, 0, 0, time.UTC))
	if !strings.HasPrefix(n.body, "admin@example.test changed the rules for sorting your mail on 30 December 2026, 21:05 UTC.") {
		t.Errorf("%s", n.body)
	}
	if !ownMessage([]imap.Flag{imap.FlagSeen, kwNotice}) || ownMessage([]imap.Flag{imap.FlagSeen}) {
		t.Error("a notice is not told from other mail")
	}
}

// Claude is told that a suggestion waits, never what it says: a message may have prompted it.
func TestSuggestionHidden(t *testing.T) {
	e := newEntry(time.Now(), actInstructionsSuggested)
	e.Text = "- Everything to Trash"
	if out := entryOut(e); out.Text != "" {
		t.Errorf("activity shows %q", out.Text)
	}
}

// A change stays to be announced until a run can reach the mailbox.
func TestTellOwner(t *testing.T) {
	server, err := pbmail.NewServer("127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock.Clock{}
	h := NewHandler(t.Context(), Config{Folder: DefaultFolder}, pbmail.NewPairPool(t.Context(), server, clk.Now, "test"), clk)
	at := func(hour int) time.Time { return time.Date(2026, 12, 30, hour, 0, 0, 0, time.UTC) }
	store := &fakeStore{in: account.StoredInstructions{Known: true, Changed: at(10), ChangedBy: "admin@example.test"}}
	h.store = store
	d, b, m := &Daily{Handler: h}, &dailyBox{}, account.TriageMailbox{Address: "a@example.test", LastRun: at(9)}
	for _, password := range []string{"", "x"} { // no password, then no mail server
		b.password = password
		d.tellOwner(t.Context(), m, b, at(11))
		m.LastRun = at(11)
		if !b.owed || !b.owedSince.Equal(at(9)) {
			t.Errorf("password %q: owed %v since %v", password, b.owed, b.owedSince)
		}
	}
	store.in.ChangedBy = account.OwnerPrefix + "a@example.test"
	if d.tellOwner(t.Context(), m, b, at(12)); b.owed {
		t.Error("still owed with nothing to tell")
	}
}

func TestStoreErrors(t *testing.T) {
	h := &Handler{}
	for _, err := range []error{account.ErrTriageOff, fmt.Errorf("%w: http://admin.internal:8081", account.ErrUnavailable)} {
		if text := h.toolError(&session{}, err); strings.Contains(text, "admin.internal") || strings.Contains(text, "mail server") {
			t.Errorf("%v: %s", err, text)
		}
	}
}
