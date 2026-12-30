package mailmcp

import (
	"testing"
	"time"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// A sender's history holds what was known when a message arrived, and nothing later: the replay
// must not show the judge the choice it is compared with.
func TestHistory(t *testing.T) {
	at := func(h int) string { return rfc3339(time.Date(2026, 12, 20, h, 0, 0, 0, time.UTC)) }
	move := func(h int, sender, to, state string) entry {
		return entry{Action: actMoved, State: state, Time: at(h), Sender: sender, FromFolder: "INBOX", ToFolder: to, Reason: to}
	}
	folders := []pbmail.Folder{{Name: "Trash", Role: pbmail.RoleTrash}, {Name: "Receipts"}}
	h := newHistory([]entry{
		move(1, "Shop <News@shop.example>", "Trash", stateDone),
		move(2, "news@shop.example", "Receipts", stateDone),
		move(3, "news@shop.example", "Trash", stateFailed),
		{Action: actMovedBack, State: stateDone, Time: at(4), Sender: "news@shop.example"},
		move(6, "news@shop.example", "Trash", stateDone),
		move(1, "other@shop.example", "Trash", stateDone),
	}, folders)
	got := h.before("The Shop <news@shop.example>", time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC))
	want := []string{movedBackDone, "file in Receipts", "trash"}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, w := range want {
		if got[i].Done != w {
			t.Errorf("%d: %q, want %q", i, got[i].Done, w)
		}
	}
}

func TestSettleVerdict(t *testing.T) {
	yes := func(a Action, folder string, unsub bool) Verdict {
		return Verdict{Judged: true, Choice: Choice{a, folder}, Unsubscribe: unsub}
	}
	can := TriageMessage{CanUnsubscribe: true}
	for _, tt := range []struct {
		name   string
		in     Verdict
		msg    TriageMessage
		want   string
		judged bool
		unsub  bool
	}{
		{"trash and unsubscribe", yes(Trash, "", true), can, "trash", true, true},
		{"no one-click unsubscribe", yes(Trash, "", true), TriageMessage{}, "trash", true, false},
		{"junk is never unsubscribed from", yes(Junk, "", true), can, "junk", true, false},
		{"kept mail is never unsubscribed from", yes(Keep, "", true), can, "keep", true, false},
		{"a listed folder", yes(File, "Receipts", false), can, "file in Receipts", true, false},
		{"a folder not offered", yes(File, "Trash", false), can, "keep", false, false},
		{"no folder", yes(File, "", false), can, "keep", false, false},
		{"a folder with another action", yes(Trash, "Receipts", false), can, "trash", true, false},
		{"an unknown action", yes("delete", "", true), can, "keep", false, false},
		{"no answer", Verdict{Choice: Choice{Trash, ""}, Unsubscribe: true}, can, "keep", false, false},
	} {
		got := settleVerdict(tt.in, tt.msg, []string{"Receipts"})
		if got.Choice.String() != tt.want || got.Judged != tt.judged || got.Unsubscribe != tt.unsub {
			t.Errorf("%s: %+v", tt.name, got)
		}
	}
	if got := settleVerdict(Verdict{Unreachable: true}, can, nil); !got.Unreachable || got.Unusable {
		t.Errorf("an outage: %+v", got)
	}
	if got := settleVerdict(Verdict{Unusable: true}, can, nil); got.Unreachable || !got.Unusable {
		t.Errorf("an unusable answer: %+v", got)
	}
}

func TestCompared(t *testing.T) {
	keep, trash, junk, file := Choice{Action: Keep}, Choice{Action: Trash}, Choice{Action: Junk}, Choice{File, "Receipts"}
	for _, tt := range []struct {
		then, now     Choice
		agrees, loses bool
	}{
		{keep, keep, true, false}, {file, file, true, false},
		{keep, trash, false, true}, {file, junk, false, true},
		{trash, junk, false, false}, {trash, keep, false, false},
		{file, Choice{File, "Taxes"}, false, false},
	} {
		c := Compared{Then: tt.then, Now: Verdict{Judged: true, Choice: tt.now}}
		if c.Agrees() != tt.agrees || c.Loses() != tt.loses {
			t.Errorf("%v then %v: agrees %v, loses %v", tt.then, tt.now, c.Agrees(), c.Loses())
		}
	}
	if (Compared{Then: keep, Now: Verdict{Choice: keep}}).Agrees() {
		t.Error("a message with no answer counts as the same choice")
	}
}
