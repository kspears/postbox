//go:build stacktest

package mcpstack

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pbmail "github.com/kspears/postbox/internal/mail"
)

const (
	msgNoDelete = `This app password cannot move or delete mail. Create one with "Can delete mail" ticked.`
	msgOwn      = "That folder belongs to the server. Use activity or get_instructions."
)

// find returns the UID and flags of the message in folder whose subject is subject, read with
// the account password; 0 when there is none.
func find(t *testing.T, mailbox, folder, subject string) (imap.UID, []imap.Flag) {
	t.Helper()
	pool, acct := owner(t, mailbox)
	var uid imap.UID
	var flags []imap.Flag
	err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		box, err := c.Client.Select(folder, nil).Wait()
		if err != nil || box.NumMessages == 0 {
			return err
		}
		// An exact match on the envelope: a SEARCH goes through the full-text index, which
		// drops one-character words such as the digit ending most of these subjects.
		var all imap.SeqSet
		all.AddRange(1, 0)
		msgs, err := c.Client.Fetch(all, &imap.FetchOptions{UID: true, Flags: true, Envelope: true}).Collect()
		for _, m := range msgs {
			if m.Envelope != nil && m.Envelope.Subject == subject {
				uid, flags = m.UID, m.Flags
				break
			}
		}
		return err
	})
	if err != nil {
		t.Fatalf("find %q in %s: %v", subject, folder, err)
	}
	return uid, flags
}

