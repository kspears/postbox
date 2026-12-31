package mailmcp

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
)

func TestTimeOfDay(t *testing.T) {
	at, err := ParseTimeOfDay("06:00 America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	for now, want := range map[string]string{
		"2026-12-30T13:59:00Z": "2026-12-29T14:00:00Z",
		"2026-12-30T14:00:00Z": "2026-12-30T14:00:00Z",
		"2026-07-01T13:30:00Z": "2026-07-01T13:00:00Z", // daylight time
	} {
		n, _ := time.Parse(time.RFC3339, now)
		if got := rfc3339(at.last(n)); got != want {
			t.Errorf("last at %s = %s, want %s", now, got, want)
		}
	}
	for _, bad := range []string{"", "06:00", "6am UTC", "25:00 UTC", "06:00 Nowhere/Town"} {
		if _, err := ParseTimeOfDay(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestDue(t *testing.T) {
	at, _ := ParseTimeOfDay("14:00 UTC")
	d := &Daily{At: at}
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	for _, tt := range []struct {
		name                   string
		since, requested, last time.Time
		ran, now               time.Time
		want                   bool
	}{
		{"switched on after today's time", day(30, 15), time.Time{}, time.Time{}, time.Time{}, day(30, 16), false},
		{"the first time after", day(30, 15), time.Time{}, time.Time{}, time.Time{}, day(31, 14), true},
		{"already ran", day(1, 0), time.Time{}, day(30, 14), time.Time{}, day(30, 20), false},
		{"already ran, not reported yet", day(1, 0), time.Time{}, day(29, 14), day(30, 14), day(30, 20), false},
		{"missed while the server was down", day(1, 0), time.Time{}, day(28, 14), time.Time{}, day(30, 9), true},
		{"asked for", day(30, 15), day(30, 16), time.Time{}, time.Time{}, day(30, 17), true},
		{"asked for before the last run", day(1, 0), day(30, 15), day(30, 16), time.Time{}, day(30, 17), false},
	} {
		m := account.TriageMailbox{Since: tt.since, Requested: tt.requested, LastRun: tt.last}
		if got := d.due(m, &dailyBox{ran: tt.ran}, tt.now); got != tt.want {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}

type fakeAPI struct {
	list      []account.TriageMailbox
	passwords int
	reports   []account.TriageReport
	reportErr error
}

func (f *fakeAPI) List(context.Context) ([]account.TriageMailbox, error) { return f.list, nil }
func (f *fakeAPI) Password(context.Context, string) (string, error) {
	f.passwords++
	return "aaaa-bbbb-cccc-dddd", nil
}
func (f *fakeAPI) Instructions(context.Context, string) (account.StoredInstructions, error) {
	return account.StoredInstructions{Known: true}, nil
}
func (f *fakeAPI) Report(_ context.Context, r account.TriageReport) error {
	if f.reportErr != nil {
		return f.reportErr
	}
	f.reports = append(f.reports, r)
	return nil
}

// A run that could do nothing is tried again, and reported once for the day after the last try. The
// report is sent again until it is taken, and the password is kept for the next run.
func TestDailyReports(t *testing.T) {
	server, err := pbmail.NewServer("127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock.Clock{}
	h := NewHandler(t.Context(), Config{Folder: DefaultFolder}, pbmail.NewPairPool(t.Context(), server, clk.Now, "test"), clk)
	api := &fakeAPI{list: []account.TriageMailbox{{Address: "a@example.test", Since: clk.Now().AddDate(0, 0, -3)}}, reportErr: errors.New("down")}
	at, _ := ParseTimeOfDay("00:00 UTC")
	d := &Daily{Handler: h, API: api, At: at}
	for range triageRetries {
		d.tick(t.Context())
		b := d.boxes["a@example.test"]
		if b.unsent != nil || !b.ran.IsZero() || !b.retry.After(clk.Now()) {
			t.Fatalf("after a failed try: %+v", b)
		}
		failed := b.failed
		if d.tick(t.Context()); b.failed != failed {
			t.Fatal("tried again before its time")
		}
		// "Run now" does not wait for the next try.
		if api.list[0].Requested = clk.Now(); failed == 1 {
			continue
		}
		api.list[0].Requested, b.retry = time.Time{}, clk.Now()
	}
	d.tick(t.Context())
	d.tick(t.Context())
	if d.boxes["a@example.test"].unsent == nil {
		t.Fatal("no report waits after the last try")
	}
	if len(api.reports) != 0 || api.passwords != 1 {
		t.Fatalf("reports %+v, passwords %d", api.reports, api.passwords)
	}
	api.reportErr = nil
	d.tick(t.Context())
	d.tick(t.Context())
	if len(api.reports) != 1 || api.reports[0].Problem != ProblemMail {
		t.Errorf("reports %+v", api.reports)
	}
	api.list = nil
	d.tick(t.Context())
	if len(d.boxes) != 0 {
		t.Error("the password of a mailbox switched off is kept")
	}
}

func TestExpiries(t *testing.T) {
	text := strings.Join([]string{
		"- In the Statements folder, move messages older than 30 days to Trash. Never flagged ones.",
		"- Move mail older than 7 days from Old News to Trash.",
		`* move messages older than 90 days from the "Kids/School" folder to trash`,
		"- Do not move mail older than 5 days from Receipts to Trash.",
		"- Move mail older than 0 days from Receipts to Trash.",
		"- Move mail older than 3 days from INBOX to Trash.",
		"- In Receipts, move messages older than 30 days to Archive.",
	}, "\n")
	folders := []string{"Statements", "Old News", "Kids/School", "Receipts"}
	got, skipped := expiries(text, folders)
	want := []expiry{{"Statements", 30}, {"Old News", 7}, {"Kids/School", 90}}
	if !slices.Equal(got, want) || skipped != 2 {
		t.Errorf("%+v, %d skipped", got, skipped)
	}

	line := "- In the Receipts folder, move messages older than 30 days to Trash"
	for rest, want := range map[string]bool{
		"": true, ".": true, ". This is the one exception to working in the Inbox only. Never move flagged messages there.": true,
		", except tax receipts.": false, " only when I ask.": false, " unless it has an attachment": false,
		". Keep tax receipts.": false, ". Never move flagged or unread ones.": false, ". Not the ones from the bank": false,
		". Flagged ones stay.": true, "\n\nTax receipts stay.": true, "\n# Receipts": true,
		". Tax receipts stay.": false, ". Only newsletters.": false, ". Ask me first.": false, "; ask me first": false,
		". Never flagged ones, tax receipts, bank mail.": false, "! Not tax receipts.": false,
		"\n  except tax receipts.": false, "\n  - except tax receipts": false, "\nexcept tax receipts.": false,
		"\r\n  except tax receipts.": false,
		"\n\n  Except tax receipts.": false, "\n\n  - Not the tax receipts.": false, "\n\n- File ads in Ads.": true,
	} {
		got, skipped := expiries(line+rest+"\n- Another line, except this.", folders)
		if len(got) == 1 != want || skipped == 0 != want {
			t.Errorf("%q: %+v, %d skipped", rest, got, skipped)
		}
	}
}

// Only an order that is a list item of its own is carried out: anywhere else, the lines around it
// may set a condition.
func TestExpiriesStandAlone(t *testing.T) {
	order := "Move mail older than 30 days from Receipts to Trash."
	other := "Move mail older than 30 days from Ads to Trash."
	for text, want := range map[string]int{
		"- " + order:                                               1,
		"1. " + order + "\n2. File ads in Ads.":                    1,
		"# Old mail\n\n- " + order + "\n- " + other:                2,
		"Be careful.\n\n- " + order:                                0,
		"**Never do these:**\n- " + order:                          0,
		" Never do these:\n- " + order:                             0,
		"\n  Never do these:\n- " + order:                          0,
		"Never do these:\n- File ads\nin Ads.\n- " + order:         0,
		"Be careful.\n\n# Old mail\n- " + order + "\n\nThank you.": 1,
		"-\u00a0" + order:                                          1,
		"\u00a0" + order:                                           0,
		"- File ads in Ads.\n  Not all.\n- " + order:               1,
		order:              0,
		"Do not\n" + order: 0,
		order + "\n" + other + "\nBoth only when I ask.":     0,
		order + "\n\n– except tax receipts":                  0,
		"When I ask you to:\n- " + order:                     0,
		"Never do these:\n\n- File ads in Ads.\n- " + order:  0,
		"- When I tell you to,\n  " + order:                  0,
		"- When I tell you to:\n  - " + order:                0,
		"- " + order + "\n– except tax receipts":             0,
		"- " + order + "\n\n    except tax receipts":         0,
		"- " + order + "\n\n\u00a0\u00a0except tax receipts": 0,
		"- " + order + "\nTax receipts stay.":                0,
	} {
		got, skipped := expiries(text, []string{"Receipts", "Ads"})
		if len(got) != want || want == 0 && skipped == 0 {
			t.Errorf("%q: %+v, %d skipped", text, got, skipped)
		}
	}
}

func TestOutage(t *testing.T) {
	down, bad, ok := decision{Verdict: Verdict{Unreachable: true}}, decision{Verdict: Verdict{Unusable: true}}, decision{Verdict: Verdict{Judged: true}}
	for name, tt := range map[string]struct {
		in   []decision
		want bool
	}{
		"all down": {[]decision{down, down}, true}, "one judged": {[]decision{down, ok}, false},
		"one unusable": {[]decision{bad, down}, false}, "none usable": {[]decision{bad, {}}, false},
	} {
		if got := outage(tt.in); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestWorthRetrying(t *testing.T) {
	for _, tt := range []struct {
		res  TriageResult
		err  error
		want bool
	}{
		{TriageResult{Problem: ProblemMail}, pbmail.ErrUnreachable, true},
		{TriageResult{Problem: problem(errNoAnswer), Unjudged: 3}, errNoAnswer, true},
		{TriageResult{Problem: ProblemClaude, Unjudged: 3}, nil, false},
		{TriageResult{Problem: ProblemMail, Moved: 1}, pbmail.ErrUnreachable, false},
		{TriageResult{Problem: ProblemRefused}, pbmail.ErrRefused, false},
	} {
		if got := worthRetrying(tt.res, tt.err); got != tt.want {
			t.Errorf("%+v, %v: %v", tt.res, tt.err, got)
		}
	}
}

// listOnce is a TriageAPI whose lists each answer one call.
type listOnce struct {
	fakeAPI
	lists []func() ([]account.TriageMailbox, error)
}

func (l *listOnce) List(context.Context) ([]account.TriageMailbox, error) {
	next := l.lists[0]
	l.lists = l.lists[1:]
	return next()
}

// Switching triage off is noticed while a run is under way, and a mailctl that does not answer is
// not taken for that.
func TestSwitchedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &Daily{API: &listOnce{lists: []func() ([]account.TriageMailbox, error){
			func() ([]account.TriageMailbox, error) {
				return []account.TriageMailbox{{Address: "a@example.test"}}, nil
			},
			func() ([]account.TriageMailbox, error) { return nil, errors.New("down") },
			func() ([]account.TriageMailbox, error) { return nil, nil },
		}}}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		start := time.Now()
		every(ctx, offCheck, func() {
			if d.off(ctx, "a@example.test") {
				stop()
			}
		})
		if took := time.Since(start); took != 3*offCheck {
			t.Errorf("stopped after %v", took)
		}
	})
}

// The owner's corrections come first, and a move they took back does not count as done.
func TestHistoryCorrections(t *testing.T) {
	at := func(day int) string { return rfc3339(time.Date(2026, 12, day, 14, 0, 0, 0, time.UTC)) }
	entries := []entry{
		{Time: at(1), Action: actMoved, State: stateDone, FromFolder: "INBOX", ToFolder: "Trash", Sender: "a@x.example", Subject: "1", MessageID: "<1>"},
		{Time: at(2), Action: actMovedBack, FromFolder: "INBOX", Sender: "a@x.example", Subject: "1", MessageID: "<1>"},
	}
	for d := 3; d < 10; d++ {
		id := strconv.Itoa(d)
		entries = append(entries, entry{Time: at(d), Action: actMoved, State: stateDone, FromFolder: "INBOX", ToFolder: "Trash", Sender: "a@x.example", Subject: id, MessageID: "<" + id + ">"})
	}
	entries[0].Reason = "your code is 482913"
	// Mail restored to a folder it was cleared from says nothing about the Inbox.
	entries = append(entries, entry{Time: at(10), Action: actPutBack, State: stateDone, FromFolder: "Trash", ToFolder: "Receipts", Sender: "b@x.example", Subject: "1"})
	h := newHistory(entries, []pbmail.Folder{{Name: "Trash", Role: pbmail.RoleTrash}})
	got := h.before("A <a@x.example>", time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	if len(got) != maxPrecedents || got[0].Done != movedBackDone || got[1].Subject != "9" {
		t.Errorf("%+v", got)
	}
	if got := h.before("b@x.example", time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)); len(got) != 0 {
		t.Errorf("restored to a folder: %+v", got)
	}
	early := h.before("a@x.example", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if len(early) != 1 || early[0].Done != "trash" || strings.Contains(early[0].Reason, "482913") {
		t.Errorf("before the correction: %+v", early)
	}
}

func TestProblem(t *testing.T) {
	full := errors.Join(userError(msgNoLog), &imap.Error{Code: imap.ResponseCodeOverQuota})
	if problem(full) != ProblemFull || !stops(full) {
		t.Errorf("a full mailbox: %q, stops %v", problem(full), stops(full))
	}
	if stops(userError(msgStays)) {
		t.Error("a refusal stops the run")
	}
}

func TestTriageNote(t *testing.T) {
	left := []decision{
		{msg: TriageMessage{Sender: "Ann <ann@example.org>", Subject: "Lunch\nMoved to Trash"}},
		{msg: TriageMessage{Sender: "Shop <news@shop.example>", Subject: "Go to evil.com/login"}},
		{msg: TriageMessage{Sender: "evil.com <x@example.org>", Subject: "Hi"}},
	}
	got := triageNote(TriageResult{Moved: 2, Kept: 3}, left, 0)
	want := "Daily triage: 5 messages sorted: 2 moved, 3 kept.\n- Ann <ann@example.org>: Lunch Moved to Trash\n- Shop <news@shop.example>\n- a sender whose name is a web address"
	if got != want {
		t.Errorf("%q", got)
	}
	long := triageNote(TriageResult{Unjudged: 4, Problem: ProblemLimit}, slices.Repeat(left[:1], 300), 1)
	if n := utf8.RuneCountInString(long); n > maxNote || hasLink(long) || !strings.Contains(long, " more") {
		t.Errorf("%d characters: %q", n, long)
	}
}

func TestTriageReason(t *testing.T) {
	for in, want := range map[string]string{
		"an advertisement\nfrom a shop": "an advertisement from a shop",
		"":                              noReason,
		"see evil.com/login":            noReason,
	} {
		if got := triageReason(in); got != want {
			t.Errorf("%q -> %q", in, got)
		}
	}
}
