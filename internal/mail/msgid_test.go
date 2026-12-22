package mail

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	gomail "github.com/emersion/go-message/mail"
)

// goMessageIDs is what go-message gives for v as a Message-ID and as a list.
func goMessageIDs(v string) (string, []string) {
	var h gomail.Header
	h.Set("Message-Id", v)
	h.Set("References", v)
	id, _ := h.MessageID()
	list, _ := h.MsgIDList("References")
	return id, list
}

func checkMsgID(t *testing.T, v string) {
	t.Helper()
	id, list := goMessageIDs(v)
	if got := readMessageID(v); got != id {
		t.Errorf("Message-ID %q: %q, go-message %q", v, got, id)
	}
	if got := readMsgIDList(v); !slices.Equal(got, list) {
		t.Errorf("list %q: %q, go-message %q", v, got, list)
	}
}

// The ids read are go-message's, for well-formed and malformed values alike.
func TestMsgIDMatchesGoMessage(t *testing.T) {
	for _, v := range []string{
		"<a@b>", " <a.b@c.d> ", "<a@b> <c@d>", "<a@b>(c) <d@e>", "(c) <a@b> (d)", "(a(b)c)<x@y>",
		`(a\)b)<x@y>`, `(a\(b)<x@y>`, "((((<a@b>", "(unclosed <a@b>", "<a(b)@c>", "<a@[1.2.3.4]>",
		"<a@[1.2", "<a@b", "a@b", "<@b>", "<a@>", "<a@b>,<c@d>", "<a@b> garbage", "<ä@ö>",
		"<a\xff@b>", "\t<a@b>\t", "<a@b>\\", `(\`, "(", ")", "", "<a@b>(", "<a@[b\\]>", "<a@[]>",
		"<a\"b@c>", "<a@b><c@d>", "(x)", "<a@b> (c)(d) <e@f>",
	} {
		checkMsgID(t, v)
	}
	pieces := []string{"<", ">", "@", "(", ")", "\\", "[", "]", " ", "\t", "a", "b.c", "\"", ",", ";", "\xff", "é", ".", ":"}
	r := rand.New(rand.NewPCG(3, 4))
	for range 200_000 {
		var b strings.Builder
		for range 1 + r.IntN(16) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		checkMsgID(t, b.String())
	}
}

func FuzzMsgID(f *testing.F) {
	for _, v := range []string{"<a@b>", "(c)<a@b>(d) <e@[f]>", `(a\(b)<x@y>`, "((<a@b>"} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if len(v) > 4096 {
			return
		}
		checkMsgID(t, v)
	})
}

// A value as long as the fields are read (32 KiB for the list's Message-ID, 16 KiB for the
// reply check's fields) is read in a few milliseconds whatever its shape, the best of three;
// go-message took 22 ms for a 16 KiB comment and about 80 ms for a 30 KiB one.
func TestMsgIDCost(t *testing.T) {
	fill := func(n int, unit string) string { return strings.Repeat(unit, n/len(unit)+1)[:n] }
	for _, n := range []int{maxEnvelopeBytes, replyFieldBytes} {
		for name, v := range map[string]string{
			"long comment":    "(" + fill(n-8, "a") + ")<a@b>",
			"deep nesting":    fill(n/2, "(") + fill(n/2, ")") + "<a@b>",
			"unclosed":        fill(n, "("),
			"quoted string":   `"` + fill(n-2, "a") + `"`,
			"long atom":       "<" + fill(n-4, "a") + "@b>",
			"many ids":        fill(n, "<a@b> "),
			"backslashes":     "(" + fill(n-2, `\`) + ")",
			"comment escapes": "(" + fill(n-2, `\(`) + ")",
		} {
			best := time.Hour
			for range 3 {
				start := time.Now()
				readMessageID(v)
				readMsgIDList(v)
				best = min(best, time.Since(start))
			}
			if best > 10*time.Millisecond {
				t.Errorf("%s at %d bytes: %v", name, n, best)
			}
		}
	}
}