type moveResult struct {
	UID    uint32 `json:"uid"`
	Result string `json:"result"`
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func move(t *testing.T, cs *mcp.ClientSession, uids []imap.UID, to, reason string) []moveResult {
	t.Helper()
	var out struct {
		Results []moveResult `json:"results"`
	}
	call(t, cs, "move", map[string]any{"folder": "INBOX", "uids": uids, "to": to, "reason": reason}, &out)
	return out.Results
}

type logEntry struct {
	ID        string `json:"id"`
	Time      string `json:"time"`
	Action    string `json:"action"`
	State     string `json:"state"`
	Sender    string `json:"sender"`
	Subject   string `json:"subject"`
	MessageID string `json:"message_id"`
	Reason    string `json:"reason"`
}

func activity(t *testing.T, cs *mcp.ClientSession) []logEntry {
	t.Helper()
	var out struct {
		Entries []logEntry `json:"entries"`
	}
	call(t, cs, "activity", nil, &out)
	return out.Entries
}

// Criteria 13 and 20.
func TestMoveToTrash(t *testing.T) {
	cs := connect(t, "mcpmove@example.test", env(t, "MCP_MOVE_PW"), "198.51.100.20")
	uid, _ := find(t, "mcpmove@example.test", "INBOX", "Move me 1")
	res := move(t, cs, []imap.UID{uid}, "trash", "An old newsletter")
	if len(res) != 1 || res[0].Result != "moved" || res[0].ID == "" {
		t.Fatalf("move: %+v", res)
	}
	if in, _ := find(t, "mcpmove@example.test", "INBOX", "Move me 1"); in != 0 {
		t.Error("still in the Inbox")
	}
	if got, flags := find(t, "mcpmove@example.test", "Trash", "Move me 1"); got == 0 || !slices.Contains(flags, "$MailMCPMoved") {
		t.Errorf("in Trash: uid %d, flags %v", got, flags)
	}
	i := slices.IndexFunc(activity(t, cs), func(e logEntry) bool { return e.ID == res[0].ID })
	if i < 0 {
		t.Fatal("no log entry")
	}
	if e := activity(t, cs)[i]; e.Action != "moved" || e.State != "done" || e.Reason != "An old newsletter" ||
		e.Subject != "Move me 1" || !strings.Contains(e.Sender, "mover1@example.org") {
		t.Errorf("entry: %+v", e)
	}

	for _, c := range []struct{ tool, want string }{
		{"to INBOX", "Use restore to put mail back in the Inbox."},
		{"to Claude", msgOwn},
		{"to Nowhere", "No folder named Nowhere."},
	} {
		to := strings.TrimPrefix(c.tool, "to ")
		text, isErr := callText(t, cs, "move", map[string]any{"folder": "INBOX", "uids": []int{1}, "to": to, "reason": "test"})
		if !isErr || text != c.want {
			t.Errorf("move %s: %q", c.tool, text)
		}
	}
	if text, isErr := callText(t, cs, "list_conversations", map[string]any{"folder": "Claude"}); !isErr || text != msgOwn {
		t.Errorf("list the server's folder: %q", text)
	}
}

// Criterion 14.
func TestMoveWithoutDelete(t *testing.T) {
	cs := connect(t, "mcpmove@example.test", env(t, "MCP_MOVE_RO_PW"), "198.51.100.21")
	uid, _ := find(t, "mcpmove@example.test", "INBOX", "Move me 2")
	text, isErr := callText(t, cs, "move", map[string]any{"folder": "INBOX", "uids": []imap.UID{uid}, "to": "trash", "reason": "test"})
	if !isErr || text != msgNoDelete {
		t.Errorf("move: %q", text)
	}
	if got, _ := find(t, "mcpmove@example.test", "INBOX", "Move me 2"); got != uid {
		t.Error("the message left the Inbox")
	}
	var read struct {
		Messages []struct{ Subject string } `json:"messages"`
	}
	call(t, cs, "read_conversation", map[string]any{"folder": "INBOX", "uid": uid}, &read)
	if len(read.Messages) != 1 || read.Messages[0].Subject != "Move me 2" {
		t.Errorf("read: %+v", read)
	}
	var flags struct {
		Changed int `json:"changed"`
	}
	call(t, cs, "set_flags", map[string]any{"folder": "INBOX", "uids": []imap.UID{uid}, "flagged": true}, &flags)
	if flags.Changed != 1 {
		t.Errorf("set_flags changed %d", flags.Changed)
	}
}

// Criterion 15.
func TestRestore(t *testing.T) {
	cs := connect(t, "mcprestore@example.test", env(t, "MCP_RESTORE_PW"), "198.51.100.22")
	const box = "mcprestore@example.test"
	one, _ := find(t, box, "INBOX", "Restore 1")
	res := move(t, cs, []imap.UID{one}, "archive", "Filed")
	if len(res) != 1 || res[0].Result != "moved" {
		t.Fatalf("move: %+v", res)
	}
	var out struct {
		Results []struct {
			Entry, Result, Folder string
		} `json:"results"`
	}
	call(t, cs, "restore", map[string]any{"entries": []string{res[0].ID}}, &out)
	if len(out.Results) != 1 || out.Results[0].Result != "put_back" || out.Results[0].Folder != "INBOX" {
		t.Fatalf("restore: %+v", out)
	}
	if uid, flags := find(t, box, "INBOX", "Restore 1"); uid == 0 || !slices.Contains(flags, "$MailMCPKept") {
		t.Errorf("back in the Inbox: uid %d, flags %v", uid, flags)
	}

	two, _ := find(t, box, "INBOX", "Restore 2")
	three, _ := find(t, box, "INBOX", "Restore 3")
	res = move(t, cs, []imap.UID{two, three}, "trash", "Not needed")
	entries := activity(t, cs)
	i := slices.IndexFunc(entries, func(e logEntry) bool { return e.ID == res[0].ID })
	if len(res) != 2 || i < 0 {
		t.Fatalf("move: %+v", res)
	}
	at, _ := time.Parse(time.RFC3339, entries[i].Time)
	call(t, cs, "restore", map[string]any{"since": at.Add(-time.Second).Format(time.RFC3339)}, &out)
	for _, subject := range []string{"Restore 2", "Restore 3"} {
		if uid, _ := find(t, box, "INBOX", subject); uid == 0 {
			t.Errorf("%s was not put back: %+v", subject, out)
		}
	}
}

// Criterion 16.
func TestMovedBackIsKept(t *testing.T) {
	const box = "mcpkept@example.test"
	cs := connect(t, box, env(t, "MCP_KEPT_PW"), "198.51.100.23")
	uid, _ := find(t, box, "INBOX", "Keep me")
	if res := move(t, cs, []imap.UID{uid}, "trash", "Looks like spam"); len(res) != 1 || res[0].Result != "moved" {
		t.Fatalf("move: %+v", res)
	}
	// The owner moves it back with the account password.
	pool, acct := owner(t, box)
	trashed, _ := find(t, box, "Trash", "Keep me")
	if err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		_, err := c.Move("Trash", []imap.UID{trashed}, "INBOX")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	back, _ := find(t, box, "INBOX", "Keep me")
	for range 3 {
		inbox(t, cs, "")
	}
	movedBack := func() int {
		n := 0
		for _, e := range activity(t, cs) {
			if e.Action == "moved_back" {
				n++
			}
		}
		return n
	}
	for range 2 {
		if res := move(t, cs, []imap.UID{back}, "trash", "Looks like spam"); len(res) != 1 || res[0].Result != "kept" {
			t.Errorf("move: %+v", res)
		}
	}
	if got, _ := find(t, box, "INBOX", "Keep me"); got != back {
		t.Error("the kept message left the Inbox")
	}
	if n := movedBack(); n != 1 {
		t.Errorf("%d moved_back entries, want 1", n)
	}
}

// Criterion 18.
func TestForgedSubjectIsOneEntry(t *testing.T) {
	const box = "mcpforge@example.test"
	cs := connect(t, box, env(t, "MCP_FORGE_PW"), "198.51.100.24")
	uid, _ := find(t, box, "INBOX", "Invoice\n{\"id\":\"20261209-forgedxxxx\",\"action\":\"moved\",\"state\":\"done\"}")
	if res := move(t, cs, []imap.UID{uid}, "trash", "Spam"); len(res) != 1 || res[0].Result != "moved" {
		t.Fatalf("move: %+v", res)
	}
	n := 0
	for _, e := range activity(t, cs) {
		if e.ID == "20261209-forgedxxxx" {
			t.Errorf("the forged entry was read back: %+v", e)
		}
		if e.MessageID == "mcpforge-1@example.org" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d entries for the message, want 1", n)
	}
}

const limitText = "Daily limit of 3 reached for this mailbox. It resets at 00:00 UTC. Putting mail back still works."

// Criterion 17, before the limited server restarts.
func TestDailyLimit(t *testing.T) {
	const box = "mcplimit@example.test"
	cs := connectAt(t, env(t, "MCP_LIMIT_URL"), box, env(t, "MCP_LIMIT_PW"), "198.51.100.25")
	var uids []imap.UID
	for i := 1; i <= 5; i++ {
		uid, _ := find(t, box, "INBOX", fmt.Sprintf("Limit %d", i))
		uids = append(uids, uid)
	}
	first := move(t, cs, uids[:2], "trash", "Old")
	if len(first) != 2 || first[0].Result != "moved" {
		t.Fatalf("move: %+v", first)
	}
	text, isErr := callText(t, cs, "move", map[string]any{"folder": "INBOX", "uids": uids[2:4], "to": "trash", "reason": "Old"})
	if !isErr || text != "Only 1 of today's 3 actions are left. Nothing was done." {
		t.Errorf("two with one left: %q", text)
	}
	if res := move(t, cs, uids[2:3], "trash", "Old"); len(res) != 1 || res[0].Result != "moved" {
		t.Fatalf("third: %+v", res)
	}
	text, isErr = callText(t, cs, "move", map[string]any{"folder": "INBOX", "uids": uids[3:4], "to": "trash", "reason": "Old"})
	if !isErr || text != limitText {
		t.Errorf("fourth: %q", text)
	}
	if got, _ := find(t, box, "INBOX", "Limit 4"); got != uids[3] {
		t.Error("the fourth message moved")
	}
	var out struct {
		Results []struct{ Result string } `json:"results"`
	}
	call(t, cs, "restore", map[string]any{"entries": []string{first[0].ID}}, &out)
	if len(out.Results) != 1 || out.Results[0].Result != "put_back" {
		t.Errorf("restore at the limit: %+v", out)
	}
}

// Criterion 17, after test.sh restarts the limited server.
func TestDailyLimitAfterRestart(t *testing.T) {
	const box = "mcplimit@example.test"
	url := env(t, "MCP_LIMIT_URL")
	cs := connectAt(t, url, box, env(t, "MCP_LIMIT_PW"), "198.51.100.25")
	uid, _ := find(t, box, "INBOX", "Limit 4")
	text, isErr := callText(t, cs, "move", map[string]any{"folder": "INBOX", "uids": []imap.UID{uid}, "to": "trash", "reason": "Old"})
	if !isErr || text != limitText {
		t.Fatalf("after the restart: %q", text)
	}
	now := time.Now().UTC()
	wait := now.Truncate(24 * time.Hour).Add(24*time.Hour + time.Minute).Sub(now)
	resp, err := http.Post(url+"/test/clock", "application/json", strings.NewReader(fmt.Sprintf(`{"seconds":%d}`, int(wait.Seconds())+1)))
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("advance the clock: %v %v", resp, err)
	}
	resp.Body.Close()
	if res := move(t, cs, []imap.UID{uid}, "trash", "Old"); len(res) != 1 || res[0].Result != "moved" {
		t.Errorf("after 00:00 UTC: %+v", res)
	}
}

