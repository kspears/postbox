package mailmcp

import (
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// cutSecret is a piece of mail text holding a secret, and the part of it that redaction must
// never show: a card's last four digits are shown in its mark, so they are left out.
type cutSecret struct{ text, hidden string }

var cutSecrets = []cutSecret{
	{"card 4539148803436467 charged", "453914880343"},
	{"card 4539 1488 0343 6467 charged", "4539 1488 0343"},
	{"card 4539-1488-0343-6467 charged", "4539-1488-0343"},
	{"card 4539\u00a01488\u00a00343\u00a06467 charged", "4539\u00a01488\u00a00343"},
	{"card 4539\u30001488\u30000343\u30006467 charged", "4539\u30001488\u30000343"},
	{"account 1234 5678 9012 3456 789 closed", "1234 5678 9012 3456"},
	{"SSN 212-67-4038 on file", "212-67-4038"},
	{"SSN 212\u00a067\u00a04038 on file", "212\u00a067\u00a0403"},
	{"use 482913 as your one-time passcode", "482913"},
	{"use 571\u00a0396 as your sign-in code", "571\u00a0396"},
	{"use 571\u3000396 as your sign-in code", "571\u3000396"},
	{"code 482913", "482913"},
	{"Your verification code is 739201 thanks", "739201"},
	{"Your OTP: 571\u00a0396.", "571\u00a0396"},
	{"[OTP] 266\u00a0491", "266\u00a0491"},
	// A code word as far after the code as it may stand: 40 bytes.
	{"use 615283 as the number to type in your passcode box", "615283"},
	{"use 8304\u00a07162 as the number to type in your sign-in box", "8304\u00a07162"},
	// Step 1's marks between a spaced code and its word bring the word within reach.
	{"use 8304\u00a07162 4111 1111 1111 1111 4012 8888 8888 1881 verification", "8304\u00a07162"},
	{"Backup codes: 4821\u00a03907\u00a05516\u00a08264", "4821\u00a03907"},
	{"sign in at https://user:REPLACE_ME@host.example/x today", "REPLACE_ME"},
	{"reset https://host.example/r/aB3dE5fG7hI9jK1lM3nO5pQ now", "aB3dE5fG7hI9jK1lM3nO5pQ"},
	{"go https://host.example/r?token=Qz8SecretVal now", "Qz8SecretVal"},
}

var cutFiller = []string{"hello there friend,", "see you at lunch.", "the quarterly report is attached",
	"thanks again", "日本語のテキストです", "\u00a0", " ", "\u3000", "and", "regards"}

// fragments are the runs of four characters of s.
func fragments(s string) []string {
	r := []rune(s)
	var out []string
	for i := 0; i+4 <= len(r); i++ {
		out = append(out, string(r[i:i+4]))
	}
	return out
}

// For every place a text can be cut, the helper shows no four characters of a secret that
// redacting the whole text hides: what it leaves at the end was judged with enough of what
// followed. Texts are assembled from secrets and filler, plain and Unicode spaced.
func TestRedactCutEveryPosition(t *testing.T) {
	r := rand.New(rand.NewPCG(11, 12))
	for range 120 {
		var b strings.Builder
		var secrets []cutSecret
		for range 4 + r.IntN(6) {
			if r.IntN(2) == 0 {
				s := cutSecrets[r.IntN(len(cutSecrets))]
				secrets = append(secrets, s)
				b.WriteString(s.text)
			} else {
				b.WriteString(cutFiller[r.IntN(len(cutFiller))])
			}
			b.WriteString([]string{" ", "\u00a0", " ", "\n"}[r.IntN(4)])
		}
		whole := b.String()
		full := redact(whole)
		var hidden []string
		for _, s := range secrets {
			for _, f := range fragments(s.hidden) {
				if !strings.Contains(full, f) { // a code word before a spaced card can show some
					hidden = append(hidden, f)
				}
			}
		}
		for i := range len(whole) + 1 {
			if i < len(whole) && !utf8.RuneStart(whole[i]) {
				continue
			}
			out := redactCut(whole[:i], true)
			for _, f := range hidden {
				if strings.Contains(out, f) {
					t.Fatalf("cut at %d of %q:\n shows %q in %q", i, whole, f, out)
				}
			}
			if !strings.HasPrefix(redact(whole[:i]), out) {
				t.Fatalf("cut at %d of %q: %q is not the start of the redacted cut text", i, whole, out)
			}
		}
	}
}

// Uncut text is redacted whole. Cut text keeps the start of its redaction that the rest could
// not change, and drops a link that reaches the end, but nothing before the link for its sake.
func TestRedactCut(t *testing.T) {
	if got := redactCut("code 482913 ok", false); got != "code [code] ok" {
		t.Errorf("uncut: %q", got)
	}
	long := strings.Repeat("word ", 60)
	got := redactCut(long+"https://user:pa55w", true)
	if strings.Contains(got, "http") || strings.Contains(got, "pa55") || utf8.RuneCountInString(got) < len(long)-cutReach-1 {
		t.Errorf("link at the end: %q", got)
	}
	jp := strings.Repeat("日本語のテキスト", 40)
	if got := redactCut(jp, true); !strings.HasPrefix(jp, got) || len(got) < len(jp)-cutReach-3 {
		t.Errorf("no spaces: %d of %d bytes", len(got), len(jp))
	}
	// A "[" the sender wrote stays when it is not at the end.
	for _, in := range []string{
		"Hi team, see item [3 on the agenda. " + strings.Repeat("word ", 100),
		"[ " + strings.Repeat("word ", 100),
	} {
		if got := redactCut(in, true); utf8.RuneCountInString(got) < len(in)-cutReach-1 {
			t.Errorf("%.30q: kept %d of %d characters", in, utf8.RuneCountInString(got), len(in))
		}
	}
	// A mark cut short at the end goes whole.
	if got := redactCut("code 1234 5678 9012 3456"+strings.Repeat(" ", cutReach-3), true); strings.Contains(got, "[") || strings.Contains(got, "123") {
		t.Errorf("mark at the end: %q", got)
	}
	// Short cut text keeps its plain words: no rule hides them, and nothing after them can.
	for in, want := range map[string]string{
		"Your weekly digest is here":             "Your weekly digest is here…",
		"Your code is 482913":                    "Your code is…",
		"Thanks!\n" + quoteOmitted + "\nSee you": "Thanks!\n" + quoteOmitted + "\nSee you…",
		"Visit https://x.test/a":                 "Visit…",
		"Totals [card ••1111] then":              "Totals…",
	} {
		if got := snippetOut(in, true); got != want {
			t.Errorf("short cut snippet %q: %q, want %q", in, got, want)
		}
	}
	// Mail that opens with a long link keeps the words before it.
	view := "View this email in your browser: https://email.example.test/view/" + strings.Repeat("a1b2c3d4e5", 80)
	if got := snippetOut(view[:snippetRead], true); got != "View this email in your browser:…" {
		t.Errorf("view in browser: %q", got)
	}
}

// What the cut's handling covers is told by the mail package, never read from the text: text a
// sender ends in "…" or "[…]" loses nothing.
func TestCutIsData(t *testing.T) {
	for _, whole := range []string{"Let me check…", "Thanks, talk soon…", "Short and complete.", "Done " + cutMark} {
		if got := snippetOut(whole, false); got != whole {
			t.Errorf("snippet %q: %q", whole, got)
		}
		if got := subjectOut(whole, false); got != whole {
			t.Errorf("subject %q: %q", whole, got)
		}
		if got := logSubject(whole, false); got != whole {
			t.Errorf("logged subject %q: %q", whole, got)
		}
	}
	// A subject the mail package cut at the header limit inside a code's sentence (see
	// TestFallbackCut for the header that gives it).
	c := pbmail.Conversation{Subject: "482913 is your" + cutMark, SubjectCut: true}
	for _, got := range []string{conversationOut("INBOX", c, nil).Subject, logSubject(c.Subject, true),
		messageHeaders(pbmail.Message{Subject: c.Subject, SubjectCut: true}).Subject} {
		if strings.Contains(got, "4829") || !strings.HasSuffix(got, cutMark) {
			t.Errorf("cut subject: %q", got)
		}
	}
	// A snippet the fetch or a damaged encoding stopped short.
	if got := snippetOut("482913", true); strings.Contains(got, "4829") {
		t.Errorf("stopped snippet: %q", got)
	}
}

// Quotes are taken out of a cut body as of any other, and what is left shows no digits: the cut
// is never cleared, whatever was taken out with it.
func TestCutReplyAboveQuote(t *testing.T) {
	body := "Sounds good, see you at 3.\n\nOn Mon, Jan 5, 2026 at 9:00 AM Bob <bob@example.test> wrote:\n> " + strings.Repeat("old text ", 30)
	cut := job{Source: body, Strip: true, Redact: true, Cut: true}.run()
	whole := job{Source: body, Strip: true, Redact: true}.run()
	if whole.Text != "Sounds good, see you at 3.\n\n"+quoteOmitted || cut.Text != "Sounds good, see you at [number].\n\n"+quoteOmitted {
		t.Errorf("cut %q, whole %q", cut.Text, whole.Text)
	}
	short := "Thanks, let's go ahead and schedule it for Tuesday.\n\nOn Mon, Jan 5, 2026 at 9:00 AM Bob <bob@example.test> wrote:\n> " + strings.Repeat("q", 150)
	if r := (job{Source: short, Strip: true, Redact: true, Cut: true}).run(); r.Text != "Thanks, let's go ahead and schedule it for Tuesday.\n\n"+quoteOmitted || !r.Quote {
		t.Errorf("short quote: %q, quote %v", r.Text, r.Quote)
	}
	outlook := "Thanks!\n\nFrom: Bob\nSent: Monday\nSubject: Re: plan\n\n" + strings.Repeat("old text ", 30)
	if r := (job{Source: outlook, Strip: true, Redact: true, Cut: true}).run(); r.Text != "Thanks!" {
		t.Errorf("outlook: %q", r.Text)
	}
	own := "> earlier\n\n" + strings.Repeat("new words ", 30) + "your code 4829"
	if r := (job{Source: own, Strip: true, Redact: true, Cut: true}).run(); strings.Contains(r.Text, "4829") || !strings.Contains(r.Text, "new words") {
		t.Errorf("reply reaching the cut: %q", r.Text)
	}
	// A code word only the quote holds does not count for the reply's numbers, as on
	// origin/main (open question 11 of the spec).
	asked := "Here it is 482913\r\n\r\n> what's the login code they sent?\r\n> Did the bank text you?"
	if r := (job{Source: asked, Strip: true, Redact: true}).run(); r.Text != "Here it is 482913\r\n\r\n"+quoteOmitted || !r.Quote {
		t.Errorf("code word in the quote: %q", r.Text)
	}
	// The text goes on after the quote the cut fell in.
	for _, src := range []string{"Ref 482913\n> earlier words here\nYour code, see above.", "Ref 482913\n> ok\nThat is your login code."} {
		for _, at := range []int{strings.Index(src, "words"), strings.Index(src, "\nThat") + 1} {
			if at <= 0 {
				continue
			}
			if r := (job{Source: src[:at], Strip: true, Redact: true, Cut: true}).run(); strings.Contains(r.Text, "4829") {
				t.Errorf("cut inside or after a quote: %q", r.Text)
			}
		}
	}
	// Stripping the quote brings the code word and the number together.
	joined := "Your code:\n> " + strings.Repeat("quoted words ", 5) + "\n482913"
	if r := (job{Source: joined, Strip: true, Redact: true}).run(); strings.Contains(r.Text, "4829") || !r.Quote {
		t.Errorf("code after a stripped quote: %q", r.Text)
	}
}

// Where text is cut before it is redacted, what shows at the end was judged with the rest
// still to come: a snippet whose code word is past its cut, an attachment name cut inside an
// SSN, a body cut inside a spaced card number.
func TestCutThenRedactSurfaces(t *testing.T) {
	pre := strings.Repeat("Hello, here is the note you asked for. ", 3)
	for _, snip := range []string{
		pre + "Enter 482913 to confirm, it is your", // the code word is past the cut
		pre + "Enter 482913 to confirm, it is your one-time passcode for the account settings page",
	} {
		c := conversationOut("INBOX", pbmail.Conversation{Snippet: snip, SnippetCut: true}, nil)
		if strings.Contains(c.Snippet, "4829") || !strings.HasSuffix(c.Snippet, "…") || utf8.RuneCountInString(c.Snippet) > maxSnippet+1 {
			t.Errorf("snippet: %q", c.Snippet)
		}
	}
	if c := conversationOut("INBOX", pbmail.Conversation{Snippet: "Short and whole"}, nil); c.Snippet != "Short and whole" {
		t.Errorf("whole snippet: %q", c.Snippet)
	}

	// A token link that redaction shrinks brings the cut's end within the name shown.
	prefix := "https://a.test/" + strings.Repeat("Ab1", 330) + " "
	name := prefix + strings.Repeat("x", maxNameRedacted-len(prefix)-9) + " 212-67-4038.pdf"
	m := messageHeaders(pbmail.Message{Attachments: []pbmail.Attachment{{Name: name}}})
	if got := m.Attachments[0].Name; strings.Contains(got, "212-6") || !strings.HasSuffix(got, cutMark) {
		t.Errorf("attachment name ends %q", got[max(0, len(got)-40):])
	}

	body := strings.Repeat("Words of the message. ", 50) + "Charged to card 4539 1488"
	r := job{Source: body, Redact: true, Cut: true}.run()
	if strings.Contains(r.Text, "4539") || strings.Contains(r.Text, "1488") {
		t.Errorf("body ends %q", r.Text[max(0, len(r.Text)-60):])
	}
	if r := (job{Source: "Charged to card 4539 1488", Redact: true}).run(); r.Text != "Charged to card 4539 1488" {
		t.Errorf("whole body: %q", r.Text)
	}
	// A long body cut inside a link loses the link, not the text before it.
	text := strings.Repeat("Words of the message. ", 100) + "Read more at https://example.test/" + strings.Repeat("path/", 200)
	if r := (job{Source: text, Redact: true, Cut: true}).run(); !strings.HasSuffix(r.Text, "Read more at") {
		t.Errorf("body cut in a link ends %q", r.Text[max(0, len(r.Text)-40):])
	}
}

// A snippet clipped to its length ends in "…" straight after a word, and never inside a mark.
func TestClipCutEnd(t *testing.T) {
	pre := strings.Repeat("a", maxSnippet-6)
	for in, want := range map[string]string{
		pre + " sched is":                          pre + " sched…",
		pre + "Card 4111 1111 1111 1111 ok":        pre + "Card…",
		strings.Repeat("a", maxSnippet-1) + " b c": strings.Repeat("a", maxSnippet-1) + "…",
	} {
		if got := snippetOut(in, false); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
	if got := clipCut("Talk at the schedule ", true, maxSnippet, "…"); got != "Talk at the schedule…" {
		t.Errorf("cut: %q", got)
	}
}

// Every display cut ends its cut mark straight after a word and never splits a mark: a
// subject, a name, a log entry's fields, as a snippet.
func TestClipDisplayCuts(t *testing.T) {
	pre := strings.Repeat("a", maxHeaderSubject-6)
	for in, want := range map[string]string{
		pre + "Card 4111 1111 1111 1111": pre + "Card" + cutMark,
		pre + " code 482913 here":        pre + " code" + cutMark,
		pre + "word   and more":          pre + "word" + cutMark,
	} {
		if got := subjectOut(in, false); got != want {
			t.Errorf("subject %q:\n got %q\nwant %q", in[len(pre):], got, want)
		}
		if got := logSubject(in, false); got != want {
			t.Errorf("log %q:\n got %q\nwant %q", in[len(pre):], got, want)
		}
	}
	if got := clip(strings.Repeat("b", maxName-2)+"  c", maxName); got != strings.Repeat("b", maxName-2)+cutMark {
		t.Errorf("name: %q", got)
	}
}

// digitRunsShownMore returns the runs of ASCII digits that got shows more times than ref does,
// marks' last fours aside. A run at the very end of got, which the cut may have split, counts as
// shown in ref when ref shows a run that starts with it.
func digitRunsShownMore(got, ref string) []string {
	got, ref = markWords.Replace(got), markWords.Replace(ref)
	runs := func(s string) map[string]int {
		n := map[string]int{}
		for _, r := range reDigitRun.FindAllString(s, -1) {
			n[r]++
		}
		return n
	}
	g, r := runs(got), runs(ref)
	tail := ""
	if m := reDigitRun.FindAllStringIndex(got, -1); len(m) > 0 && m[len(m)-1][1] == len(got) {
		tail = got[m[len(m)-1][0]:]
	}
	var more []string
	for w, c := range g {
		if c <= r[w] {
			continue
		}
		if w == tail && c == r[w]+1 && slices.ContainsFunc(reDigitRun.FindAllString(ref, -1), func(v string) bool { return strings.HasPrefix(v, w) }) {
			continue
		}
		more = append(more, w)
	}
	return more
}

var reDigitRun = regexp.MustCompile(`[0-9]+`)

// reNotWord matches what an exempt number can change in a cut body: marks, and what is not a letter.
var reNotWord = regexp.MustCompile(`\[number\]|[^\pL]`)

// checkCut fails when the redaction of text cut before more shows a run of digits that the
// redaction of the whole text hides: origin/main's, with nothing exempt, and redact's.
func checkCut(t *testing.T, text, more string) {
	t.Helper()
	for _, c := range []struct{ got, ref string }{
		{redactCut(noneExempt+text, true), mainRedact(text + more)},
		{redactCut(text, true), redact(text + more)},
	} {
		if shown := digitRunsShownMore(c.got, c.ref); len(shown) > 0 {
			t.Errorf("%q cut before %q:\n got   %q\n whole %q\n shows %v", text, more, c.got, c.ref, shown)
		}
	}
	// A cut body shows no digit, so an exempt number must change nothing in it but marks.
	words := func(s string) string { return reNotWord.ReplaceAllString(s, "") }
	if got, want := words(redactCutBody(text)), words(redactCutBody(noneExempt+text)); got != want {
		t.Errorf("%q as a cut body:\n got  %q\n want %q", text, got, want)
	}
}

// cutSeeds are texts and what followed their cut: a link or a date whose fraction runs past the
// cut, which step 1 shortens, between a number and its code word; long numbers; and the plain
// runs that redactCut keeps after the part both redactions agree on.
var cutSeeds = [][2]string{
	{"Ref 482913 https://x.test/r?" + strings.Repeat("a", 600), " is the login code"},
	{"Ref 482913 https://x.test/r?" + strings.Repeat("a", 600) + " is", " the login code"},
	{"Ref 482913 2026-12-11 07:15:37." + strings.Repeat("1", 300), " is the login code"},
	{"Ref 482913 2026-12-11 07:15:37." + strings.Repeat("1", 300) + " ", "is the login code"},
	{"Ref 482913," + strings.Repeat(strings.Repeat("1\u3000", 22)+"1,", 3), "code above"},
	{"Ref 482913 " + strings.Repeat("212-67-4038 ", 20), "code"},
	{"Your weekly digest is here", ""},
	{"Your weekly digest is here 4829", "13 is the code"},
	{"Here it is\n" + quoteOmitted + "\nand 4829", "13 code"},
	{"See https://x.test/a/b c", "ode 482913"},
	{"Ref 482913\n> ok\n", "That is your login code."},
	{"Ref 0.123456789" + strings.Repeat(".", 200), "1234"},
	{"Ref 0.123456789" + strings.Repeat(" ", 200), "1234"},
	{"Fee 0.123456789 ", "1234"},
	{"Ref 0.123456789 " + strings.Repeat("-", 528), "1234"},
	{"Call 555-123-4567 24" + strings.Repeat(" ", 300), "5678"},
	{"Call 555-123-4567 24", " 4111"},
	{"Open ftp mirror https://555-123-4567 24:hunterpw", "@h.test"},
	{"Go https://a.test/555-123-4567 24/SEGMENTabc", "D1f2G3h4"},
}

// A link that reaches the cut goes whole, though a number in it would be shown elsewhere.
func TestCutLinkWithExemptNumber(t *testing.T) {
	for in, want := range map[string]string{
		"Go https://555-123-4567 24:hunterpw":                                 "Go",
		"Go https://a.test/555-123-4567 24/SEGMENTabc":                        "Go",
		"Go https://555-123-4567 24:" + strings.Repeat("hunterpw", 80) + "@h": "Go",
	} {
		if got := redactCut(in, true); got != want {
			t.Errorf("redactCut(%.60q) = %.80q, want %q", in, got, want)
		}
		if got := redactCutBody(in); got != want {
			t.Errorf("redactCutBody(%.60q) = %.80q, want %q", in, got, want)
		}
	}
}

func TestRedactCutAgainstMain(t *testing.T) {
	for _, s := range cutSeeds {
		checkCut(t, s[0], s[1])
	}
	r := rand.New(rand.NewPCG(23, 29))
	pieces := []string{"Ref ", "482913", " ", "\u00a0", "\u3000", "https://x.test/r?", "a", "aaaaaaaaaaaaaaaaaaaa",
		"2026-12-11", " 07:15:37.", "1111111111", " code", " is the login code", "\n> quoted\n", ",", ".", "-",
		"4111 1111 1111 1111", "212-67-4038", "[code]", "words here ", "\uE000", "verification", "1234 567"}
	for range 20_000 {
		var b strings.Builder
		for range 1 + r.IntN(30) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		s := b.String()
		at := r.IntN(len(s) + 1)
		for at < len(s) && !utf8.RuneStart(s[at]) {
			at++
		}
		checkCut(t, s[:at], s[at:])
	}
}

// A number, then a bridge of what the rules shorten, skip or join (long links, user names and
// token paths, dates with long fractions, long digit runs, SSNs, words, quoted lines, brackets,
// multi-byte runs), a cut inside or after the bridge, more bridge, a code word and sometimes
// another number. Most of each text lies before the reach, so this checks what redactCut keeps
// from the agreed part, not only the plain run. U+E000 is left out: see cutReach.
func TestRedactCutBridge(t *testing.T) {
	r := rand.New(rand.NewPCG(1803, 19))
	many := func(s string, lo, hi int) string { return strings.Repeat(s, lo+r.IntN(hi-lo+1)) }
	numbers := []string{"482913", "4829", "48291357", "4 8 2 9 1 3", "482-913", "G-482913", "482913.",
		"4539 1488 0343 6467", "212-67-4038", "12345678901"}
	words := []string{" is the login code", " code", " verification", "\nYour OTP", " pin", " one-time", " 2fa", ""}
	bridge := func() string {
		switch r.IntN(13) {
		case 0:
			return " https://x.test/r?" + many("a", 1, 700)
		case 1:
			return " https://u" + many("s", 1, 300) + ":pw@h.test/p"
		case 2:
			return " https://h.test/" + many("aB3dE9", 1, 100) + "/x"
		case 3:
			return " 2026-12-11 07:15:37." + many("1", 1, 700)
		case 4:
			return " 2026-12-11"
		case 5:
			return " " + many("7", 20, 60)
		case 6:
			return " " + many("7\u3000", 20, 40)
		case 7:
			return " 212-67-4038"
		case 8:
			return " " + many("w", 1, 60)
		case 9:
			return "\n> quoted " + many("q", 0, 50) + "\n"
		case 10:
			return " [" + many("x", 0, 5) + "]"
		case 11:
			return many("é", 1, 80)
		default:
			return []string{" ", ",", ".", "\n", "\u00a0", " - ", " (", ") "}[r.IntN(8)]
		}
	}
	for range 100_000 {
		var before, after strings.Builder
		if r.IntN(2) == 0 {
			before.WriteString("Ref ")
		}
		if r.IntN(6) == 0 {
			before.WriteString(words[r.IntN(len(words))] + " ")
		}
		before.WriteString(numbers[r.IntN(len(numbers))])
		for range r.IntN(6) {
			before.WriteString(bridge())
		}
		for range r.IntN(3) {
			after.WriteString(bridge())
		}
		after.WriteString(words[r.IntN(len(words))])
		if r.IntN(3) == 0 {
			after.WriteString(" " + numbers[r.IntN(len(numbers))] + bridge())
		}
		whole, at := before.String()+after.String(), before.Len()
		if r.IntN(2) == 0 { // inside the bridge's last piece
			at -= r.IntN(min(at, 40) + 1)
		}
		for at < len(whole) && !utf8.RuneStart(whole[at]) {
			at++
		}
		checkCut(t, whole[:at], whole[at:])
		if t.Failed() {
			t.FailNow()
		}
	}
}

// The recorded limit (see cutReach): when only what follows the cut holds U+E000, origin/main
// sets no date aside and masks dates, and what joins to them, as long numbers; the cut text sets
// its dates aside and shows them. Pinned so that a change to either side is noticed.
func TestRedactCutPlaceholderAfterCut(t *testing.T) {
	words := " " + strings.Repeat("words here ", 30)
	for _, c := range []struct{ text, cut, main string }{
		{"Ref 482913 2026-12-11 07:15:37", "Ref 482913 2026-12-11 07:15:37", "Ref [number ••1107]:15:37"},
		{"2026-12-11 07:15:37", "2026-12-11 07:15:37", "[number ••1107]:15:37"},
		{"card 4539 1488 0343 6467 2026-12-11", "card [card ••6467] 2026-12-11", "card [number ••2612]-11"},
		{"code 482913 2026-12-11", "code [code] 2026-12-11", "code [number ••1211]"},
	} {
		got, ref := redactCut(c.text+words, true), mainRedact(c.text+words+"\uE000")
		if !strings.HasPrefix(got, c.cut+" words") || !strings.HasPrefix(ref, c.main+" words") {
			t.Errorf("%q:\n cut  %.60q, want %q…\n main %.60q, want %q…", c.text, got, c.cut, ref, c.main)
		}
	}
}

func FuzzRedactCut(f *testing.F) {
	for _, s := range cutSeeds {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, text, more string) {
		if len(text)+len(more) > 16<<10 {
			return
		}
		// A placeholder only past the cut is the recorded limit (see cutReach).
		if strings.Contains(more, datePlaceholder) && !strings.Contains(text, datePlaceholder) {
			return
		}
		checkCut(t, text, more)
	})
}

// The text of a cut body shows no ASCII digit, at any offset, whatever the text: what follows
// the cut, or what the conversion did not reach, could change how any number in it is read.
// Its words stay, and an uncut body is redacted as before.
func TestCutBody(t *testing.T) {
	for _, c := range []struct {
		j    job
		want string
	}{
		{job{Source: "Ref 482913\n-----Original Message-----", Strip: true}, "Ref [number]"},
		{job{Source: "Thanks, code 4417 ok\n\nFrom: Bob\nSent: Monday 9:00", Strip: true}, "Thanks, code [code] ok\n\nFrom: Bob\nSent: Monday [number]"},
		{job{Source: `<p>Card 4539 1488<span hidden> x</span> 0343 6467 charged.</p>`, HTML: true}, "Card [card] charged."},
		{job{Source: `<p>Card 4539 1488<font> x</font> 0343 6467 charged.</p>`, HTML: true}, "Card [number] x [number] charged."},
		{job{Source: `<table><tr><td>Your</td></tr><span>w</span>482913 is it</table>`, HTML: true}, "w[number] is it\nYour"},
		{job{Source: "See https://x.test/a/b?t=REPLACE_ME"}, "See"},
		{job{Source: "card 4539 1488 0343 6467 and 12345678901, ok"}, "card [card] and [number], ok"},
		{job{Source: "Total 1,234.56 on 2026-12-11 at 07:15, ref 48-29/13"}, "Total [number] on [number] at [number], ref [number]"},
	} {
		c.j.Redact, c.j.Cut = true, true
		if got := c.j.run().Text; got != c.want {
			t.Errorf("%q:\n got  %q\n want %q", c.j.Source, got, c.want)
		}
	}
	for in, want := range map[string]string{
		"card 4539 1488 0343 6467 ok": "card [card ••6467] ok",
		"code 482913":                 "code [code]",
		"Ref 482913 on 2026-12-11":    "Ref 482913 on 2026-12-11",
	} {
		if got := (job{Source: in, Redact: true}).run().Text; got != want {
			t.Errorf("uncut %q: %q, want %q", in, got, want)
		}
	}
	r := rand.New(rand.NewPCG(1901, 7))
	check := func(text string, html bool) {
		got := job{Source: text, HTML: html, Strip: true, Redact: true, Cut: true}.run().Text
		if i := strings.IndexFunc(got, func(c rune) bool { return '0' <= c && c <= '9' }); i >= 0 {
			t.Fatalf("%q shows a digit at %d: %q", text, i, got)
		}
	}
	for _, s := range slices.Concat(redactSeeds, stripThenRedactSeeds) {
		check(s, false)
		check(s, true)
	}
	for _, s := range cutSeeds {
		check(s[0], false)
	}
	for range 20_000 {
		s := strippedReply(r)
		check(s[:r.IntN(len(s)+1)], false)
		check("<p>"+strings.ReplaceAll(s, "\n", "<br>")+"</p>", true)
	}
}
