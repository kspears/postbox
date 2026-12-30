package mailmcp

import "testing"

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
