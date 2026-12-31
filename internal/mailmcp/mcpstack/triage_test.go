//go:build stacktest

package mcpstack

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mailmcp"
)

// Mailbox cleanup, daily triage: a run does what the judge chose and nothing else, judges each
// message once, tries again what went unjudged, and sums up what it did.
func TestTriage(t *testing.T) {
	const box = "mcptriage@example.test"
	pw := env(t, "MCP_TRIAGE_PW")
	pool, acct := owner(t, box)
	do := func(fn func(c *pbmail.Conn) error) {
		t.Helper()
		if err := pool.Do(t.Context(), acct, fn); err != nil {
			t.Fatal(err)
		}
	}
	server, err := pbmail.NewServer(env(t, "POSTBOX_IMAP_ADDR"), env(t, "POSTBOX_CA_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock.Clock{}
	h := mailmcp.NewHandler(t.Context(), mailmcp.Config{Folder: mailmcp.DefaultFolder, DailyLimit: 20},
		pbmail.NewPairPool(t.Context(), server, clk.Now, "postbox-mcp"), clk)
	var asked []string
	var runErr error
	run := func(judge func(subject string) mailmcp.Verdict) mailmcp.TriageResult {
		t.Helper()
		asked = nil
		res, err := h.Triage(t.Context(), box, pw, time.Now(), func(_ context.Context, req mailmcp.TriageRequest) []mailmcp.Verdict {
			var out []mailmcp.Verdict
			for _, m := range req.Messages {
				asked = append(asked, m.Subject)
				out = append(out, judge(m.Subject))
			}
			return out
		})
		if runErr = err; err != nil && res.Problem != mailmcp.ProblemClaude {
			t.Fatal(err)
		}
		return res
	}
	choose := func(a mailmcp.Action, folder, reason string) mailmcp.Verdict {
		return mailmcp.Verdict{Judged: true, Choice: mailmcp.Choice{Action: a, Folder: folder}, Reason: reason}
	}
	keepAll := func(string) mailmcp.Verdict { return choose(mailmcp.Keep, "", "") }

	// Without instructions nothing is read or done.
	if res := run(keepAll); res.Problem != mailmcp.ProblemNoInstructions || len(asked) != 0 {
		t.Fatalf("no instructions: %+v, asked %v", res, asked)
	}

	cs := connect(t, box, pw, "198.51.100.91")
	var done map[string]any
	call(t, cs, "create_folder", map[string]any{"name": "Receipts", "reason": "test"}, &done)
	call(t, cs, "update_instructions", map[string]any{"text": "- In the Receipts folder, move messages older than 30 days to Trash."}, &done)
	do(func(c *pbmail.Conn) error {
		uids, err := c.WithFlag("Claude", "$MailMCPInstructions", time.Time{}, time.Time{})
		if err != nil {
			return err
		}
		return c.SetFlag("Claude", uids, imap.FlagFlagged, true)
	})
	flagged, _ := find(t, box, "INBOX", "Triage 4")
	do(func(c *pbmail.Conn) error {
		if err := c.SetFlag("INBOX", []imap.UID{flagged}, imap.FlagFlagged, true); err != nil {
			return err
		}
		for _, m := range []struct {
			subject string
			flags   []imap.Flag
			age     int
		}{{"Old receipt", nil, 40}, {"Old flagged receipt", []imap.Flag{imap.FlagFlagged}, 40}, {"New receipt", nil, 20}} {
			raw := "From: Shop <news@shop.example>\r\nSubject: " + m.subject + "\r\n\r\nBody.\r\n"
			if _, _, err := c.AppendMessage("Receipts", []byte(raw), m.flags, time.Now().AddDate(0, 0, -m.age)); err != nil {
				return err
			}
		}
		return nil
	})

	// Claude cannot be reached: nothing is done, so that the whole run can be made again.
	if res := run(func(string) mailmcp.Verdict { return mailmcp.Verdict{Unreachable: true, Reason: "down"} }); runErr == nil || res.Problem != mailmcp.ProblemClaude || res.Moved+res.Kept != 0 {
		t.Errorf("without Claude: %+v", res)
	}
	if uid, _ := find(t, box, "Receipts", "Old receipt"); uid == 0 || len(withSubject(t, box, "INBOX", "Cleanup summary")) != 0 {
		t.Error("a run without Claude cleared old mail or filed a summary")
	}

	res := run(func(subject string) mailmcp.Verdict {
		switch subject {
		case "Triage 1":
			return choose(mailmcp.Trash, "", "an ad")
		case "Triage 2":
			return choose(mailmcp.File, "Receipts", "see evil.example.com/x")
		case "Triage 5":
			return choose(mailmcp.Junk, "", "spam")
		case "Triage 6":
			return mailmcp.Verdict{Unreachable: true, Reason: "one failed request is no outage"}
		}
		return choose(mailmcp.Keep, "", "from a person")
	})
	if want := (mailmcp.TriageResult{Moved: 4, Kept: 1, Unjudged: 1, Problem: mailmcp.ProblemClaude}); res != want {
		t.Errorf("first run: %+v, want %+v", res, want)
	}
	if want := []string{"Triage 1", "Triage 2", "Triage 3", "Triage 5", "Triage 6"}; !slices.Equal(asked, want) {
		t.Errorf("asked about %v, want %v", asked, want)
	}
	for subject, folder := range map[string]string{
		"Triage 1": "Trash", "Triage 2": "Receipts", "Triage 3": "INBOX", "Triage 4": "INBOX", "Triage 5": "Junk", "Triage 6": "INBOX",
		"Old receipt": "Trash", "Old flagged receipt": "Receipts", "New receipt": "Receipts",
	} {
		if uid, _ := find(t, box, folder, subject); uid == 0 {
			t.Errorf("%q is not in %s", subject, folder)
		}
	}
	summary := ""
	for uid := range withSubject(t, box, "INBOX", "Cleanup summary") {
		summary = bodyOf(t, box, "INBOX", uid)
	}
	for _, want := range []string{"Daily triage: 5 messages sorted: 4 moved, 1 kept.", "Triage 3", "| Triage 1 | an ad", "| Triage 2 | no reason given", "| Triage 5 | spam", "older than 30 days"} {
		if !strings.Contains(summary, want) {
			t.Errorf("the summary lacks %q:\n%s", want, summary)
		}
	}

	// The owner puts the cleared-out receipt back where it was, by hand.
	old, _ := find(t, box, "Trash", "Old receipt")
	do(func(c *pbmail.Conn) error { _, err := c.Move("Trash", []imap.UID{old}, "Receipts"); return err })

	// An answer that cannot be used is no outage: the run counts as made.
	if res := run(func(string) mailmcp.Verdict { return mailmcp.Verdict{Reason: "nonsense"} }); runErr != nil || res != (mailmcp.TriageResult{Unjudged: 1, Problem: mailmcp.ProblemClaude}) {
		t.Errorf("with no usable answer: %+v, %v", res, runErr)
	}

	// Next: only what went unjudged. The summary itself is never judged.
	if res := run(keepAll); res != (mailmcp.TriageResult{Kept: 1}) || !slices.Equal(asked, []string{"Triage 6"}) {
		t.Errorf("second run: %+v, asked %v", res, asked)
	}
	if uid, _ := find(t, box, "Receipts", "Old receipt"); uid == 0 {
		t.Error("a receipt the owner put back was cleared out again")
	}
	if run(keepAll); len(asked) != 0 {
		t.Errorf("third run asked about %v", asked)
	}
	// Mail judged unread is judged once more when it has been read, and then never again.
	uid, _ := find(t, box, "INBOX", "Triage 3")
	do(func(c *pbmail.Conn) error { return c.SetFlag("INBOX", []imap.UID{uid}, imap.FlagSeen, true) })
	if run(keepAll); !slices.Equal(asked, []string{"Triage 3"}) {
		t.Errorf("after reading Triage 3, asked about %v", asked)
	}
	if run(keepAll); len(asked) != 0 {
		t.Errorf("last run asked about %v", asked)
	}
}
