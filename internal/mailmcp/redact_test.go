package mailmcp

import (
	"strings"
	"testing"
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
	got, ok := stripQuoted(bodyText(html, true))
	if !ok || strings.Contains(got, "Lunch") || !strings.HasPrefix(got, "Works for me.") {
		t.Errorf("html: %v %q", ok, got)
	}
}
