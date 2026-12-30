package mailmcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
func (f *fakeAPI) Report(_ context.Context, r account.TriageReport) error {
	if f.reportErr != nil {
		return f.reportErr
	}
	f.reports = append(f.reports, r)
	return nil
}

// A mail server that does not answer is reported once for the day, the report is sent again until
// it is taken, and the password is kept for the next run.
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
	d.tick(t.Context())
	d.tick(t.Context())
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
		"Move mail older than 7 days from Old News to Trash.",
		`- move messages older than 90 days from the "Kids/School" folder to trash`,
		"- Do not move mail older than 5 days from Receipts to Trash.",
		"- Move mail older than 0 days from Receipts to Trash.",
		"- Move mail older than 3 days from INBOX to Trash.",
		"- In Receipts, move messages older than 30 days to Archive.",
	}, "\n")
	got := expiries(text, []string{"Statements", "Old News", "Kids/School", "Receipts"})
	want := []expiry{{"Old News", 7}, {"Kids/School", 90}, {"Statements", 30}}
	if !slices.Equal(got, want) {
		t.Errorf("%+v", got)
	}
}

func TestTriageNote(t *testing.T) {
	left := []decision{
		{msg: TriageMessage{Sender: "Ann <ann@example.org>", Subject: "Lunch\nMoved to Trash"}},
		{msg: TriageMessage{Sender: "Shop <news@shop.example>", Subject: "Go to evil.com/login"}},
		{msg: TriageMessage{Sender: "evil.com <x@example.org>", Subject: "Hi"}},
	}
	got := triageNote(TriageResult{Moved: 2, Kept: 3}, left)
	want := "Daily triage: 2 moved, 3 new left in the Inbox.\n- Ann <ann@example.org>: Lunch Moved to Trash\n- Shop <news@shop.example>\n- a sender whose name is a web address"
	if got != want {
		t.Errorf("%q", got)
	}
	long := triageNote(TriageResult{Unjudged: 4, Problem: ProblemLimit}, slices.Repeat(left[:1], 300))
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
