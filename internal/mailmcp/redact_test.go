package mailmcp

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRedact(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Your verification code is 482913.", "Your verification code is [code]."},
		{"482 913 is your sign-in code", "[code] is your sign-in code"},
		{"Use 7731 to log in", "Use [code] to log in"},
		{"Card 4111 1111 1111 1111 was charged", "Card [card ••1111] was charged"},
		{"Card 4111-1111-1111-1111", "Card [card ••1111]"},
		{"SSN 123-45-6789 on file", "SSN [ssn] on file"},
		{"Account 000123456789 is overdrawn", "Account [number ••6789] is overdrawn"},
		{"Reset: https://bank.example.com/reset?token=abc123&u=9#x.", "Reset: https://bank.example.com/reset?[…]."},
		{"https://ex.com/magic/aB3dE5fG7hI9jK1lM3nO5pQ/go", "https://ex.com/magic/[token]/go"},
		{"Plain https://example.com/blog/how-to-garden-in-winter stays", "Plain https://example.com/blog/how-to-garden-in-winter stays"},
		// Not secrets.
		{"Call 555-123-4567 or 1-800-555-0100", "Call 555-123-4567 or 1-800-555-0100"},
		{"Mail to Springfield 62704-1234", "Mail to Springfield 62704-1234"},
		{"Your code expires in 2027", "Your code expires in 2027"},
		{"Order 4821 shipped on 2026-12-11", "Order 4821 shipped on 2026-12-11"},
		{"Total $1,234.56", "Total $1,234.56"},
		{"If this wasn't you, call 1-800-555-1234 to secure your login.", "If this wasn't you, call 1-800-555-1234 to secure your login."},
		{"Sign-in help: (800) 555-1234 or 800.555.1234", "Sign-in help: (800) 555-1234 or 800.555.1234"},
		{"Security deposit: $1500.00 due", "Security deposit: $1500.00 due"},
		{"Security deposit of 1500.00 USD", "Security deposit of 1500.00 USD"},
		{"Login address: 1 Main St, Springfield 62704-1234", "Login address: 1 Main St, Springfield 62704-1234"},
		{"Your PIN is 4821, keep it safe", "Your PIN is [code], keep it safe"},
		{"https://user:hunter2@example.com/x", "https://[…]@example.com/x"},
		{"Your login link: https://example.com/magic/AbCdEfGhIjKlMnOpQrStUv", "Your login link: https://example.com/magic/[token]"},
		{"https://example.com/Products/MensRunningShoesBlueEdition", "https://example.com/Products/MensRunningShoesBlueEdition"},
		{"https://example.com/wiki/NASA_JPL_Mars_Rover_News_Today", "https://example.com/wiki/NASA_JPL_Mars_Rover_News_Today"},
		{"Your backup codes: 12345678,23456789,34567890", "Your backup codes: [code],[code],[code]"},
		{"Your backup codes: 1234.5678 and 2345.6789", "Your backup codes: [code].[code] and [code].[code]"},
		{"Security deposit: 1,500 due", "Security deposit: 1,500 due"},
		{"Your secure link to Claude is here | 2026-12-11 07:15:37", "Your secure link to Claude is here | 2026-12-11 07:15:37"},
		{"Updated 2026-12-11 7:15 PM", "Updated 2026-12-11 7:15 PM"},
		{"Qty 1 2026-12-11", "Qty 1 2026-12-11"},
		{"Date: 11-12-2026 07:15", "Date: 11-12-2026 07:15"},
		{"Security alert 2026-12-11 07:15:37.123456+00:00", "Security alert 2026-12-11 07:15:37.123456+00:00"},
		{"Your code 2026-12-11 07:15 is 482913", "Your code 2026-12-11 07:15 is [code]"},
		{"Account 2026-12-11 07:15 000123456789", "Account 2026-12-11 07:15 [number ••6789]"},
		{"Account 2026-13-45 12", "Account [number ••4512]"},
		{"Account 5544-2012-01-15-9876", "Account [number ••9876]"},
		{"Ref 12-11-10-2026-4455", "Ref [number ••4455]"},
		{"Odd \uE000 2026-12-11 07 text", "Odd \uE000 [number ••1107] text"},
		// A query ends at white space, < or >, through brackets, parentheses and quotes; one that
		// closes around the link is given back.
		{`Go https://h.example/in?t=SE"CRETxyz now`, "Go https://h.example/in?[…] now"},
		{`Go "https://h.example/in?t=S3CRETxyz" now`, `Go "https://h.example/in?[…]" now`},
		{`Go https://x.example/a"1?token=S3CRETxyz now`, `Go https://x.example/a"1?[…] now`},
		{"Reset https://h.example/reset?user[email]=a&user[token]=S3CRETxyz now", "Reset https://h.example/reset?[…] now"},
		{"Go https://h.example/in?next=(home)&token=S3CRETxyz now", "Go https://h.example/in?[…] now"},
		{"Go https://h.example/in#t='S3CRETxyz' now", "Go https://h.example/in?[…] now"},
		{`<a href="https://h.example/in?t=S3CRETxyz">`, `<a href="https://h.example/in?[…]">`},
		{"(see https://h.example/in?t=S3CRETxyz)", "(see https://h.example/in?[…])"},
		{"[https://h.example/in?t=S3CRETxyz].", "[https://h.example/in?[…]]."},
		{"(see https://h.example/page) and [https://h.example/b]", "(see https://h.example/page) and [https://h.example/b]"},
		{"'https://h.example/page', then", "'https://h.example/page', then"},
		{"Go https://x.example/a[1]?token=S3CRETxyz now", "Go https://x.example/a[1]?[…] now"},
		{"Go https://x.example/a(1)?token=S3CRETxyz now", "Go https://x.example/a(1)?[…] now"},
		{"Go https://x.example/a'1?token=S3CRETxyz now", "Go https://x.example/a'1?[…] now"},
		{"Go https://x.example/a(?token=S3CRETxyz now", "Go https://x.example/a(?[…] now"},
		{"See https://wiki.example/wiki/Foo_(bar)?x=S3CRETxyz now", "See https://wiki.example/wiki/Foo_(bar)?[…] now"},
		{"Go https://x.example/a]1#t=S3CRETxyz now", "Go https://x.example/a]1?[…] now"},
		// After a closed link, "?" and a word is taken for a query: hiding the word is accepted.
		{"(see https://a.test/x)?really", "(see https://a.test/x)?[…]"},
		{"(see https://a.test/x)? Really", "(see https://a.test/x)? Really"},
		{"[see](https://h.example/page)", "[see](https://h.example/page)"},
		// Unicode spaces separate digits as a space does.
		{"Your verification code is 482\u00a0913.", "Your verification code is [code]."},
		{"Card 4111\u202f1111\u202f1111\u202f1111 was charged", "Card [card ••1111] was charged"},
		{"Account 0001\u20072345\u20076789 is overdrawn", "Account [number ••6789] is overdrawn"},
		{"Call 555\u00a0123\u00a04567 today", "Call 555\u00a0123\u00a04567 today"},
		// origin/main masks the last group near a code word; the second step then takes the
		// rest for a code.
		{"Call 555\u00a0123\u00a04567 to log in", "Call [code]\u00a0[code] to log in"},
		// A mark of the second step shows no digits the text did not show together.
		{"Ref 123-4567\u00a0482 913", "Ref [number]"},
		// origin/main's rules run first on the text as written, where its \s and spaces do not
		// take a no-break space: what they hid stays hidden.
		{"Your backup codes: 1234\u00a05678\u00a09012", "Your backup codes: [code]\u00a0[code]\u00a0[code]"},
		{"https://a.test/x?t=1\u00a0SECRET now", "https://a.test/x?[…] now"},
		{"https://a.test/x?pin=1234\u00a05678", "https://a.test/x?[…]"},
		{"https://a.test/AbCd\u00a0EfGhIjKlMnOpQrStUv", "https://a.test/[token]"},
		{"Card 4111\u00a01111\u00a01111\u00a01111", "Card [card ••1111]"},
		{"Code\u3000482\u3000913", "Code\u3000[code]"},
		// A [code] mark the first step wrote names no code for the second.
		{"Your code 4829-1300 is here; for anything else call 555\u00a0123", "Your code [code]-[code] is here; for anything else call 555\u00a0123"},
		{"555-123-4567one-time4829-1300•", "555-123-4567one-time4829-1300•"},
		// A code word a sender wrote in brackets still names a code.
		{"[OTP] 123\u00a0456", "[OTP] [code]"},
		{"[OTP]\u00a0123\u00a0456", "[OTP]\u00a0[code]"},
		{"Your [PIN]: 123\u00a0456", "Your [PIN]: [code]"},
	}
	for _, c := range cases {
		if got := redact(c.in); got != c.want {
			t.Errorf("redact(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestRedactKeepsMaskedDigits(t *testing.T) {
	// A card's last four next to a code word must not be masked a second time.
	got := redact("Security alert: card 4111111111111111 used")
	if got != "Security alert: card [card ••1111] used" {
		t.Errorf("got %q", got)
	}
}

func TestStripQuoted(t *testing.T) {
	gmail := "Sounds good, see you then.\n\nOn Thu, Dec 11, 2026 at 9:00 AM Sam Lee <sam@example.com>\nwrote:\n\n> Lunch at noon?\n>\n> Sam"
	got, ok := stripQuoted(gmail)
	if !ok || got != "Sounds good, see you then.\n\n"+quoteOmitted {
		t.Errorf("gmail: %v %q", ok, got)
	}

	inline := "> Can you do Friday?\nYes, after 2.\n> And the budget?\nStill waiting on finance."
	got, ok = stripQuoted(inline)
	want := quoteOmitted + "\nYes, after 2.\n" + quoteOmitted + "\nStill waiting on finance."
	if !ok || got != want {
		t.Errorf("inline: %v %q", ok, got)
	}

	outlook := "Approved.\n\nFrom: Pat Doe <pat@example.com>\nSent: Thursday, December 11, 2026 9:00 AM\nTo: Kevin\nSubject: Budget\n\nPlease approve the attached."
	got, ok = stripQuoted(outlook)
	if !ok || got != "Approved." {
		t.Errorf("outlook: %v %q", ok, got)
	}

	original := "Thanks!\n-----Original Message-----\nFrom: a@example.com\nold text"
	if got, ok = stripQuoted(original); !ok || got != "Thanks!" {
		t.Errorf("original: %v %q", ok, got)
	}

	// A bare forward has no text of its own above the header block, so it keeps it.
	forward := "From: Pat Doe <pat@example.com>\nDate: Thu, 11 Dec 2026\nSubject: Budget\n\nPlease approve."
	if got, ok = stripQuoted(forward); ok || got != forward {
		t.Errorf("forward: %v %q", ok, got)
	}

	plain := "No quotes here.\nJust text."
	if got, ok = stripQuoted(plain); ok || got != plain {
		t.Errorf("plain: %v %q", ok, got)
	}
}

func TestStripQuotedHTMLBlockquote(t *testing.T) {
	html := `<div>Works for me.</div><div class="gmail_quote"><div>On Thu, Sam wrote:</div><blockquote class="gmail_quote"><div>Lunch at noon?</div></blockquote></div>`
	text, _ := bodyText(html, true)
	got, ok := stripQuoted(text)
	if !ok || strings.Contains(got, "Lunch") || !strings.HasPrefix(got, "Works for me.") {
		t.Errorf("html: %v %q", ok, got)
	}
}

// redactCodes compared every short number with every code word and every kept amount, so a
// long body of codes and amounts took quadratic time: 256 KiB took 0.4 s, 1 MiB 6 s and 4 MiB
// minutes. Four times the text must take well under sixteen times as long, on any machine.
func TestRedactLong(t *testing.T) {
	const unit = "code 1234 $5.00 call 555-123-4567 "
	var took [2]time.Duration
	for i, size := range []int{256 << 10, 1 << 20} {
		in := strings.Repeat(unit, size/len(unit))
		start := time.Now()
		got := redact(in)
		took[i] = time.Since(start)
		if !strings.HasPrefix(got, "code [code] $5.00 call 555-123-4567 code [code]") {
			t.Errorf("got %q", got[:80])
		}
	}
	if took[1] > 8*took[0] {
		t.Errorf("256 KiB took %v, 1 MiB %v", took[0], took[1])
	}
	// A link ending in a long run of punctuation, each mark moved to the sentence one at a time.
	in := "https://h.example/x?t=1" + strings.Repeat(")", 1<<20)
	start := time.Now()
	got := redact(in)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("link: took %v", d)
	}
	if want := "https://h.example/x?[…]" + strings.Repeat(")", 1<<20); got != want {
		t.Errorf("link: got %q…", got[:40])
	}
}

// Links one after another, with no space between, are each a link, credentials and query
// redacted in each.
func TestRedactJoinedLinks(t *testing.T) {
	for in, hidden := range map[string][]string{
		"[https://example.test](https://user:hunterpw@other.test/x)":               {"hunterpw"},
		"see https://example.test/a,https://user:hunterpw@other.test/x":            {"hunterpw"},
		"https://a.example.test/x?t=1https://u:hunter2pw@b.example.test/?c=SECRET": {"hunter2pw", "SECRET"},
		"(https://example.test/a?t=SECRET1)https://u:hunter3pw@c.example.test":     {"SECRET1", "hunter3pw"},
	} {
		got := redact(in)
		for _, h := range hidden {
			if strings.Contains(got, h) {
				t.Errorf("%q: %q shows %q", in, got, h)
			}
		}
	}
}

// mainHid holds inputs with what origin/main's redact made of them, recorded from origin/main.
var mainHid = []struct{ in, main string }{
	{"[https://example.test](https://user:hunterpw@other.test/x)", "[https://example.test](https://[…]@other.test/x)"},
	{"see https://example.test/a,https://user:hunterpw@other.test/x", "see https://example.test/a,https://user:hunterpw@other.test/x"},
	{"Reset: https://bank.example.test/reset?token=abc123&u=9#x.", "Reset: https://bank.example.test/reset?[…]."},
	{"https://user:hunterpw@example.test/x", "https://[…]@example.test/x"},
	{"(https://example.test/a?t=SECRET1)", "(https://example.test/a?[…])"},
	{"[link](https://example.test/a?t=SECRET2)", "[link](https://example.test/a?[…])"},
	{"<https://example.test/a?t=SECRET3>", "\u003chttps://example.test/a?[…]\u003e"},
	{"\"https://example.test/a?t=SECRET4\"", "\"https://example.test/a?[…]\""},
	{"'https://example.test/a?t=SECRET5'", "'https://example.test/a?[…]'"},
	{"https://example.test/a?t=SE\"CRET6", "https://example.test/a?[…]\"CRET6"},
	{"https://example.test/a?t=SE'CRET7", "https://example.test/a?[…]'CRET7"},
	{"https://example.test/a(b)?t=SECRET8", "https://example.test/a(b)?t=SECRET8"},
	{"https://example.test/magic/aB3dE5fG7hI9jK1lM3nO5pQ/go", "https://example.test/magic/[token]/go"},
	{"https://a.example.test/?next=https://b.example.test/?token=SECRET9", "https://a.example.test/?[…]"},
	{"HTTPS://USER:hunter2pw@EXAMPLE.TEST/X", "HTTPS://[…]@EXAMPLE.TEST/X"},
	{"go https://example.test/a.https://u:hunter3pw@b.example.test/", "go https://example.test/a.https://u:hunter3pw@b.example.test/"},
	{"https://example.test/x#frag=SECRET10 and https://u:hunter4pw@c.example.test", "https://example.test/x?[…] and https://[…]@c.example.test"},
	{"http://example.test/a?b=1http://u:hunter5pw@d.example.test/?c=SECRET11", "http://example.test/a?[…]"},
	{"Your login link: https://example.test/magic/AbCdEfGhIjKlMnOpQrStUv", "Your login link: https://example.test/magic/[token]"},
	{"Plain https://example.test/blog/how-to-garden-in-winter stays", "Plain https://example.test/blog/how-to-garden-in-winter stays"},
	// Links directly after "?", "&", "=" and "#".
	{"https://redirect.example/?https://target.example/path&ticket=PRIVATE1", "https://redirect.example/?[…]"},
	{"https://track.example.com/click?https://bank.example.com/acct/4471/statement/name", "https://track.example.com/click?[…]"},
	{"https://a.test/x?https://b.test/path?ticket=PRIVATE2", "https://a.test/x?[…]"},
	{"https://a.test/x?q=1,https://user:hunter6pw@b.test/y?t=SECRET12", "https://a.test/x?[…]"},
	{"https://a.test/x?u=https://b.test/inner/PRIVATE3", "https://a.test/x?[…]"},
	{"https://a.test/x?a=1&https://b.test/inner/PRIVATE4", "https://a.test/x?[…]"},
	{"https://a.test/x?a=1&u=https://b.test/inner/PRIVATE5", "https://a.test/x?[…]"},
	{"https://a.test/x#https://b.test/inner/PRIVATE6", "https://a.test/x?[…]"},
	{"https://a.test/x#u=https://b.test/inner/PRIVATE7", "https://a.test/x?[…]"},
	{"https://a.test/x=https://b.test/inner?t=PRIVATE8", "https://a.test/x=https://b.test/inner?[…]"},
	{"https://a.test/x&https://b.test/inner?t=PRIVATE9", "https://a.test/x\u0026https://b.test/inner?[…]"},
	{"see https://a.test/x?https://b.test/inner/PRIVATE10.", "see https://a.test/x?[…]."},
	{"(https://a.test/x?https://b.test/inner/PRIVATE11)", "(https://a.test/x?[…])"},
	{"https://a.test/x?https://user:hunter7pw@b.test/", "https://a.test/x?[…]"},
	{"https://a.test/x/?https://b.test/?https://c.test/PRIVATE12", "https://a.test/x/?[…]"},
}

// Nothing origin/main's redact hid is shown now: for each input, every run of letters and
// digits its output left out is left out still.
func TestRedactKeepsWhatMainHid(t *testing.T) {
	word := regexp.MustCompile(`[A-Za-z0-9]+`)
	for _, r := range mainHid {
		got := redact(r.in)
		for _, w := range word.FindAllString(r.in, -1) {
			if !strings.Contains(r.main, w) && strings.Contains(got, w) {
				t.Errorf("%q: main hid %q, now %q", r.in, w, got)
			}
		}
	}
}

// redactSeeds are the inputs earlier rounds found redacted wrongly, one way or the other.
var redactSeeds = []string{
	"[https://example.test/magic/AbCdEfGhIjKlMnOpQrStUv][reset-link]",
	"see (https://x.example/reset/AbCdEfGhIjKlMnOpQrStUv).Next",
	`https://x.example/r/AbCdEfGhIjKlMnOpQrStUv"x.y`,
	"[Reset](https://ex.example/r/AbCdEfGhIjKlMnOpQrStUv)-now",
	`"https://example.test/r/a8f3k2m9x7q4w1z6b5n0"-then`,
	"(https://example.test/r/a8f3k2m9x7q4w1z6b5n0)-then",
	"[https://example.test/r/a8f3k2m9x7q4w1z6b5n0](reset_link)",
	"[a](https://user:hunterpw@b.example/x)",
	"see https://example.test/a,https://user:hunterpw@other.test/x",
	"https://redirect.example/?https://target.example/path&ticket=PRIVATE1",
	`https://example.test/a?t=SE"CRET6`,
	"https://bank.example/reset?user[email]=a@example.test&user[token]=SECRET13",
	"https://a.test/x?q=1,https://user:hunter6pw@b.test/y?t=SECRET12",
	"https://a.example/AbCdEfGhIjKlMnOpQrStK.?]''",
	"http:///000000000000000000A!#0",
	"http:///00AAAAAAAAaAaAaAaAaA.#o",
	`Go https://x.example/a"1?token=S3CRETxyz now`,
	"Go https://x.example/a[1]?token=S3CRETxyz now",
	"Go https://x.example/a(1)?token=S3CRETxyz now",
	"Go https://x.example/a'1?token=S3CRETxyz now",
	"Go https://x.example/a(?token=S3CRETxyz now",
	"See https://wiki.example/wiki/Foo_(bar)?x=S3CRETxyz now",
	"https://x.example/a(1)#t=S3CRETxyz",
	"https://x.example/a(1)https://user:hunterpw@b.example/y?t=S3CRETxyz",
	`https://x.example/AbCdEfGhIjKlMnOpQrStUv"x?t=S3CRETxyz`,
	"(see https://a.test/x)?really",
	// Hidden by a later rule on origin/main, from text a link step hiding more removed.
	"Confirm: https://shop.test/c?f[otp]=1 482913",
	"https://a.test/x(1)?code 482913",
	`https://a.test/r?id="12345 6789012`,
	`"https://a.test/x"?t=12345 6789012`,
	"https://a.test/x?q=[code] 482913",
	"https://a.test/x?d=(2026-01-15) 1234567890",
	"https://shop.test/a(b)?pin 482913",
	"482913\u00a04111 1111 1111 111177",
	"Verify: https://shop.test/c?otp=1 482913",
	"Your one\u00a0time code: 482913",
	// Joined links whose first path segment is a token.
	"https://a.test/report-123456789012345,https://user:hunterpw@b.test/y",
	"https://a.test/AbCdEfGhIjKlMnOpQrStUv,https://user:hunterpw@b.test/y",
	"https://a.test/plain,https://user:hunterpw@b.test/y",
	"https://a.test/a8f3k2m9x7q4w1z6b5n0/https://user:hunterpw@b.test/y",
	strings.Repeat("x", 285) + " card 4111 1111 1111 1111 ok",
	strings.Repeat("(https://a.test/x)", 50),
	strings.Repeat("http://a(", 40),
	strings.Repeat("http://a[", 40) + "?x",
}

// markWords are the words of the marks redact writes, which are not the mail's.
var markWords = strings.NewReplacer("[token]", "[]", "[code]", "[]", "[ssn]", "[]", "[card ••", "[••", "[number ••", "[••",
	"[card]", "[]", "[number]", "[]")

var reWord = regexp.MustCompile(`[\p{L}\p{N}]+`)

// shownMore returns the runs of letters and digits that got shows more times than ref does.
// Counting, not looking for each word, catches a word hidden in one place and shown in
// another, and a hidden word that is part of a shown one.
func shownMore(got, ref string) []string {
	count := map[string]int{}
	for _, w := range reWord.FindAllString(markWords.Replace(ref), -1) {
		count[w]++
	}
	var more []string
	for _, w := range reWord.FindAllString(markWords.Replace(got), -1) {
		if count[w]--; count[w] < 0 {
			more = append(more, w)
		}
	}
	return more
}

// unicodeSpaced returns in with every plain space made a no-break space, and made an
// ideographic space, when it has one.
func unicodeSpaced(in string) []string {
	if !strings.Contains(in, " ") {
		return nil
	}
	return []string{strings.ReplaceAll(in, " ", "\u00a0"), strings.ReplaceAll(in, " ", "\u3000")}
}

// redactShapes are the link, code, number and credential shapes the proofs sent through both
// servers, with their no-break and ideographic space forms.
func redactShapes(t testing.TB) []string {
	raw, err := os.ReadFile("testdata/redact-shapes.json")
	if err != nil {
		t.Fatal(err)
	}
	var shapes []string
	if err := json.Unmarshal(raw, &shapes); err != nil {
		t.Fatal(err)
	}
	return shapes
}

// checkAgainstMain fails when redact shows a run of letters and digits more often than
// origin/main's redact does.
func checkAgainstMain(t *testing.T, in string) {
	t.Helper()
	got, ref := redact(in), mainRedact(in)
	if more := shownMore(got, ref); len(more) > 0 {
		t.Errorf("%q:\n got  %q\n main %q\n shows %v", in, got, ref, more)
	}
}

// Nothing origin/main's redact hid shows for the inputs found wrong before.
func TestRedactSeeds(t *testing.T) {
	ins := slices.Concat(redactSeeds, redactShapes(t))
	for _, r := range mainHid {
		ins = append(ins, r.in)
	}
	for _, in := range ins {
		checkAgainstMain(t, in)
		for _, v := range unicodeSpaced(in) {
			checkAgainstMain(t, v)
		}
	}
	for in, hidden := range map[string]string{
		"https://bank.example/reset?user[email]=a@example.test&user[token]=SECRET13": "SECRET13",
		`https://example.test/a?t=SE"CRET6`:                                          "CRET6",
		"(https://example.test/a?t=(SECRET14))":                                      "SECRET14",
		"https://x.example/a(1)?token=SECRET15":                                      "SECRET15",
		"https://x.example/a(1)https://user:hunterpw@b.example/y":                    "hunterpw",
		"https://a.test/report-123456789012345,https://user:hunterpw@b.test/y":       "hunterpw",
		"Confirm: https://shop.test/c?f[otp]=1 482913":                               "482913",
		`https://a.test/r?id="12345 6789012`:                                         "6789012",
	} {
		if got := redact(in); strings.Contains(got, hidden) {
			t.Errorf("%q: %q shows %q", in, got, hidden)
		}
	}
}

// Text after a link survives where origin/main kept it.
func TestRedactKeepsTextAfterLink(t *testing.T) {
	for in, want := range map[string]string{
		"(https://example.test/r/a8f3k2m9x7q4w1z6b5n0)-then":               "(https://example.test/r/[token])-then",
		`"https://example.test/r/a8f3k2m9x7q4w1z6b5n0"-then`:               `"https://example.test/r/[token]"-then`,
		"[https://example.test/magic/AbCdEfGhIjKlMnOpQrStUv][label] words": "[https://example.test/magic/[token]][label] words",
		"see (https://x.example/a?t=SECRET1). Next":                        "see (https://x.example/a?[…]). Next",
		"[link](https://example.test/a?t=SECRET2) words":                   "[link](https://example.test/a?[…]) words",
		"(see https://a.test/x(1)?t=SECRET3). Next":                        "(see https://a.test/x(1)?[…]). Next",
		"[a](https://a.test/x(1)?t=SECRET4) words":                         "[a](https://a.test/x(1)?[…]) words",
		"(see https://a.test/x)? Really":                                   "(see https://a.test/x)? Really",
	} {
		if got := redact(in); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

// FuzzRedact fails when redact shows a run of letters and digits more often than
// origin/main's redact (redact_reference_test.go) does for the same text.
func FuzzRedact(f *testing.F) {
	for _, s := range redactSeeds {
		f.Add(s)
	}
	for _, r := range mainHid {
		f.Add(r.in)
	}
	for _, s := range redactShapes(f) {
		f.Add(s)
		for _, v := range unicodeSpaced(s) {
			f.Add(v)
		}
	}
	f.Add("https://example.test/magic/AbCdEfGhIjKlMnOpQrStUv")
	f.Add("Code \xff482913\xc2\xa0 https://a.test/x?\xe3\x80t=1")
	f.Fuzz(func(t *testing.T, in string) {
		if len(in) > 64<<10 {
			return
		}
		checkAgainstMain(t, in)
	})
}

// The same, over text assembled from the pieces links, codes and numbers are made of; and the
// first step of redact is origin/main's redaction exactly.
func TestRedactAssembled(t *testing.T) {
	pieces := []string{"https://", "http://", "HTTPS://", "a.example", "b.test", "/", "/x", "?", "#", "&", "=",
		"t=", "user:hunterpw@", "u@", "AbCdEfGhIjKlMnOpQrStUv", "a8f3k2m9x7q4w1z6b5n0", "SECRET", "[", "]",
		"(", ")", `"`, "'", ".", ",", ";", ":", "!", "-", "_", "~", "%", "@", " ", "words", "<", ">", "[label]",
		"Tok3nAbCdEf9XyQw2Er5K", "AbCdEfGhIjKlMnOpQrStK", "482913", "12345", "6789", "4111 1111 1111 1111",
		" code ", "otp", "\u00a0", "2026-01-15", " 07:15", "123-45-6789",
		// The pieces of the blind audit's grammar.
		"//", "token=", "user:pw@", "\u2009", "\u3000", "\t", "\n", "Code", "pin", "verification", "one time",
		"one-time", "sign in", "login", "security", "123456", "482 913", "4829-1300", "4111-1111-1111-1111",
		"4111111111111111", "11-12-2026", "2026-12-11 07:15", "123456789", "1234 5678 9", "(555) 123-4567",
		"555-123-4567", "12345-6789", "$1,234.56", "1,234", "12.34", "[code]", "[token]", "[number ••1234]",
		"[card ••1111]", "?[…]", "[…]@", "[ssn]", "•", "••", "aB3xY9zQ7wK2mN5pL8rT4", "x", "1", "9", "0", "%20",
		"\uE000", "pass", "word", "\xff", "\xe3\x80"}
	r := rand.New(rand.NewPCG(7, 8))
	for range 100_000 {
		var b strings.Builder
		for range 1 + r.IntN(25) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		in := b.String()
		got, ref := redact(in), mainRedact(in)
		if first := redactNumbers(reURL.ReplaceAllStringFunc(in, redactURL), mainRules, nil); first != ref {
			t.Fatalf("%q: step 1 gives %q, origin/main %q", in, first, ref)
		}
		if more := shownMore(got, ref); len(more) > 0 {
			t.Fatalf("%q:\n got  %q\n main %q\n shows %v", in, got, ref, more)
		}
	}
}

// A link step that looked for each link's run end from the link on took quadratic time on
// links that a bracket or quote ends with no space between: 1 MB of "http://a(" took 36 s
// against origin/main's 0.25 s. And redactURL, on origin/main too, moved a link's trailing
// punctuation to the sentence one mark at a time, copying what it had moved each time: a link
// and 32 KiB of periods took 108 ms. Twice the text must take about twice the time, on any
// machine: each shape is timed at 128 KiB and 256 KiB, the best of three, and a growth past
// three times is tried again before it fails, so a loaded machine does not fail it.
func TestRedactLinksTime(t *testing.T) {
	best := func(in string) time.Duration {
		var d time.Duration
		for i := range 3 {
			start := time.Now()
			redact(in)
			if took := time.Since(start); i == 0 || took < d {
				d = took
			}
		}
		return d
	}
	type shape struct {
		name string
		make func(n int) string
	}
	var shapes []shape
	for _, unit := range []string{"http://a(", "http://a[", "http://a'", `"http://a`} {
		for _, end := range []string{"", "?x"} {
			shapes = append(shapes, shape{unit + end, func(n int) string { return strings.Repeat(unit, n/len(unit)) + end }})
		}
	}
	for _, p := range []string{".", ",", ";", ":", "!", "?"} {
		shapes = append(shapes,
			shape{"link then " + p, func(n int) string { return "https://a.test/x" + strings.Repeat(p, n) }},
			shape{"query then " + p, func(n int) string { return "https://a.test/x?t=1" + strings.Repeat(p, n) }})
	}
	for _, sh := range shapes {
		grew := func() (time.Duration, time.Duration, bool) {
			h, f := best(sh.make(128<<10)), best(sh.make(256<<10))
			return h, f, f <= 3*h+20*time.Millisecond
		}
		h, f, ok := grew()
		for try := 0; !ok && try < 2; try++ {
			h, f, ok = grew()
		}
		if !ok {
			t.Errorf("%s: 128 KiB %v, 256 KiB %v", sh.name, h, f)
		}
	}
}

// Step two's compound code words take its space class, as its numbers do; step one's are
// origin/main's.
func TestCompoundCodeWordSpaces(t *testing.T) {
	for _, in := range []string{
		"Your one\u00a0time password is 482913",
		"Your two\u2009factor code: 482913",
		"Sign\u00a0in with 482913",
		"Log\u202fin using 482913",
	} {
		if got := redact(in); strings.Contains(got, "482913") {
			t.Errorf("%q: %q", in, got)
		}
	}
	if mainRules.codeWord.String() != mainReCodeWord.String() {
		t.Errorf("step one's code words changed: %s", mainRules.codeWord)
	}
}

// checkStripped checks a reply's redaction with its quotes taken out (redactStripped):
//  1. with no quote taken out it is exactly redactCut's;
//  2. it never shows a run that origin/main's redaction of the stripped text hides;
//  3. it never shows a run the redaction before stripping hides, with the same quotes taken out.
func checkStripped(t *testing.T, in string) {
	t.Helper()
	in = strings.TrimSpace(in)
	for _, cut := range []bool{false, true} {
		first := redactCut(in, cut)
		got, quote := redactStripped(in, cut, true)
		if !quote {
			if got != first {
				t.Errorf("%q (cut %v): no quote taken out, yet\n %q\n is not redactCut's\n %q", in, cut, got, first)
			}
			continue
		}
		first, _ = stripQuoted(first)
		if more := shownMoreStripped(got, first); len(more) > 0 {
			t.Errorf("%q (cut %v):\n got   %q\n first %q\n shows %v", in, cut, got, first, more)
		}
		if cut {
			continue
		}
		stripped, _ := stripQuoted(in)
		ref := mainRedact(stripped)
		if more := shownMoreStripped(got, ref); len(more) > 0 {
			t.Errorf("%q:\n got  %q\n main %q\n shows %v", in, got, ref, more)
		}
	}
}

// shownMoreStripped is shownMore for a stripped reply, whose digit runs hidden by the stripped
// text's redaction become [code] wherever they stand, inside a word too: "A1111" becomes
// "A[code]", and "A1111A0" "A[code]A0", which show the runs "A" and "A0" alone. A run glued
// to such marks is not counted when the other text shows it inside a longer run, with digits
// next to it on each side where it touches a mark: the digits the mark replaced.
func shownMoreStripped(got, ref string) []string {
	more := shownMore(got, ref)
	if len(more) == 0 {
		return nil
	}
	before := map[string]bool{} // runs with a mark after them
	for _, m := range reBeforeMark.FindAllStringSubmatch(got, -1) {
		before[m[1]] = true
	}
	after := map[string]bool{} // runs with a mark before them
	for _, m := range reAfterMark.FindAllStringSubmatch(got, -1) {
		after[m[1]] = true
	}
	digit := func(b byte) bool { return '0' <= b && b <= '9' }
	runs := reWord.FindAllString(markWords.Replace(ref), -1)
	split := func(w string) bool {
		for _, r := range runs {
			for i := strings.Index(r, w); i >= 0 && len(r) > len(w); {
				head, tail := r[:i], r[i+len(w):]
				if (head == "" || after[w] && digit(head[len(head)-1])) && (tail == "" || before[w] && digit(tail[0])) {
					return true
				}
				j := strings.Index(r[i+1:], w)
				if j < 0 {
					break
				}
				i += 1 + j
			}
		}
		return false
	}
	return slices.DeleteFunc(more, split)
}

var (
	reBeforeMark = regexp.MustCompile(`([\p{L}\p{N}]+)\[code\]`)
	reAfterMark  = regexp.MustCompile(`\[code\]([\p{L}\p{N}]+)`)
)

var strippedSeeds = []string{
	"Your code:\n> " + strings.Repeat("quoted words ", 5) + "\n482913",
	"Here it is 482913\r\n\r\n> what's the login code they sent?\r\n> Did the bank text you?",
	"Ref 482913\n> earlier words here\nYour code, see above.",
	"Account 123456789012 [number ••1177]\n> q\nverification code 4829 13",
	"card 4111 1111 1111 1111\n> x\nOTP: 1234",
	"00000 0000A00000000000000000000000000 000000  Code",
	"[code]\n> " + strings.Repeat("quoted words ", 5) + "\n482913",
	"Use the login code.\n\nFrom: Bank <b1234@bank.example>\nSent: Monday, January 5, 2026 9:00 AM\nTo: me@example.test\nSubject: Your code 482913\n\nYour code is 482913.",
	// A mark longer than the code it hides pushed the next code out of the window.
	"Code 1234\n> Earlier message about the account in the first few days\nNext one: 567890",
	"Your code: 4417 or 8812\n> Could you resend it please? It never arrived.\n906513",
	// A number rule had already joined what origin/main's order reads as codes.
	"Your code\n> " + strings.Repeat("q", 60) + "\n12345\u00a06789, 482913",
	// A link mark shortened the text the code rule measured.
	"Code http://000000A0\"000000A000@0000000A0000 0000",
	"Code http://000000A0\"000000A000@0000000A0000 0000\n> quoted",
	// A run hidden inside a word splits it: "A[code]" shows "A", which "A1111" showed.
	"A1111 1111\n>\nOTP",
	"Code\n>\n0000A0000 0000",
	"A1111A0 1111\n>\nOTP",
}

// Here it is 482913 above a quoted "login code" reads [code]: the quote's words count for the
// reply's numbers, as they did before quotes were taken out.
func TestStrippedQuoteWordsCount(t *testing.T) {
	got := (job{Source: strippedSeeds[1], Strip: true, Redact: true}).run().Text
	if got != "Here it is [code]\r\n\r\n> [quoted text omitted]" {
		t.Errorf("%q", got)
	}
}

func TestRedactAfterStrip(t *testing.T) {
	for _, in := range slices.Concat(strippedSeeds, redactSeeds, redactShapes(t)) {
		checkStripped(t, in)
	}
	for _, r := range mainHid {
		checkStripped(t, r.in)
	}
}

// strippedReply builds a reply from the parts that decide a stripped redaction: code words,
// codes of 4 to 8 digits, grouped codes split by spaces or no-break spaces, cards, links with
// queries and user names, a sender's own "[code]", and quotes of 5 to 200 bytes, in any order.
func strippedReply(r *rand.Rand) string {
	words := []string{"code", "Code", "your", "verification", "OTP", "pin", "sign-in", "login", "one time",
		"security", "is", "the", "ref", "order", "and", "use", ":", ",", ".", "-", "(", ")", "$", "[code]",
		"[Code]", "[number ••1234]", "On Mon, Bob wrote:", "\u00a0", "\u2009", " ", "  "}
	digits := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte('0' + r.IntN(10))
		}
		return string(b)
	}
	sp := func() string { return []string{" ", "\u00a0", "-", "\u3000"}[r.IntN(4)] }
	num := func() string {
		switch r.IntN(9) {
		case 0, 1, 2:
			return digits(4 + r.IntN(5))
		case 3:
			return digits(3+r.IntN(2)) + sp() + digits(3+r.IntN(2))
		case 4:
			return "4111" + sp() + "1111" + sp() + "1111" + sp() + digits(4)
		case 5:
			return "https://ex.test/p/" + digits(6) + "?tok=" + digits(8) + "&a=b"
		case 6:
			return "https://user:pw" + digits(3) + "@ex.test/x " + digits(6)
		case 7:
			return digits(3) + "-" + digits(2) + "-" + digits(4)
		default:
			return "2026-12-" + digits(1) + "1 " + digits(2)
		}
	}
	quote := func() string {
		n := 5 + r.IntN(196)
		var b strings.Builder
		for b.Len() < n {
			b.WriteString("> ")
			for b.Len() < n && r.IntN(12) > 0 {
				switch r.IntN(5) {
				case 0:
					b.WriteString(num())
				case 1:
					b.WriteString(words[r.IntN(len(words))])
				default:
					b.WriteString("quoted")
				}
				b.WriteByte(' ')
			}
			b.WriteByte('\n')
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	var lines []string
	for range 1 + r.IntN(7) {
		if r.IntN(3) == 0 {
			lines = append(lines, quote())
			continue
		}
		var parts []string
		for range 1 + r.IntN(8) {
			if r.IntN(3) == 0 {
				parts = append(parts, num())
			} else {
				parts = append(parts, words[r.IntN(len(words))])
			}
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, ">") }) {
		lines = slices.Insert(lines, r.IntN(len(lines)+1), quote())
	}
	return strings.Join(lines, "\n")
}

// strippedReplies is how many generated replies TestRedactAfterStripGenerated checks, split
// between workers that each draw their own from a fixed seed. Under the race detector, which
// makes it some ten times slower, it checks a tenth of them.
const strippedReplies = 300_000

func TestRedactAfterStripGenerated(t *testing.T) {
	if testing.Short() {
		t.Skip("300,000 replies")
	}
	n := strippedReplies
	if slow > 1 {
		n /= 10
	}
	defer debug.SetGCPercent(debug.SetGCPercent(800))
	workers := runtime.GOMAXPROCS(0)
	var quoted, hidden atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(13, uint64(w)))
			for i := w; i < n; i += workers {
				in := strippedReply(r)
				got, quote := redactStripped(in, false, true)
				if !quote {
					t.Errorf("%q: no quote taken out", in)
					return
				}
				quoted.Add(1)
				first, _ := stripQuoted(redactCut(in, false))
				if got != first {
					hidden.Add(1)
				}
				stripped, _ := stripQuoted(in)
				ref := mainRedact(stripped)
				if more := slices.Concat(shownMoreStripped(got, first), shownMoreStripped(got, ref)); len(more) > 0 {
					t.Errorf("%q:\n got   %q\n first %q\n main  %q\n shows %v", in, got, first, ref, more)
					return
				}
			}
		})
	}
	wg.Wait()
	t.Logf("%d replies, %d with a quote taken out, %d where stripping hid more", n, quoted.Load(), hidden.Load())
}

// A 512 KiB reply of distinct codes and quotes takes time linear in its size.
func TestRedactAfterStripCost(t *testing.T) {
	build := func(n int) string {
		var b strings.Builder
		for i := 0; b.Len() < n; i++ {
			fmt.Fprintf(&b, "code %06d\n> quoted %d\n%07d\n", i, i, i)
		}
		return b.String()
	}
	took := func(in string) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			redactStripped(in, false, true)
			best = min(best, time.Since(start))
		}
		return best
	}
	small, large := took(build(64<<10)), took(build(512<<10))
	t.Logf("64 KiB %v, 512 KiB %v", small, large)
	if large > 16*small+20*time.Millisecond {
		t.Errorf("512 KiB took %v against %v for 64 KiB", large, small)
	}
}

func FuzzRedactAfterStrip(f *testing.F) {
	for _, s := range slices.Concat(strippedSeeds, redactSeeds, redactShapes(f)) {
		f.Add(s)
	}
	for _, r := range mainHid {
		f.Add(r.in)
	}
	f.Fuzz(func(t *testing.T, in string) {
		if len(in) > 16<<10 {
			return
		}
		checkStripped(t, in)
	})
}
