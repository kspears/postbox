//go:build stacktest

package mcpstack

import (
	"context"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mailmcp"
)

// Mailbox cleanup, triage replay: what postbox-mcp's log says was done is set beside a judge's
// answers, with an app password that can neither send nor delete, and the mailbox is left as it
// was.
func TestReplay(t *testing.T) {
	const box = "mcpreplay@example.test"
	cs := connect(t, box, env(t, "MCP_REPLAY_PW"), "198.51.100.90")
	uid := func(subject string) uint32 {
		u, _ := find(t, box, "INBOX", subject)
		if u == 0 {
			t.Fatalf("no %q in the Inbox", subject)
		}
		return uint32(u)
	}
	move := func(subject, to string) moveResult {
		var out struct{ Results []moveResult }
		call(t, cs, "move", map[string]any{"folder": "INBOX", "uids": []uint32{uid(subject)}, "to": to, "reason": "test " + to}, &out)
		if len(out.Results) != 1 || out.Results[0].Result != "moved" {
			t.Fatalf("move %q: %+v", subject, out.Results)
		}
		return out.Results[0]
	}
	var done map[string]any
	call(t, cs, "create_folder", map[string]any{"name": "Receipts", "reason": "test"}, &done)
	call(t, cs, "set_flags", map[string]any{"folder": "INBOX", "uids": []uint32{uid("Replay 4")}, "flagged": true}, &done)
	move("Replay 1", "trash")
	move("Replay 2", "Receipts")
	back := move("Replay 5", "trash")
	call(t, cs, "restore", map[string]any{"entries": []string{back.ID}}, &done)
	call(t, cs, "file_summary", map[string]any{"note": "test"}, &done)

	server, err := pbmail.NewServer(env(t, "POSTBOX_IMAP_ADDR"), env(t, "POSTBOX_CA_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock.Clock{}
	h := mailmcp.NewHandler(t.Context(), mailmcp.Config{Folder: mailmcp.DefaultFolder},
		pbmail.NewPairPool(t.Context(), server, clk.Now, "postbox-triage"), clk)
	var asked mailmcp.TriageRequest
	trashAll := func(_ context.Context, req mailmcp.TriageRequest) []mailmcp.Verdict {
		asked = req
		out := make([]mailmcp.Verdict, len(req.Messages))
		for i := range out {
			out[i] = mailmcp.Verdict{Judged: true, Choice: mailmcp.Choice{Action: mailmcp.Trash}}
		}
		return out
	}
	// The log keeps whole seconds, so the last run must be a second or more after the mail arrived;
	// test.sh delivers it long before this.
	got, err := h.Replay(t.Context(), box, env(t, "MCP_REPLAY_RO_PW"), time.Now().AddDate(0, 0, -1), trashAll)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		then            string
		agrees, guarded bool
	}{
		"Replay 1": {"trash", true, false},
		"Replay 2": {"file in Receipts", false, false},
		"Replay 3": {"keep", false, false},
		"Replay 4": {"keep", true, true},   // flagged
		"Replay 5": {"keep", false, false}, // put back
	}
	if len(got.Messages) != len(want) {
		t.Errorf("%d messages compared, want %d: %+v", len(got.Messages), len(want), got.Messages)
	}
	for _, m := range got.Messages {
		w, ok := want[m.Subject]
		if !ok || m.Then.String() != w.then || m.Agrees() != w.agrees || m.Guarded != w.guarded {
			t.Errorf("%q: then %v, now %+v, guarded %v", m.Subject, m.Then, m.Now, m.Guarded)
		}
	}
	if got.Gone != 1 {
		t.Errorf("gone = %d, want 1, the message put back", got.Gone)
	}
	if len(asked.Messages) != 4 || len(asked.Folders) == 0 {
		t.Errorf("the judge was asked about %d messages with folders %v", len(asked.Messages), asked.Folders)
	}
	for _, m := range asked.Messages {
		if len(m.Earlier) != 0 || m.WrittenTo {
			t.Errorf("%q arrived before every run, yet has a history: %+v", m.Subject, m)
		}
	}
	for _, f := range asked.Folders {
		if f == "Claude" || f == "INBOX" || f == "Trash" || f == "Junk" || f == "Sent" {
			t.Errorf("%s is offered to file in", f)
		}
	}
	if u, flags := find(t, box, "INBOX", "Replay 3"); u == 0 || len(flags) != 0 {
		t.Errorf("Replay 3 changed: uid %d, flags %v", u, flags)
	}
}
