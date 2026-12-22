package mail

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
)

func part(subtype, encoding, charset string) *imap.BodyStructureSinglePart {
	return &imap.BodyStructureSinglePart{Type: "text", Subtype: subtype, Encoding: encoding, Params: map[string]string{"charset": charset}, Size: 100}
}

func TestSnippet(t *testing.T) {
	long := strings.Repeat("word ", 100)
	b64 := base64.StdEncoding.EncodeToString([]byte("Hello from base64, café included."))
	html, plain := part("html", "7bit", "utf-8"), part("plain", "7bit", "utf-8")
	longHTML := "<body><p>" + strings.Repeat("word ", 100) + "</p><style>never reached"
	tests := []struct {
		name string
		raw  string
		part *imap.BodyStructureSinglePart
		want string
	}{
		{"plain", "Hi Alice,\r\n\r\nThe fence  is   fixed.\r\n", plain, "Hi Alice, The fence is fixed."},
		{"quoted lines dropped", "Sounds good.\r\n> earlier text\r\n> more\r\n", plain, "Sounds good."},
		{"quoted-printable cut mid escape", "Caf=C3=A9 opens soon=\r\n and=C", part("plain", "quoted-printable", "utf-8"), "Café opens soon and"},
		{"base64 cut mid quantum", b64[:len(b64)-3], part("plain", "base64", "utf-8"), "Hello from base64, café included"},
		{"latin-1", "Caf\xe9", part("plain", "8bit", "iso-8859-1"), "Café"},
		{"html", "<html><head><style>p{}</style></head><body><p>Hello&nbsp;<b>there</b></p><script>x()</script></body></html>", html, "Hello there"},
		{"html head cut off by the fetch", "<html><head><style>body{color:red} .a{margin:0}", html, ""},
		{"html tag cut off by the fetch", "<body><p>Read this</p><a href=\"https://exa", html, "Read this"},
		{"head left open before the body", "<html><head><title>x</title><meta charset=utf-8><body><p>Body text</p>", html, "Body text"},
		{"head without a body yet", "<html><head><title>Hi</title></head><table><tr><td>Cell</td></tr></table>", html, "Cell"},
		{"outlook conditional comment", "<html><head><title></title><!--[if mso]><xml><o:PixelsPerInch>96</o:PixelsPerInch></xml><![endif]--><style>p{}", html, ""},
		{"comment in the body", "<body><!--[if mso]><table><tr><td>mso only</td></tr></table><![endif]--><p>Shown</p>", html, "Shown"},
		{"downlevel-revealed comment", "<body><!--[if !mso]><!--><p>Not Outlook</p><!--<![endif]-->", html, "Not Outlook"},
		{"empty comment", "<body><p>A</p><!--><p>Visible</p><!-- c --><p>B</p>", html, "A Visible B"},
		{"comment cut off by the fetch", "<body><p>Shown</p><!--[if mso]><xml>96", html, "Shown"},
		{"comment opener inside a script", "<body><script>if(a<!--b)x()</script><p>Visible</p>", html, "Visible"},
		{"header is not head", "<body><header>Top</header><p>Rest</p>", html, "Top Rest"},
		{"noscript hidden", "<body><noscript>Enable JS</noscript><p>Real</p>", html, "Real"},
		{"quoted attribute with >", "<body><img alt=\"a > b\" src=x><p>Real</p>", html, "Real"},
		{"text starting with > in html", "<body><div>&gt; Track your order</div>\n<p>Ships today</p>", html, "> Track your order Ships today"},
		{"dotted capital I before the body", "<html><head><title>İndirim İlk</title></head><body bgcolor=\"#fff\"><p>Merhaba</p>", part("html", "8bit", "utf-8"), "Merhaba"},
		{"html labelled text/plain", "\r\n<!DOCTYPE html><html><head><title>x</title></head><body><p>Real text</p>", plain, "Real text"},
		{"html labelled text/plain after a BOM", "\ufeff<html><head></head><body><p>Real</p>", part("plain", "8bit", "utf-8"), "Real"},
		{"plain text that mentions html", "<html> starts a page, as the docs say", plain, "<html> starts a page, as the docs say"},
		{"xml labelled text/plain stays text", "<?xml version=\"1.0\"?><report><header id=\"42\"/><body status=\"ok\"/></report>", plain, "<?xml version=\"1.0\"?><report><header id=\"42\"/><body status=\"ok\"/></report>"},
		{"xhtml labelled text/plain", "<?xml version=\"1.0\"?><html xmlns=\"http://www.w3.org/1999/xhtml\"><head><title>t</title></head><body><p>Hi</p></body></html>", plain, "Hi"},
		{"header is not a head", "<html><header>Top</header> plain words", plain, "<html><header>Top</header> plain words"},
		{"zero-width filler dropped", "Sale ends today \u200c\u034f \u200c\u00ad \ufeff\u200c done", part("plain", "8bit", "utf-8"), "Sale ends today done"},
		{"joiners inside words kept", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645 \U0001F468\u200d\U0001F469\u200d\U0001F467", part("plain", "8bit", "utf-8"), "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645 \U0001F468\u200d\U0001F469\u200d\U0001F467"},
		{"head never closed and no body", "<html><head><meta charset=utf-8><style>p{}</style><table><tr><td>Order shipped</td></tr></table>", html, "Order shipped"},
		{"stray end tag in the head", "<html><head></svg>96<style>p{}</style></head><body><p>Hi</p>", html, "Hi"},
		{"svg labels hidden", "<body><svg><title>Logo</title><text>ACME</text></svg><p>Real</p>", html, "Real"},
		{"long html is cut", longHTML, html, strings.TrimSpace(strings.Repeat("word ", 100)[:snippetRunes]) + "…"},
		{"long text is cut", long, plain, strings.TrimSpace(long[:snippetRunes]) + "…"},
		{"invalid UTF-8 removed", "ok \xff\xfe there", part("plain", "8bit", "utf-8"), "ok there"},
		{"paragraphs in a plain part", "<p>Dear Kevin,</p>\r\n<p>Thank you for booking.</p>", plain, "Dear Kevin, Thank you for booking."},
		{"line breaks and a link in a plain part", "Hello,<br/><br/>See <a href=\"https://example.com/x\">this page</a> &amp; reply.", plain, "Hello, See this page & reply."},
		{"table in a plain part", "Canceled <table style=\"width: 100%\"><tr><td>Order ID</td><td align=\"right\">6ae8</td></tr></table>", plain, "Canceled Order ID 6ae8"},
		{"addresses in a plain part kept", "From: Ann <a@example.com>\r\nTo: <p.jones@example.com>\r\n<p>Hi</p><br>", plain, "From: Ann <a@example.com> To: <p.jones@example.com> Hi"},
		{"stray angle brackets in a plain part", "I have <a few ideas\nfor you> and <p>more</p>", plain, "I have <a few ideas for you> and more"},
		{"long tracking link in a plain part", "Shipped.<br><a href=\"https://click.example.com/?u=" + strings.Repeat("x", 600) + "\">Track it</a>", plain, "Shipped. Track it"},
		{"entities in a plain part", "<p>Caf&eacute; &quot;A&quot; &lt;b&gt;&nbsp;&ndash; 5 &amp; 6</p><br>", plain, "Caf\u00e9 \"A\" <b> \u2013 5 & 6"},
		{"a link's entities stay", "<p>Hi</p> https://x.test/r?id=5&gt=T1&nbsp;T2&gtoken=T3 <br>", plain, "Hi https://x.test/r?id=5&gt=T1&nbsp;T2&gtoken=T3"},
		{"a link's entities stay after a number in groups", "<p>Hi</p> https://x.test/4539 1488&nbsp;5?t=1&gt;T2 <br>", plain, "Hi https://x.test/4539 1488&nbsp;5?t=1&gt;T2"},
		{"entities that could join a number or word stay", "<p>&#36;482913 12&#45;34 code&#95;x 1&#97; &bull;&bull;4829</p><br>", plain, "&#36;482913 12&#45;34 code&#95;x 1&#97; &bull;&bull;4829"},
		{"table cells of digits stay apart", "<tr><td>12345</td> <td>4539 1488</td><td>5&nbsp;6</td><td>x</td></tr>", plain, "12345 | 4539 1488 | 5 | 6 x"},
		{"digits a zero-width character parted stay apart", "<p>1234<br>\u200b<br>4539 1488</p>", part("plain", "8bit", "utf-8"), "1234 | 4539 1488"},
		{"digits a zero-width entity parted stay apart", "<p>4539 1488<p>&#8203;<b>1</b> &zwnj; 2</p>", plain, "4539 1488 | 1 | 2"},
		{"bullets in a plain part", "<p>New: &bull; Mugs &bull; Plates</p><br>&bull;•4829 •&bull; 4", plain, "New: • Mugs • Plates &bull;•4829 •&bull; 4"},
		{"digits only a zero-width entity parted stay apart", "<p>Hi</p>482 &zwnj; 913<br>", plain, "Hi 482 | 913"},
		{"digits an invalid byte parted stay apart", "<p>1234<br>\xff<br>4539 1488</p>", plain, "1234 | 4539 1488"},
		{"an area code and a number stay apart", "<p>Code (555) <b>123-4567</b></p>", plain, "Code (555) | 123-4567"},
		{"an over-long tag stays", "<p>a</p><b " + strings.Repeat("x", 2*maxTag) + ">", plain, ("a <b " + strings.Repeat("x", 2*maxTag))[:snippetRunes] + "…"},
		{"xml with an html-like element stays text", "<?xml version=\"1.0\"?><report><htmlTitle>A</htmlTitle><body status=\"ok\"/></report>", plain, "<?xml version=\"1.0\"?><report><htmlTitle>A</htmlTitle><body status=\"ok\"/></report>"},
		{"xhtml after a comment and a doctype", "<?xml version=\"1.0\"?>\n<!-- x > y -->\n<!DOCTYPE html PUBLIC \"-//W3C//DTD XHTML 1.0 Strict//EN\">\n<html><body><p>Hi</p></body></html>", plain, "Hi"},
		{"one tag in a plain part kept", "Use <br> to break a line &amp; more", plain, "Use <br> to break a line &amp; more"},
	}
	for _, tt := range tests {
		if got, _ := snippet([]byte(tt.raw), tt.part, snippetRunes, true, nil); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

// A tag keepTag picks stays, as the snippet writes it, and the others go.
func TestSnippetKeepTag(t *testing.T) {
	keep := regexp.MustCompile(`one time|login`).MatchString
	for in, want := range map[string]string{
		`<p>Hi</p><p title="one  time">482913</p>`:              `Hi <p title="one time">482913`,
		"<p>Hi</p><p title=\"one \u200b time\">482913</p>":      `Hi <p title="one time">482913`,
		`<p>Hi</p><a href="https://a.test/login">482913</a> 12`: `Hi <a href="https://a.test/login">482913 | 12`,
		`<p>Hi</p><p class="shipping">482913</p>`:               "Hi 482913",
	} {
		if got, _ := snippet([]byte(in), part("plain", "8bit", "utf-8"), snippetRunes, false, keep); got != want {
			t.Errorf("%q gives %q, want %q", in, got, want)
		}
	}
}

func TestTextPart(t *testing.T) {
	plain, html := part("plain", "7bit", "utf-8"), part("html", "7bit", "utf-8")
	attached := part("plain", "base64", "utf-8")
	attached.Extended = &imap.BodyStructureSinglePartExt{Disposition: &imap.BodyStructureDisposition{Value: "attachment"}}

	if path, p := textPart(plain); p != plain || path != nil {
		t.Errorf("single part: %v %v", path, p)
	}
	alt := &imap.BodyStructureMultiPart{Subtype: "alternative", Children: []imap.BodyStructure{html, plain}}
	if path, p := textPart(alt); p != plain || len(path) != 1 || path[0] != 2 {
		t.Errorf("alternative: %v %v", path, p)
	}
	onlyHTML := &imap.BodyStructureMultiPart{Subtype: "mixed", Children: []imap.BodyStructure{attached, html}}
	if path, p := textPart(onlyHTML); p != html || len(path) != 1 || path[0] != 2 {
		t.Errorf("html with a text attachment: %v %v", path, p)
	}
	empty := part("plain", "7bit", "utf-8")
	empty.Size = 0
	emptyAlt := &imap.BodyStructureMultiPart{Subtype: "alternative", Children: []imap.BodyStructure{empty, html}}
	if path, p := textPart(emptyAlt); p != html || len(path) != 1 || path[0] != 2 {
		t.Errorf("empty plain beside html: %v %v", path, p)
	}
	// Only the HTML stands in for a blank plain part, not a later plain part.
	later := &imap.BodyStructureMultiPart{Subtype: "mixed", Children: []imap.BodyStructure{emptyAlt, plain}}
	if _, p := textPart(later); p != html {
		t.Errorf("a plain part after an empty one and html: %v", p)
	}
	if _, p := textPart(&imap.BodyStructureMultiPart{Subtype: "mixed", Children: []imap.BodyStructure{empty, plain}}); p != empty {
		t.Errorf("a plain part after an empty one: %v", p)
	}
}

// A pool may ask for longer snippets, for a program that cuts them again after reading the
// rest of what it needs. It learns whether more text followed from a flag, never from the text:
// cut at the length, a fetch that stopped before the part ended, or a part that failed to
// decode part-way. Webmail's snippet is unchanged.
func TestSnippetLength(t *testing.T) {
	plain := part("plain", "7bit", "utf-8")
	long := strings.Repeat("word ", 100)
	if got, cut := snippet([]byte(long), plain, 320, false, nil); got != strings.TrimSpace(long[:320]) || !cut {
		t.Errorf("320: %q, cut %v", got, cut)
	}
	if got, cut := snippet([]byte(long), plain, snippetRunes, true, nil); got != strings.TrimSpace(long[:snippetRunes])+"…" || !cut {
		t.Errorf("webmail long: %q, cut %v", got, cut)
	}
	full := "Your code is" + strings.Repeat(" ", snippetFetch)
	if got, cut := snippet([]byte(full), plain, 320, false, nil); got != "Your code is" || !cut {
		t.Errorf("fetch cut: %q, cut %v", got, cut)
	}
	// A whole message that ends in "…" is not cut.
	for _, whole := range []string{"Thanks, talk soon…", "Short and complete.", "Done [" + CutMark + "]"} {
		if got, cut := snippet([]byte(whole), plain, 320, false, nil); got != whole || cut {
			t.Errorf("whole %q: %q, cut %v", whole, got, cut)
		}
		if got, _ := snippet([]byte(whole), plain, snippetRunes, true, nil); got != whole {
			t.Errorf("webmail %q: %q", whole, got)
		}
	}
	// A transfer encoding damaged part-way ends the text at the fault, which is cut there.
	b64 := part("plain", "base64", "utf-8")
	damaged := base64.StdEncoding.EncodeToString([]byte("482913\nis y")) + "!!!!" + base64.StdEncoding.EncodeToString([]byte("our Example verification code."))
	if got, cut := snippet([]byte(damaged), b64, 320, false, nil); !cut || !strings.HasPrefix(got, "482913") || strings.Contains(got, "verification") {
		t.Errorf("damaged: %q, cut %v", got, cut)
	}
	// Bytes trimmed before decoding, an incomplete base64 quantum or "=X" escape, are a fault.
	whole64 := base64.StdEncoding.EncodeToString([]byte("Ref 482913 is"))
	if got, cut := snippet([]byte(whole64+"eW"), b64, 320, false, nil); !cut || got != "Ref 482913 is" {
		t.Errorf("base64 trimmed: %q, cut %v", got, cut)
	}
	qp := part("plain", "quoted-printable", "utf-8")
	if got, cut := snippet([]byte("Ref 482913 is =4"), qp, 320, false, nil); !cut || got != "Ref 482913 is" {
		t.Errorf("qp trimmed: %q, cut %v", got, cut)
	}
	for _, whole := range [][]byte{[]byte(whole64[:16] + "\r\n" + whole64[16:] + "\r\n"), []byte("Ref 482913 is=\r\n"), []byte("Ref 482913 is=")} {
		enc := b64
		if whole[0] == 'R' {
			enc = qp
		}
		if got, cut := snippet(whole, enc, 320, false, nil); cut || got != "Ref 482913 is" {
			t.Errorf("whole %q: %q, cut %v", whole, got, cut)
		}
	}
	// A read that stops inside a dropped quote ends where the kept text was written.
	inQuote := "See you at 3.\n> " + strings.Repeat("old words ", snippetFetch/10)
	if got, cut := snippet([]byte(inQuote), plain, 320, false, nil); got != "See you at 3." || cut {
		t.Errorf("stopped in a quote: %q, cut %v", got, cut)
	}
	if got, cut := snippet([]byte(inQuote+"\nYour code"), plain, 320, false, nil); got != "See you at 3. Your code" || !cut {
		t.Errorf("stopped after a quote: %q, cut %v", got, cut)
	}
	s := newHeaderServer(t, nil)
	if s.pool.snippetLength() != snippetRunes {
		t.Errorf("default %d", s.pool.snippetLength())
	}
	s.pool.SnippetLength = 320
	if s.pool.snippetLength() != 320 {
		t.Errorf("set %d", s.pool.snippetLength())
	}
}