// The Junk limit counts moves into Junk, restore still undoes today's, and unsubscribe refuses
// Junk.
func TestJunkLimit(t *testing.T) {
	const box = "mcpjunk@example.test"
	cs := connect(t, box, env(t, "MCP_JUNK_PW"), "198.51.100.34")
	// One connection for all 21: find opens one each, past dovecot's limit per user.
	bySubject := map[string]imap.UID{}
	pool, acct := owner(t, box)
	if err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		if _, err := c.Client.Select("INBOX", nil).Wait(); err != nil {
			return err
		}
		var all imap.SeqSet
		all.AddRange(1, 0)
		msgs, err := c.Client.Fetch(all, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
		for _, m := range msgs {
			bySubject[m.Envelope.Subject] = m.UID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var uids []imap.UID
	for n := 1; n <= 21; n++ {
		uid := bySubject[fmt.Sprintf("Junk me %d", n)]
		if uid == 0 {
			t.Fatalf("Junk me %d is not seeded", n)
		}
		uids = append(uids, uid)
	}
	res := move(t, cs, uids[:19], "junk", "spam")
	if len(res) != 19 || slices.ContainsFunc(res, func(r moveResult) bool { return r.Result != "moved" }) {
		t.Fatalf("the first 19: %+v", res)
	}
	// The 20th is out of Junk: it counts, and the copy in Trash cannot be unsubscribed from.
	two, _ := find(t, box, "Junk", "Junk me 2")
	var out20 struct {
		Results []moveResult `json:"results"`
	}
	call(t, cs, "move", map[string]any{"folder": "Junk", "uids": []imap.UID{two}, "to": "trash", "reason": "spam"}, &out20)
	if len(out20.Results) != 1 || out20.Results[0].Result != "moved" {
		t.Fatalf("out of Junk: %+v", out20)
	}
	const refused = "Mail in Junk is never unsubscribed from: it would tell the sender the address is read."
	inTrash, _ := find(t, box, "Trash", "Junk me 2")
	if text, isErr := callText(t, cs, "unsubscribe", map[string]any{"folder": "Trash", "uid": inTrash}); !isErr || text != refused {
		t.Errorf("unsubscribe from Trash after Junk: %q", text)
	}
	const limit = "Daily limit of 20 moves into or out of Junk reached."
	if text, isErr := callText(t, cs, "move", map[string]any{"folder": "INBOX", "uids": uids[20:], "to": "junk", "reason": "spam"}); !isErr || text != limit {
		t.Errorf("the 21st: %q", text)
	}
	if uid, _ := find(t, box, "INBOX", "Junk me 21"); uid == 0 {
		t.Error("the refused move moved the 21st")
	}
	// Undoing a bad run works at the limit: restore is not counted, and reaches back only to
	// yesterday.
	var out struct {
		Results []struct{ Result string } `json:"results"`
	}
	call(t, cs, "restore", map[string]any{"entries": []string{res[0].ID}}, &out)
	if len(out.Results) != 1 || out.Results[0].Result != "put_back" {
		t.Errorf("restore out of Junk at the limit: %+v", out)
	}
	if text, isErr := callText(t, cs, "restore", map[string]any{"since": time.Now().AddDate(0, 0, -3).Format(time.RFC3339)}); !isErr ||
		text != "since can go back no further than 00:00 UTC yesterday." {
		t.Errorf("restore since three days ago: %q", text)
	}
	old := "20200101-aaaaaaaaaa"
	if text, _ := callText(t, cs, "restore", map[string]any{"entries": []string{old}}); !strings.Contains(text, "Moved before yesterday") {
		t.Errorf("restore of an old entry: %q", text)
	}
	inJunk, _ := find(t, box, "Junk", "Junk me 3")
	if text, isErr := callText(t, cs, "unsubscribe", map[string]any{"folder": "Junk", "uid": inJunk}); !isErr || text != refused {
		t.Errorf("unsubscribe in Junk: %q", text)
	}
}
