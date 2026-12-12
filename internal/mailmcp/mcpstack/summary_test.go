//go:build stacktest

package mcpstack

import (
	"bytes"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

const summaryBox = "mcpsummary@example.test"

// withSubject returns the UIDs and flags of every message in folder with exactly subject.
func withSubject(t *testing.T, mailbox, folder, subject string) map[imap.UID][]imap.Flag {
	t.Helper()
	pool, acct := owner(t, mailbox)
	out := map[imap.UID][]imap.Flag{}
	err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		box, err := c.Client.Select(folder, nil).Wait()
		if err != nil || box.NumMessages == 0 {
			return err
		}
		var all imap.SeqSet
		all.AddRange(1, 0)
		msgs, err := c.Client.Fetch(all, &imap.FetchOptions{UID: true, Flags: true, Envelope: true}).Collect()
		for _, m := range msgs {
			if m.Envelope != nil && m.Envelope.Subject == subject {
				out[m.UID] = m.Flags
			}
		}
		return err
	})
	if err != nil {
		t.Fatalf("list %s: %v", folder, err)
	}
	return out
}

// bodyOf returns a plain-text message's decoded body.
func bodyOf(t *testing.T, mailbox, folder string, uid imap.UID) string {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw(t, mailbox, folder, uid)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

type summaryResult struct {
	Filed     bool `json:"filed"`
	MovedBack []struct {
		Folder string   `json:"folder"`
		UID    imap.UID `json:"uid"`
	} `json:"moved_back"`
	Message string `json:"message"`
}

// Criteria 22 and 23, but for the expiry, which TestSummaryExpiry checks after a restart.
func TestFileSummary(t *testing.T) {
	cs := connect(t, summaryBox, env(t, "MCP_SUMMARY_PW"), "198.51.100.31")
	a, _ := find(t, summaryBox, "INBOX", "Summary 1")
	b, _ := find(t, summaryBox, "INBOX", "Summary 2")
	if res := move(t, cs, []imap.UID{a, b}, "trash", "Advert"); len(res) != 2 || res[0].Result != "moved" || res[1].Result != "moved" {
		t.Fatalf("move: %+v", res)
	}
	pool, acct := owner(t, summaryBox)
	trashed, _ := find(t, summaryBox, "Trash", "Summary 2")
	if err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		if _, err := c.Client.Select("Trash", nil).Wait(); err != nil {
			return err
		}
		_, err := c.Client.Copy(imap.UIDSetNum(trashed), "INBOX").Wait()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	back, _ := find(t, summaryBox, "INBOX", "Summary 2")

	var res summaryResult
	call(t, cs, "file_summary", map[string]any{"note": "Two adverts."}, &res)
	if !res.Filed || len(res.MovedBack) != 1 || res.MovedBack[0].UID != back || res.MovedBack[0].Folder != "INBOX" {
		t.Fatalf("file_summary: %+v", res)
	}
	summaries := withSubject(t, summaryBox, "INBOX", "Cleanup summary")
	if len(summaries) != 1 {
		t.Fatalf("%d summaries in the Inbox, want 1", len(summaries))
	}
	var first imap.UID
	for uid, flags := range summaries {
		first = uid
		if slices.Contains(flags, imap.FlagSeen) {
			t.Error("the summary is marked read")
		}
	}
	body := bodyOf(t, summaryBox, "INBOX", first)
	trashSection, _, _ := strings.Cut(body[strings.Index(body, "Moved to Trash"):]+"\n\n", "\n\n")
	backSection, _, _ := strings.Cut(body[max(strings.Index(body, "You moved these back"), 0):]+"\n\n", "\n\n")
	if !strings.HasPrefix(body, "Claude's note:\n    Two adverts.\n") || strings.Count(trashSection, "Summary ") != 2 ||
		!strings.HasPrefix(backSection, "You moved these back\n") || !strings.Contains(backSection, "Summary 2") {
		t.Errorf("summary body:\n%s", body)
	}
	// A summary whose final log line was lost is settled by the next call, not summarized again.
	var filed logEntry
	for _, e := range activity(t, cs) {
		if e.Action == "summary_filed" {
			filed = e
		}
	}
	if filed.State != "done" {
		t.Fatalf("summary_filed entry: %+v", filed)
	}
	lost := fmt.Sprintf("From: test@example.test\r\nSubject: Activity log\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"+
		`{"id":%q,"time":%q,"action":"summary_filed","state":"pending"}`+"\r\n", filed.ID, filed.Time)
	if err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		_, _, err := c.AppendMessage("Claude/Activity log", []byte(lost), []imap.Flag{"$MailMCPLog", imap.FlagSeen}, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if text, _ := callText(t, cs, "file_summary", map[string]any{"note": "Again."}); !strings.Contains(text, "Nothing changed. No summary filed.") {
		t.Errorf("second file_summary: %s", text)
	}
	for _, e := range activity(t, cs) {
		if e.ID == filed.ID && e.State != "done" {
			t.Errorf("the lost summary entry is %s after file_summary, want done", e.State)
		}
	}

	// Criterion 23: a new summary sends the earlier one to the server's folder.
	c, _ := find(t, summaryBox, "INBOX", "Summary 3")
	if res := move(t, cs, []imap.UID{c}, "archive", "Receipt"); len(res) != 1 || res[0].Result != "moved" {
		t.Fatalf("move: %+v", res)
	}
	call(t, cs, "file_summary", map[string]any{"note": "One receipt."}, &res)
	inbox := withSubject(t, summaryBox, "INBOX", "Cleanup summary")
	if len(inbox) != 1 || inbox[first] != nil {
		t.Errorf("Inbox summaries: %v, want only the new one", inbox)
	}
	if len(withSubject(t, summaryBox, "Claude", "Cleanup summary")) != 1 {
		t.Error("the earlier summary is not in the server's folder")
	}
	for uid := range inbox {
		if res := move(t, cs, []imap.UID{uid}, "trash", "Done"); len(res) != 1 || res[0].Result == "moved" {
			t.Errorf("move of the summary: %+v", res)
		}
	}
	if text, isErr := callText(t, cs, "file_summary", map[string]any{"note": "See www.example.com"}); !isErr || text != "The note cannot contain a web address. Name a sender's domain as @example.com." {
		t.Errorf("note with a link: %q", text)
	}
}

// Criterion 23's expiry, run against the limited server after TestFileSummary, so that moving
// its clock disturbs no other test.
func TestSummaryExpiry(t *testing.T) {
	url := env(t, "MCP_LIMIT_URL")
	cs := connectAt(t, url, summaryBox, env(t, "MCP_SUMMARY_PW"), "198.51.100.32")
	resp, err := http.Post(url+"/test/clock", "application/json", strings.NewReader(fmt.Sprintf(`{"seconds":%d}`, 31*24*3600)))
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("advance the clock: %v %v", resp, err)
	}
	resp.Body.Close()
	var res summaryResult
	call(t, cs, "file_summary", map[string]any{"note": "Later."}, &res)
	if n := len(withSubject(t, summaryBox, "Trash", "Cleanup summary")); n < 1 {
		t.Errorf("%d summaries in Trash after 31 days, want the older one at least", n)
	}
	if n := len(withSubject(t, summaryBox, "Claude", "Cleanup summary")); n != 0 {
		t.Errorf("%d summaries left in the server's folder after 31 days", n)
	}
	// Nothing new was filed, so the newest summary stays where the owner reads it.
	if n := len(withSubject(t, summaryBox, "INBOX", "Cleanup summary")); n != 1 {
		t.Errorf("%d summaries in the Inbox, want the newest", n)
	}
}
