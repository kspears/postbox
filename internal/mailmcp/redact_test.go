package mailmcp

import (
	"encoding/json"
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
	"unicode"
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
		{"Call 555-123-4567 24 hours a day", "Call 555-123-4567 24 hours a day"},
		{"Call (800) 555-1234 7 days a week", "Call (800) 555-1234 7 days a week"},
		{"Suite 12 Springfield 62704-1234", "Suite 12 Springfield 62704-1234"},
		{"Springfield 62704-1234 555-123-4567", "Springfield [number ••4567]"},
		{"Box 12 62704-1234", "Box [number ••1234]"},
		{"Acct 12345-6789 12345-6788", "Acct [number ••6788]"},
		{"Ref 0.12-3456-7890", "Ref 0.[number ••7890]"},
		{"Step 1.12 3456 7890", "Step 1.[number ••7890]"},
		{"Ref 1.123 456 789", "Ref 1.[number ••6789]"},
		{"Paid 1.123456789012 3456", "Paid 1.[number ••3456]"},
		{"Ref 1.123456789-1234", "Ref 1.[number ••1234]"},
		{"Item 1.4111 1111 1111 1111", "Item 1.[card ••1111]"},
		{"Ref 0.173789588361.624365841097", "Ref 0.[number ••8361].[number ••1097]"},
		{"Paid 1.606834907 560248272764463", "Paid 1.[number ••4907] [number ••4463]"},
		{"Ref 10 2.123456789", "Ref 10 2.[number ••6789]"},
		{"Total 923 015 907-9634", "Total [number ••9634]"},
		{"Box 824-433 8416 172", "Box [number ••6172]"},
		{"Call 1-800-555-1234 24 hours", "Call 1-800-555-1234 24 hours"},
		{"Ref 1.234567890\u00a01234 5678", "Ref 1.[number ••7890]\u00a01234 5678"},
		{"Acct 2.123456789,45", "Acct 2.[number ••6789],45"},
		{"Item 1.234567890/12 shipped", "Item 1.[number ••7890]/12 shipped"},
		{"Call 555-123-4567 1 2", "Call [number ••6712]"},
		{"555-123-4567 1-2", "[number ••6712]"},
		{"Account 123 45678-9012", "Account [number ••9012]"},
		{"Press 1 555-123-4567", "Press 1 555-123-4567"},
		{"0.123456789 2026-12-11", "0.[number ••6789] 2026-12-11"},
		{"1.123456789 2026-12-11 07:15", "1.[number ••6789] 2026-12-11 07:15"},
		{"Sent 2026-12-11 0.123456789 SOL", "Sent 2026-12-11 0.123456789 SOL"},
		{"Springfield 62704-1234 7 days", "Springfield 62704-1234 7 days"},
		{"Got 0.123456789. Thanks", "Got 0.123456789. Thanks"},
		{"Amex 1.3782 822463 10005", "Amex 1.[card ••0005]"},
		{"Card 555 123 4567 123 457", "Card [card ••3457]"},
		{"Account 555-123-4567-8901", "Account [number ••8901]"},
		{"You unstaked 0.123451206 SOL", "You unstaked 0.123451206 SOL"},
		{"Balance 1.0 then 000123456789", "Balance 1.0 then [number ••6789]"},
		{"0.123451206 left", "0.123451206 left"},
		{"Staked (0.123451206 SOL)", "Staked (0.123451206 SOL)"},
		{"example.com/e/signup/1729234/1718880.123456789", "example.com/e/signup/1729234/1718880.[number ••6789]"},
		{"Ref v2.123456789", "Ref v2.[number ••6789]"},
		{"Ref .123456789", "Ref .[number ••6789]"},
		{"Balance $1.00 4111 1111 1111 1111", "Balance $1.[card ••1111]"},
		{"Paid 1.00 000123456789 today", "Paid 1.[number ••6789] today"},
		{"https://example.com/id-42.123456789", "https://example.com/id-42.[number ••6789]"},
		{"Change -0.123451206 BTC", "Change -0.123451206 BTC"},
		{"Account 123 456 7890 1234", "Account [number ••1234]"},
		{"Account 123 456 7890 123456", "Account [number ••3456]"},
		{"Acct 12345-6789 1234 5678", "Acct [number ••5678]"},
		{"Acct 9876 555 123 4567", "Acct [number ••4567]"},
		{"Acct 1 800 555 1234 5678", "Acct [number ••5678]"},
		{"Call 555-123-4567 000123456789", "Call [number ••6789]"},
		{"Account 555-123-4567 1234", "Account [number ••1234]"},
		{"Order ABC-1.123456789", "Order ABC-1.[number ••6789]"},
		{"x+1.123456789", "x+1.[number ••6789]"},
		{"Account 123456789012.123456789", "Account [number ••9012].[number ••6789]"},
		{"Total 25.00 4111111111111111", "Total 25.[card ••1111]"},
		{"Item 1.4111111111111111", "Item 1.[card ••1111]"},
		{"Order 12345.123456789", "Order 12345.[number ••6789]"},
		{"Staked 123.123456789 SOL", "Staked 123.123456789 SOL"},
		{"Account 123-456-7890 12345678", "Account [number ••5678]"},
		{"Ref 98765432 555-123-4567", "Ref [number ••4567]"},
		{"Account 12345-6789 1234", "Account [number ••1234]"},
		{"Fee $0.123451206", "Fee $0.123451206"},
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
		// A decimal is shown only when it stands on its own on both sides.
		{"https://example.com/pay$1.123456789", "https://example.com/pay$1.[number ••6789]"},
		{"https://example.com/acct_(1.123456789)", "https://example.com/acct_(1.[number ••6789])"},
		{"File 1.123456789/invoice", "File 1.[number ••6789]/invoice"},
		{"Ref 1.123456789-ABC", "Ref 1.[number ••6789]-ABC"},
		{"Paid 1.606834907 560-24-8272", "Paid 1.[number ••4907] [ssn]"},
		{"Fee (-$0.123451206), paid", "Fee (-$0.123451206), paid"},
		{"Up 0.123451206%!", "Up 0.123451206%!"},
		{"Ref 0.123456789  1234", "Ref 0.[number ••6789]  1234"},
		{"Ref 0.123456789....1", "Ref 0.[number ••6789]....1"},
		{"Item 4.111111111111111 left", "Item 4.[number ••1111] left"},
		{"Account 555-123-4567 24,567", "Account [number ••6724],567"},
		{"Acct 12345-6789 12.3456", "Acct [number ••8912].3456"},
		{"Order 555-123-4567 24/5678", "Order [number ••6724]/5678"},
		{"Acct 0098.555-123-4567 24", "Acct 0098.[number ••6724]"},
		{"Call 555-123-4567 24.", "Call 555-123-4567 24."},
		{"Acct 1234  555-123-4567 24", "Acct 1234  [number ••6724]"},
		{"Call:         555-123-4567 24", "Call:         [number ••6724]"},
		{"Fee 0.123451206 - - - 1234", "Fee 0.[number ••1206] - - - 1234"},
		{"Acct 555-123-4567 24 [ssn]", "Acct [number ••6724] [ssn]"},
		{"Acct 555-123-4567 24 212-67-4038", "Acct [number ••6724] [ssn]"},
		{"See https://a.test/555-123-4567 24/x now", "See https://a.test/[number ••6724]/x now"},
		{"Call 555-123-4567 24+567", "Call [number ••6724]+567"},
		{"Call 555-123-4567 24\u2013567", "Call [number ••6724]\u2013567"},
		{"Call 555-123-4567 24  5678", "Call [number ••6724]  5678"},
		{"Call: 555-123-4567 24 hours", "Call: 555-123-4567 24 hours"},
		{"Calls (555-123-4567 24 hours)", "Calls (555-123-4567 24 hours)"},
		{"Fee 1.123456789 - 1234", "Fee 1.[number ••6789] - 1234"},
		{"Fee 1.123456789 #1234", "Fee 1.[number ••6789] #1234"},
		{"Fee 0.123451206 - thanks", "Fee 0.123451206 - thanks"},
		// An exempt number changes nothing about the numbers near it.
		{"Code for sending 0.12345678901234567890 BTC: 482913", "Code for sending 0.12345678901234567890 BTC: [code]"},
		{"482913 is yours. Call 555-123-4567\u00a024 hours a day. Code", "[code] is yours. Call 555-123-4567\u00a024 hours a day. Code"},
		{"Card 4111\u00a01111\u00a01111\u00a01111 paid 0.123451206 SOL. Enter the code", "Card [card ••1111] paid 0.123451206 SOL. Enter the code"},
		{"Login help Call 555-972-9979\u00a024 hours. Enter 5635.", "Login help Call 555-972-9979\u00a024 hours. Enter [code]."},
		{"Acct 1234567890\u00a0555-123-4567\u00a024 hours", "Acct [number ••7890]\u00a0[number] hours"},
		{"Acct 1.123456789 $1234", "Acct 1.[number ••6789] $1234"},
		{"Acct 1.123456789 (560-24-8272)", "Acct 1.[number ••6789] ([ssn])"},
		{"Fee 0.123451206 SOL, \xff", "Fee 0.[number ••1206] SOL, \xff"},
		{`https://a.test/x"?t=555-123-4567 24&token=S3CRETxyz now`, `https://a.test/x"?[…] now`},
		// A phone number at the end of a run too long for one match is part of that run.
		{"1234 5678 9012 3456 7890 123 555-123-4567 24", "[number ••0123] [number ••6724]"},
		// The second step keeps the same two shapes, with any Unicode space, and still masks
		// a number that only its spaces join to more digits.
		{"Call 555-123-4567\u00a024 hours a day", "Call 555-123-4567\u00a024 hours a day"},
		{"Press 1\u202f555-123-4567", "Press 1\u202f555-123-4567"},
		{"Fee 0.123451206\u00a0SOL", "Fee 0.123451206\u00a0SOL"},
		{"Call 555-123-4567 24\u00a04111", "Call [number ••6724]\u00a04111"},
		{"Call 555-123-4567\u00a01234", "Call [number ••1234]"},
		{"Account 123\u00a0456 7890\u00a024", "Account [number]"},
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
	text, _, _, _ := bodyText(html, true)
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

// noneExempt, put before a text, has redact exempt no number in it: it holds a byte exempt
// marks use (see numberRules.exemptEnd).
const noneExempt = "\xff"

// reExempt matches a number redact may show though origin/main masks it, whole: a dashed phone
// number or ZIP+4 code and a number of at most 3 digits, a phone number after one, or the
// digits of a fraction. It is written apart from the code it checks.
var reExempt = regexp.MustCompile(`^(?:(?:(?:1-)?\d{3}-\d{3}-\d{4}|\d{5}-\d{4})\p{Zs}\d{1,3}|\d{1,3}\p{Zs}(?:1-)?\d{3}-\d{3}-\d{4}|\d{9,23})$`)

// reFraction matches text that ends in the start of a number standing on its own, to its point.
var reFraction = regexp.MustCompile(`(?:^|[\s\p{Zs}])\(*[-+~≈]*[$€£¥]*[-+~≈]*\d{1,3}\.$`)

var reNumberMark = regexp.MustCompile(`\[(?:number|card)(?: ••\d{4})?\]`)

// shownWrongly is what got, redact's output, shows beyond masked, its output with nothing
// exempt, other than an exempt number in place of its mark; "" when they agree.
func shownWrongly(got, masked string) string {
	at := 0 // how far got is matched
	last := 0
	for _, m := range append(reNumberMark.FindAllStringIndex(masked, -1), []int{len(masked), len(masked)}) {
		text := masked[last:m[0]]
		if !strings.HasPrefix(got[at:], text) {
			return got[at:]
		}
		at += len(text)
		mark := masked[m[0]:m[1]]
		last = m[1]
		if strings.HasPrefix(got[at:], mark) {
			at += len(mark)
			continue
		}
		// The number goes on to the text after the mark, up to the next mark.
		n := strings.IndexFunc(got[at:], func(r rune) bool { return !unicode.IsDigit(r) && r != '-' && !unicode.Is(unicode.Zs, r) })
		if n < 0 {
			n = len(got) - at
		}
		next := masked[last:]
		if i := reNumberMark.FindStringIndex(next); i != nil {
			next = next[:i[0]]
		}
		ok := false
		for ; n > 0 && !ok; n-- {
			v := got[at : at+n]
			if ok = reExempt.MatchString(v) && strings.HasPrefix(got[at+n:], next) &&
				(strings.ContainsFunc(v, func(r rune) bool { return !unicode.IsDigit(r) }) || reFraction.MatchString(got[:at])); ok {
				at += n
			}
		}
		if !ok {
			return got[at:]
		}
	}
	return got[at:]
}

// checkAgainstMain fails when redact, with nothing exempt, shows a run of letters and digits
// more often than origin/main's redact does, or when it shows anything more than that but an
// exempt number.
func checkAgainstMain(t *testing.T, in string) {
	t.Helper()
	masked, ref := redact(noneExempt + in)[len(noneExempt):], mainRedact(in)
	if more := shownMore(masked, ref); len(more) > 0 {
		t.Errorf("%q:\n got  %q\n main %q\n shows %v", in, masked, ref, more)
	}
	got := redact(in)
	if wrong := shownWrongly(got, masked); wrong != "" {
		t.Errorf("%q:\n got    %q\n masked %q\n differs from %q", in, got, masked, wrong)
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
		"\uE000", "pass", "word", "\xff", "\xe3\x80",
		// What exempt reads.
		"555-123-4567 24", "0.123451206", " 0.123451206 ", "$", "24", "7"}
	r := rand.New(rand.NewPCG(7, 8))
	for range 100_000 {
		var b strings.Builder
		for range 1 + r.IntN(25) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		in := b.String()
		first, _ := redactNumbers(reURL.ReplaceAllStringFunc(in, redactURL), mainRules, false)
		if ref := mainRedact(in); first != ref {
			t.Fatalf("%q: step 1 gives %q, origin/main %q", in, first, ref)
		}
		if checkAgainstMain(t, in); t.Failed() {
			return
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

// stripThenRedactSeeds are the replies whose redaction after a quote was taken out was found
// wrong while the order was reversed, a sender's own "[code]", and cut replies above a quote.
var stripThenRedactSeeds = []string{
	"Here it is 482913\n> what's the login code they sent?",
	"Code 1234\n> q\nNext one: 567890",
	"Your code: 4417 or 8812\n> Could you resend it please? It never arrived.\n906513",
	"Your code\n> " + strings.Repeat("q", 60) + "\n12345\u00a06789, 482913",
	"Code http://000000A0\"000000A000@0000000A0000 0000\n> quoted",
	"00000 0000A00000000000000000000000000 000000  Code\n> quoted",
	"[code] here\n> " + strings.Repeat("quoted words ", 5) + "\n482913",
	"Ref 2026-12-11 4539 1488 0343 6467\n> old message \uE000",
	"Sounds good, see you at 3.\n\nOn Mon, Jan 5, 2026 at 9:00 AM Bob <bob@example.test> wrote:\n> " + strings.Repeat("old text ", 30),
	"Thanks!\n\nFrom: Bob\nSent: Monday\nSubject: Re: plan\n\n" + strings.Repeat("old text ", 30),
	"> earlier\n\n" + strings.Repeat("new words ", 30) + "your code 4829",
}

// With Strip and Redact both set, job.run takes the quotes out and redacts what is left, as
// origin/main does; a cut body is redacted as redactCutBody does, whatever was taken out. What a
// person cannot see goes last.
func TestStripThenRedact(t *testing.T) {
	for _, in := range slices.Concat(stripThenRedactSeeds, redactSeeds) {
		for _, cut := range []bool{false, true} {
			got := job{Source: in, Strip: true, Redact: true, Cut: cut}.run().Text
			text, bodyCut, _, _ := bodyText(in, false)
			s, _ := stripQuoted(text)
			want := redact(s)
			if cut || bodyCut {
				want = redactCutBody(s)
			}
			if want = dropInvisible(want, cut || bodyCut, narrowGaps); got != want {
				t.Errorf("%q (cut %v):\n got  %q\n want %q", in, cut, got, want)
			}
		}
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

// strippedReplies is how many generated replies TestStripThenRedactAgainstMain checks, split
// between workers that each draw their own from a fixed seed. Under the race detector, which
// makes it some ten times slower, it checks a tenth of them.
const strippedReplies = 300_000

// A reply with its quotes taken out never shows a run that origin/main's redaction of the
// same stripped text hides.
func TestStripThenRedactAgainstMain(t *testing.T) {
	if testing.Short() {
		t.Skip("300,000 replies")
	}
	n := strippedReplies
	if slow > 1 {
		n /= 10
	}
	defer debug.SetGCPercent(debug.SetGCPercent(800))
	workers := runtime.GOMAXPROCS(0)
	var quoted, differ atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(13, uint64(w)))
			for i := w; i < n; i += workers {
				in := strippedReply(r)
				res := job{Source: in, Strip: true, Redact: true}.run()
				if res.Quote {
					quoted.Add(1)
				}
				text, _, _, _ := bodyText(in, false)
				stripped, _ := stripQuoted(text)
				ref := mainRedact(stripped)
				if res.Text != ref {
					differ.Add(1)
				}
				if more := shownMore(res.Text, ref); len(more) > 0 {
					t.Errorf("%q:\n got  %q\n main %q\n shows %v", in, res.Text, ref, more)
					return
				}
			}
		})
	}
	wg.Wait()
	t.Logf("%d replies, %d with a quote taken out, %d that differ from origin/main's", n, quoted.Load(), differ.Load())
}
