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
