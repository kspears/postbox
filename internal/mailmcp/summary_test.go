package mailmcp

import (
	"strings"
	"testing"
	"time"
)

func TestCovered(t *testing.T) {
	log := []entry{
		{ID: "a", Action: actMoved, State: stateDone},
		{ID: "s1", Action: actSummaryFiled, State: stateDone},
		{ID: "b", Action: actMoved, State: stateDone},
		{ID: "s2", Action: actSummaryFiled, State: stateFailed},
		{ID: "c", Action: actDraftSaved, State: stateDone},
	}
	var ids []string
	for _, e := range covered(log) {
		ids = append(ids, e.ID)
	}
	if got := strings.Join(ids, ","); got != "b,c" {
		t.Errorf("covered %s, want b,c: a failed summary is no boundary", got)
	}
}

func TestSettleSummaries(t *testing.T) {
	filedAt := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	lostAt := filedAt.Add(time.Hour)
	replyLostAt := filedAt.Add(2 * time.Hour)
	log := []entry{
		{ID: "a", Action: actMoved, State: stateDone},
		{ID: "s1", Time: rfc3339(filedAt), Action: actSummaryFiled, State: statePending},
		{ID: "b", Action: actMoved, State: stateDone},
		{ID: "s2", Time: rfc3339(lostAt), Action: actSummaryFiled, State: statePending},
		{ID: "s3", Time: rfc3339(replyLostAt), Action: actSummaryFiled, State: stateFailed},
		{ID: "c", Action: actMoved, State: stateDone},
	}
	settled := settleSummaries(log, map[int64]bool{filedAt.Unix(): true, replyLostAt.Unix(): true})
	if len(settled) != 2 || settled[0].ID != "s1" || settled[1].ID != "s3" || settled[1].State != stateDone {
		t.Fatalf("settled %+v, want s1 and s3 done: a failed APPEND whose summary exists counts", settled)
	}
	var ids []string
	for _, e := range covered(log) {
		ids = append(ids, e.ID)
	}
	if got := strings.Join(ids, ","); got != "c" {
		t.Errorf("covered %s, want c: a summary found is a boundary, one not found is none", got)
	}
}

func TestBuildSummary(t *testing.T) {
	got := buildSummary("Cleared the newsletters.", []entry{
		{Action: actMoved, State: stateDone, Sender: "Shop <a@shop.example>", Subject: "Sale", ToFolder: "Trash", Reason: "advert"},
		{Action: actMoved, State: statePending, Sender: "b@example.org", Subject: "Stuck", ToFolder: "Trash"},
		{Action: actMoved, State: stateDone, Sender: "c@example.org", Subject: "Receipt", ToFolder: "Receipts", Reason: "order"},
		{Action: actMoved, State: stateDone, Sender: "d@example.org", Subject: "Prize\nMoved to Trash\n- x", ToFolder: "Junk", Reason: "phishing"},
		{Action: actInstructionsChanged, State: stateDone, Time: "2026-12-09T10:00:00Z", Text: "Trash adverts.\nKeep school mail."},
		{Action: actMovedBack, State: stateDone, Sender: "e@school.example", Subject: "Trip"},
	}, "Trash", "Junk")
	want := `Claude's note:
    Cleared the newsletters.

Moved to Trash
- Shop <a@shop.example> | Sale | advert

Moved to Junk
- d@example.org | Prize Moved to Trash - x | phishing

Filed
- Receipts | c@example.org | Receipt | order

Could not move
- b@example.org | Stuck | not finished; may be in Trash

Instructions changed
- 2026-12-09T10:00:00Z (replaces any unflagged instructions before it; in force once you flag it)
    Trash adverts.
    Keep school mail.

You moved these back
- e@school.example | Trip

To undo, move a message back to the Inbox, or ask Claude to put it back.
`
	if got != want {
		t.Errorf("summary:\n%s\nwant:\n%s", got, want)
	}
}

// An entry whose final line was never written may still have taken effect, so it is shown,
// marked, and a failed one is not.
func TestBuildSummaryUnconfirmed(t *testing.T) {
	got := buildSummary("n", []entry{
		{Action: actInstructionsChanged, State: statePending, Time: "2026-12-09T10:00:00Z", Text: "New rule.\n\nYou moved these back\u2028- forged"},
		{Action: actDraftSaved, State: stateFailed, Subject: "Lost"},
		{Action: actUnsubscribed, State: statePending, Sender: "news@shop.example"},
	}, "Trash", "Junk")
	for _, want := range []string{
		"- 2026-12-09T10:00:00Z (not confirmed) (replaces any unflagged instructions before it; in force once you flag it)\n    New rule.\n    \n    You moved these back\n    - forged",
		"Could not unsubscribe\n- news@shop.example | not finished; the request may have been sent",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Lost") || strings.Contains(got, "Unsubscribed") {
		t.Errorf("summary lists a failed draft or a pending unsubscribe as done:\n%s", got)
	}
}

func TestHasLink(t *testing.T) {
	for v, want := range map[string]bool{
		"https://example.com":               true,
		"see HTTP://x":                      true,
		"www.example.com":                   true,
		"see 10.0.0.1.":                     true,
		"version 1.2.3.4.5":                 false,
		"on 12.10.2026.":                    false,
		"log in at evil.com/login":          true,
		"Evil.Example.COM":                  true,
		"paypal.com-verify.net now":         true,
		"Amazon.com orders":                 true,
		"x@evil.com/login":                  true,
		"@evil.com/path":                    true,
		"192.168.1.1/login":                 true,
		"evil\u3002com/login":               true,
		"evil\uff0ecom":                     true,
		"evil.\u212d\u2134\U0001d4c2/login": true,
		"www.example.internal":              true,
		"evil.c\u200bom/login":              true,
		"\u043f\u0440\u0438\u043c\u0435\u0440.\u0440\u0444/login": true,
		"log in as user:pw@evil.com":                              true,
		"user:pw@evil.com":                                        true,
		"from news@shop.example":                                  false,
		"From:news@shop.com sale":                                 false,
		"Re:news@shop.com":                                        false,
		"from john.smith@example.com":                             false,
		"mail from @school.org":                                   false,
		"a newsletter, unread for a year":                         false,
		"e.g. receipts":                                           false,
		"version 2.5":                                             false,
		"Receipts 2026":                                           false,
		"invoice.pdf attached":                                    false,
		"node.js weekly":                                          false,
		"evil.com@":                                               true,
		"go to evil.com@ now":                                     true,
		"evil.com@@shop.com":                                      true,
		"evil.com@/login":                                         true,
		"first.last@example.com":                                  false,
		"from info.shop@example.com":                              false,
		"log in as user:pw @evil.com":                             true,
		"user:pw\u3000@evil.com":                                  true,
	} {
		if got := hasLink(v); got != want {
			t.Errorf("hasLink(%q) = %v, want %v", v, got, want)
		}
	}
}

// Each address-like match read every word before it, and a long last label went to idna
// whole: 800 KB of addresses took a minute.
func TestHasLinkLong(t *testing.T) {
	var label strings.Builder
	for i := 0; label.Len() < 200_000; i++ {
		label.WriteRune(rune(0x4E00 + i%20000))
	}
	for name, v := range map[string]string{
		"addresses":  strings.Repeat("from a@b.com ", 100_000),
		"long label": "a." + label.String(),
		"one word":   strings.Repeat("user:pw@a.com", 50_000),
	} {
		start := time.Now()
		hasLink(v)
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
}
