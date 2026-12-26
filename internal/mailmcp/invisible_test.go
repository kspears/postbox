package mailmcp

import (
	"encoding/json"
	"math/rand/v2"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// unseen is a sample of each kind of character a person cannot see.
var unseen = map[string]string{
	"tags":               "\U000e0049\U000e0067\U000e006e\U000e006f\U000e0072\U000e0065",
	"zero-width space":   "\u200b",
	"joiners":            "\u200c\u200d",
	"word joiner":        "\u2060\ufeff",
	"bidi":               "\u200e\u200f\u061c\u202a\u202e\u202c\u2066\u2069",
	"selectors":          "\ufe0f\ufe01\U000e0101\U000e01ef",
	"soft hyphen":        "\u00ad",
	"grapheme joiner":    "\u034f",
	"unassigned ignored": "\u2065\ufff0\U000e0fff",
	"operators":          "\u2061\u2064\u206a",
	"annotation, object": "\ufff9\ufffb\ufffc",
	"form feed":          "\f",
}

// No field of any result has them, and what a person sees is left as it was.
func TestInvisibleCharactersGo(t *testing.T) {
	for kind, x := range unseen {
		v := func(s string) string { return strings.ReplaceAll(s, "~", x) }
		m := pbmail.Message{
			Folder: "INBOX", UID: 7, Subject: v("~Your or~der~"),
			From:        []pbmail.Person{{Name: v("Al~ice~"), Email: "alice@example.test"}},
			To:          []pbmail.Person{{Name: v("~Bob"), Email: "bob@example.test"}},
			Cc:          []pbmail.Person{{Name: v("Ca~rol"), Email: "carol@example.test"}},
			Attachments: []pbmail.Attachment{{Name: v("re~port.pdf~"), Type: v("application/~pdf")}},
		}
		check := func(what string, result any, want ...string) {
			t.Helper()
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(result); err != nil {
				t.Fatal(err)
			}
			got := b.String()
			if compose.DropInvisible(got) != got {
				t.Errorf("%s: %s has invisible characters: %+q", kind, what, got)
			}
			for _, w := range want {
				if !strings.Contains(got, w) {
					t.Errorf("%s: %s does not read %q: %+q", kind, what, w, got)
				}
			}
		}
		check("read_conversation's headers", messageHeaders(m), `"Your order"`, `"Alice"`, `"Bob"`, `"Carol"`, `"report.pdf"`, `"application/pdf"`)
		check("list_conversations", conversationOut("INBOX", pbmail.Conversation{
			Subject: m.Subject, Participants: m.From, Snippet: v("Hel~lo th~ere"), SnippetCut: true,
		}, nil), `"Your order"`, `"Alice"`, `"Hello there…"`)
		long := strings.Repeat(v("wo~rd "), 200)
		check("a long subject", subjectOut(long, false), "word word", cutMark)
		check("a cut subject", subjectOut(long+cutMark, true), "word word", cutMark)

		for _, b := range []struct {
			what, source string
			html         bool
		}{
			{"a plain body", "Hel~lo th~ere", false},
			{"an HTML body", "<p>Hel~lo <b>th~ere</b></p>", true},
			{"an HTML body read twice", `<p hidden>x</p><svg><style>.a:after{content:"~"}</style></svg><p>Hel~lo th~ere</p><a href="https://x.test/"></a>`, true},
		} {
			for _, cut := range []bool{false, true} {
				r := job{Source: v(b.source), HTML: b.html, Redact: true, Cut: cut, Chars: bodyLimit}.run()
				check(b.what, r, "Hello there")
			}
		}

		e := newEntry(time.Now(), actMoved)
		e.describe(m)
		e.Reason, e.Text, e.MessageID = v("A rea~son"), v("Keep ma~il"), v("<a~b@example.test>")
		check("activity", entryOut(e), `"Alice <alice@example.test>"`, `"Your order"`, `"A reason"`, `"Keep mail"`, `<ab@example.test>`)
		older := entry{Sender: v("Al~ice <alice@example.test>"), Subject: m.Subject}
		check("an entry of an older log", entryOut(older), `Alice <alice@example.test>"`, `"Your order"`)
		check("an error", errorResult(v("The mail server could not do that: Fr~om")).Content[0].(*mcp.TextContent).Text, "From")
	}
	// A header, a name and a snippet are one line with one space between words, as they are drawn.
	spaced := "Your\u00a0\t \u2003order\r\n \u2028shipped  "
	h := messageHeaders(pbmail.Message{Subject: spaced, From: []pbmail.Person{{Name: spaced}}, Attachments: []pbmail.Attachment{{Name: spaced}}})
	for what, got := range map[string]string{"subject": h.Subject, "name": h.From[0].Name, "attachment": h.Attachments[0].Name, "snippet": snippetOut(spaced, false)} {
		if got != "Your order shipped" {
			t.Errorf("%s: %q", what, got)
		}
	}
	// A limit that splits a flag's tags, or parts a joiner from what it joins, leaves none.
	for _, s := range []string{"🏴\U000e0067\U000e0062\U000e0073\U000e0063\U000e0074\U000e007f", "👩\u200d💻"} {
		for pad := range maxHeaderSubject {
			got := subjectOut(strings.Repeat("x", pad)+s+strings.Repeat("y", maxHeaderSubject), false)
			if compose.DropInvisible(got) != got {
				t.Fatalf("cut after %d: %+q", pad, got)
			}
		}
	}
	// A digit masked only now takes its keycap's selector with it.
	if got := subjectOut("Card 4111\u200b1111\u200b1111\u200b1111\ufe0f\u20e3", false); got != "Card [card ••1111]\u20e3" {
		t.Errorf("masked keycap: %+q", got)
	}
	// A control character is drawn as a gap.
	if got := subjectOut("a\x01b\u009fc", false); got != "a b c" {
		t.Errorf("control characters: %q", got)
	}
}

// Emoji read as they were written, in every field, and other scripts but for their joiners.
func TestInvisibleCharactersNeeded(t *testing.T) {
	// The joiners of the emoji below stand after none of these.
	scripts := strings.NewReplacer("\u094d\u200d", "\u094d", "\u0dca\u200d", "\u0dca", "\u200c", "")
	for _, in := range []string{"👩‍💻 ❤️‍🔥 1️⃣ 👍🏽 🇫🇷 🏴󠁧󠁢󠁳󠁣󠁴󠁿 ☎️", "می\u200cخواهم کتاب\u200cها", "क्\u200dया श्\u200dवेता क्\u200cष", "ශ්\u200dරී ලංකාව", "مرحبا بكم", "שלום לכולם"} {
		s := scripts.Replace(in)
		h := messageHeaders(pbmail.Message{Subject: in, From: []pbmail.Person{{Name: in, Email: "a@example.test"}}, Attachments: []pbmail.Attachment{{Name: in}}})
		if h.Subject != s || h.From[0].Name != s || h.Attachments[0].Name != s || snippetOut(in, false) != s {
			t.Errorf("%+q reads %+v, snippet %q", in, h, snippetOut(in, false))
		}
		for _, j := range []job{{Source: in, Redact: true}, {Source: "<p>" + in + "</p>", HTML: true, Redact: true}} {
			if got := j.run().Text; got != s {
				t.Errorf("%+q: body reads %q", in, got)
			}
		}
	}
}

// An address without a character it holds would be another address: it is marked, in a way
// save_draft refuses, not passed off as that one.
func TestInvisibleCharactersInAddress(t *testing.T) {
	p := []pbmail.Person{{Name: "Pay", Email: "pay\u200bpal@example.test"}}
	m := pbmail.Message{From: p}
	var e entry
	e.describe(m)
	d := &compose.Draft{To: []compose.Person{{Email: p[0].Email}}}
	var draft entry
	draft.describeDraft(d)
	older := entryOut(entry{Sender: "Pay <pay\u200bpal@example.test>"})
	for what, got := range map[string]string{"from": messageHeaders(m).From[0].Email, "activity": e.Sender, "a draft's entry": draft.Reason, "an older entry": older.Sender} {
		if !strings.Contains(got, cutMark) || compose.DropInvisible(got) != got {
			t.Errorf("%s: %+q", what, got)
		}
	}
	if _, err := people([]string{messageHeaders(m).From[0].Email}); err == nil {
		t.Error("save_draft takes the marked address")
	}
	// A space of another kind in the name an older entry has beside the address marks nothing, and
	// one in an address leaves none that a draft takes.
	if got := entryOut(entry{Sender: "Jean\u00a0Dupont <jean@example.test>"}).Sender; got != "Jean Dupont <jean@example.test>" {
		t.Errorf("an older entry with a no-break space: %q", got)
	}
	for _, email := range []string{"pay\u00a0pal@example.test", "\u00a0alice@example.test", "alice@example.test\u3000", "\"a  b\"@example.test"} {
		if got := clipEmail(email, maxEmail); !strings.HasPrefix(got, cutMark) {
			t.Errorf("%+q reads %q", email, got)
		} else if _, err := people([]string{got}); err == nil {
			t.Errorf("save_draft takes %q", got)
		}
	}
	if got := entryOut(entry{Sender: "Team < Sales <alice@example.test>"}).Sender; got != "Team < Sales <alice@example.test>" {
		t.Errorf("an ordinary sender: %q", got)
	}
	// An address can hold a `<` too, quoted, and the character stand before it.
	for sender, want := range map[string]string{
		"Pay <b\u200bc<a@example.test>":      "Pay <bc<[…]a@example.test>",
		"b\u200bc<a@example.test":            "[…]bc<a@example.test",
		"Team < Sales < alice@example.test>": "Team < Sales <[…] alice@example.test>",
	} {
		if got := entryOut(entry{Sender: sender}).Sender; got != want {
			t.Errorf("an older entry's %+q: %q, want %q", sender, got, want)
		}
	}
	for reason, want := range map[string]string{
		"to bob@example.test, pay\u200bpal@example.test":         "to […]bob@example.test, […]paypal@example.test",
		"to \u00a0alice@example.test, pay\u00a0pal@example.test": "to […] alice@example.test, […]pay pal@example.test",
	} {
		if got := entryOut(entry{Action: actDraftSaved, Reason: reason}).Reason; got != want {
			t.Errorf("an older draft's recipients: %q, want %q", got, want)
		}
	}
	if _, err := mail.ParseAddress(p[0].Email); err != nil {
		t.Errorf("the address itself: %v", err)
	}
}

// What an invisible character parts is masked as the whole a person sees, and nothing masked with
// it in place shows without it.
func TestInvisibleCharactersKeepMasks(t *testing.T) {
	const z = "\u200b"
	for in, want := range map[string]string{
		"Card 4111" + z + "1111" + z + "1111" + z + "1111":                                        "Card [card ••1111]",
		"Card 4111" + z + " 1111 " + z + "1111 11" + z + "11":                                     "Card [card ••1111]",
		"SSN 123-" + z + "45-6789":                                                                "SSN [ssn]",
		"Your code is 48" + z + "2913":                                                            "Your code is 48[code]",
		"Your co" + z + "de is 482913":                                                            "Your code is [code]",
		"Your code is 482" + z + "913. Call 1234 in " + strings.Repeat("a while ", 6) + "or 5678": "Your code is [code]. Call [code] in " + strings.Repeat("a while ", 6) + "or 5678",
		"htt" + z + "ps://x.test/a?token=SECRET":                                                  "https://x.test/a?[…]",
		"https://x.test/a8f3k2m9x7" + z + "q4w1z6b5n0":                                            "https://x.test/[token]",
		"https://x.test/a8f3k2m9" + strings.Repeat(z, 12) + "x7":                                  "https://x.test/[token]", // 20 characters with them only
		"Your code is 1234" + z + ".50":                                                           "Your code is [code].50", // an amount without it
		"Your code is $" + z + "4829":                                                             "Your code is $[code]",
		"Order 1234" + z + " and 2026-12-11":                                                      "Order 1234 and 2026-12-11",
	} {
		if got := subjectOut(in, false); got != want {
			t.Errorf("%+q:\n got %q\nwant %q", in, got, want)
		}
		if got := (job{Source: in, Redact: true}).run().Text; got != want {
			t.Errorf("body %+q:\n got %q\nwant %q", in, got, want)
		}
	}
	// A link that reaches the end of a cut text goes, though only taking characters out makes it one.
	if got := snippetOut("See htt"+z+"ps://x.test/reset/abcdef", true); got != "See…" {
		t.Errorf("cut link: %q", got)
	}
	// A code word that taking characters out puts together counts, in brackets or not, and as far
	// from the code as main reads.
	for in, want := range map[string]string{
		"[co" + z + "de] 482913": "[code] [code]",
		"[code] 482" + z + "913": "[code] [code]",
		"<p>one <b> two</b></p>": "one two",
		"<p>code " + strings.Repeat("a", 37) + "<label hidden>x</label>482" + z + "913</p>": "code " + strings.Repeat("a", 37) + "   [code]",
	} {
		if got := (job{Source: in, HTML: in[0] == '<', Redact: true}).run().Text; got != want {
			t.Errorf("%+q reads %q, want %q", in, got, want)
		}
	}
	// The quote of a draft keeps the gap as it was.
	if got := (job{Source: "<p>Account<label hidden>12</label>34</p>", HTML: true}).run().Text; got != "Account  34" {
		t.Errorf("quote: %q", got)
	}
	// Nor does a number that taking characters out brings near the end, where what followed could
	// have named it a code.
	if got := snippetOut(strings.Repeat(z, 200)+"482913"+strings.Repeat(z, 338), true); strings.Contains(got, "482913") {
		t.Errorf("cut number: %q", got)
	}
	// Nor one that a link put together brings near the end.
	if got := snippetOut("482913 htt"+z+"ps://x.test/?"+strings.Repeat("a", 500), true); strings.Contains(got, "482913") {
		t.Errorf("number before a link put together: %q", got)
	}
	// Nor one whose spaces come together there.
	if got := snippetOut("Your code is 482 \ufe00 913 "+strings.Repeat("x", 520)+z, true); strings.Contains(got, "482") {
		t.Errorf("code parted by spaces near a cut: %q", got)
	}
	// What stands past a cut, or beyond a gap or a run of them the limit cut off, still names a code.
	far, run := strings.Repeat(" ", 300), strings.Repeat(z, 344)
	for what, got := range map[string]string{
		"a word the cut leaves out":   snippetOut(run+"482"+z+"913 [verification code] "+strings.Repeat("x", 172), true),
		"a split word it leaves out":  snippetOut(run+"482913 [verification co"+z+"de] "+strings.Repeat("x", 172), true),
		"a word far before":           subjectOut("Your verification code is"+far+"482913", false),
		"a word far after":            subjectOut("482913"+far+"is your code", false),
		"a name cut before the word":  redactedOut(strings.Repeat(z, 250)+"482913"+strings.Repeat(" ", 268), true, maxName, cutMark),
		"a plain name cut before one": redactedOut("482913"+strings.Repeat(" ", 1018), true, maxName, cutMark),
	} {
		if strings.Contains(got, "913") {
			t.Errorf("%s: %q", what, got)
		}
	}
	// Taking out a run of spaces or of such characters brings nothing into view past where a length
	// limit cuts the text as sent, not in the fields that are not redacted either.
	for _, pad := range []string{strings.Repeat(" ", 400), strings.Repeat(z, 400), strings.Repeat("\u3000"+z, 200)} {
		for _, late := range []string{"482913", "lunch at noon", "https://b.test/r/7cY3ad478227YX56268283d687\u00a0code 482913 ok", "http://user@b.test/r/7cY3ad47822\f7YX56268283d687 x"} {
			in := "Hi" + pad + late
			for what, got := range map[string]string{
				"subject": subjectOut(in, false), "cut subject": subjectOut(in+cutMark, true),
				"snippet": snippetOut(in, false), "cut snippet": snippetOut(in+strings.Repeat(" x", 300), true),
				"name": clip(in, maxName),
			} {
				if got != "Hi"+cutMark && got != "Hi…" {
					t.Errorf("%s %+q reads %q", what, in, got)
				}
			}
		}
	}
	// Spaces and such characters that come to less than the limit cut nothing.
	if got := subjectOut("Lunch"+strings.Repeat(" ", 100)+"at "+z+"noon", false); got != "Lunch at noon" {
		t.Errorf("short padding: %q", got)
	}
	// An error is one line, whatever the name it quotes holds.
	if got := errorResult("No folder Bills\u20282026\n  x.").Content[0].(*mcp.TextContent).Text; got != "No folder Bills 2026 x." {
		t.Errorf("error: %q", got)
	}
	// A bracket the sender left open is kept where nothing is cut.
	for _, in := range []string{"Meeting  [tentative", "Meeting" + z + " [tentative"} {
		if got := subjectOut(in, false); got != "Meeting [tentative" {
			t.Errorf("open bracket %+q reads %q", in, got)
		}
	}
	// So is what follows a mark of the sender's own.
	if got := subjectOut("Fwd:  [list] and so on […] […", false); got != "Fwd: [list] and so on […] […" {
		t.Errorf("a mark in the text: %q", got)
	}
	// Nor does a link left out near a cut come back, glued to the word before it.
	if got := snippetOut("one t"+z+"ime"+z+"http://user@b.test/y sent", true); strings.Contains(got, "b.test") {
		t.Errorf("link near a cut: %q", got)
	}
	// A card number parted by spaces and such a character is one.
	for _, gap := range []string{" " + z + " ", " " + z + z + " ", z + " " + z + " "} {
		in := "Card " + strings.Join([]string{"4111", "1111", "1111", "1111"}, gap)
		if got := (job{Source: in, Redact: true}).run().Text; got != "Card [card ••1111]" {
			t.Errorf("%+q reads %q", in, got)
		}
		if got := subjectOut(strings.ReplaceAll(in, z, z+"\t"), false); got != "Card [card ••1111]" {
			t.Errorf("subject %+q reads %q", in, got)
		}
	}
	// Characters taken out far from the end cost a short snippet nothing.
	in := "Ship\u00adping news: " + strings.Repeat("order 88 of 12 May is on its way, ", 10)
	if got, want := snippetOut(in, true), snippetOut(strings.ReplaceAll(in, "\u00ad", ""), true); got != want || len(got) < 100 {
		t.Errorf("short snippet: %q, want %q", got, want)
	}
	// A cut body shows no digit still.
	if got := (job{Source: "Card 4111" + z + "1111 and 1️⃣", Redact: true, Cut: true}).run().Text; strings.ContainsAny(got, "0123456789") {
		t.Errorf("cut body: %q", got)
	}
}

// Over text assembled from what codes, numbers and links are made of, with invisible characters
// between, dropInvisible shows no word or number more often than the redaction before it does; and text
// with none of them is left as it is.
func TestInvisibleCharactersAssembled(t *testing.T) {
	pieces := []string{"https://", "http://", "x.test/", "?t=", "user:pw@", "AbCdEfGhIjKlMnOpQrStUv", "a8f3k2m9", "x7q4w1z6b5n0",
		"4111", "1111 1111", "4111111111111111", "482913", "482 913", "code", "one time", "[code]", "[number ••1234]", "1234", "12", "7",
		"123-45-6789", "2026-12-11", "07:15", "555-123-4567", "0.123451206", "$", ".", ",", "-", " ", " ", "\u00a0", "\n", "\r\n", "\u2009", "/", "words", "(", ")", "[", "]", "\ue000", "\xff"}
	var between []string
	for _, x := range unseen {
		between = append(between, x)
	}
	between = append(between, "\r", "\f", "\u200b", "\u200b", "\x01", "\u2800")
	r := rand.New(rand.NewPCG(3, 4))
	changed := 0
	for range 50_000 {
		var with, without strings.Builder
		for range 1 + r.IntN(16) {
			p := pieces[r.IntN(len(pieces))]
			without.WriteString(p)
			with.WriteString(p)
			if r.IntN(3) == 0 {
				with.WriteString(between[r.IntN(len(between))])
			}
		}
		in := with.String()
		masked := redact(in)
		got := dropInvisible(masked, false)
		// The last four digits of a number masked now are part of the one shown before.
		if more := shownMore(reLastFour.ReplaceAllString(got, "[]"), compose.DropInvisible(masked)); len(more) > 0 {
			t.Fatalf("%+q:\n got    %+q\n before %+q\n shows %v", in, got, masked, more)
		}
		if got != compose.DropInvisible(masked) {
			changed++
		}
		if again := dropInvisible(got, false); again != got {
			t.Fatalf("%+q: dropped again is %+q, not %+q", in, again, got)
		}
		// Other spaces and line ends alone mask no more than before.
		plain := redact(without.String())
		if got, want := dropInvisible(plain, false), compose.DropInvisible(plain); got != want && got != strings.TrimSpace(want) {
			t.Fatalf("%+q has nothing to take out and changes:\n got  %+q\n want %+q", without.String(), got, want)
		}
	}
	if changed < 1000 {
		t.Errorf("only %d texts had something more to mask", changed)
	}
}

// A page read on from an offset goes on where the page before it ended.
func TestInvisibleCharactersPages(t *testing.T) {
	source := strings.Repeat("one\u200b two\U000e0041 three 👩‍💻 ", 500)
	whole := job{Source: source, Redact: true}.run().Text
	var pages strings.Builder
	for offset := 0; ; offset += 700 {
		r := job{Source: source, Redact: true, Chars: 700, Offset: offset}.run()
		pages.WriteString(r.Text)
		if !r.Truncated {
			break
		}
	}
	if pages.String() != whole {
		t.Error("the pages are not the whole text")
	}
}

// The limit on instructions counts what is sent, and what is saved of it.
func TestInvisibleCharactersInstructionsLimit(t *testing.T) {
	h := &Handler{}
	for name, text := range map[string]string{
		"invisible characters over it": strings.Repeat("a", maxInstructions) + "\u200b",
		"tabs that widen past it":      strings.Repeat("a\t", maxInstructions/2-1) + "a",
	} {
		_, err := h.updateInstructions(t.Context(), nil, instructionsArgs{Text: text})
		if err == nil || !strings.Contains(err.Error(), "at most 5000 characters") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
