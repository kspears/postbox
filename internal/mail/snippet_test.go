package mail

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
)

func part(subtype, encoding, charset string) *imap.BodyStructureSinglePart {
	return &imap.BodyStructureSinglePart{Type: "text", Subtype: subtype, Encoding: encoding, Params: map[string]string{"charset": charset}}
}

func TestSnippet(t *testing.T) {
	long := strings.Repeat("word ", 100)
	b64 := base64.StdEncoding.EncodeToString([]byte("Hello from base64, café included."))
	tests := []struct {
		name string
		raw  string
		part *imap.BodyStructureSinglePart
		want string
	}{
		{"plain", "Hi Alice,\r\n\r\nThe fence  is   fixed.\r\n", part("plain", "7bit", "utf-8"), "Hi Alice, The fence is fixed."},
		{"quoted lines dropped", "Sounds good.\r\n> earlier text\r\n> more\r\n", part("plain", "7bit", "utf-8"), "Sounds good."},
		{"quoted-printable cut mid escape", "Caf=C3=A9 opens soon=\r\n and=C", part("plain", "quoted-printable", "utf-8"), "Café opens soon and"},
		{"base64 cut mid quantum", b64[:len(b64)-3], part("plain", "base64", "utf-8"), "Hello from base64, café included"},
		{"latin-1", "Caf\xe9", part("plain", "8bit", "iso-8859-1"), "Café"},
		{"html", "<html><head><style>p{}</style></head><body><p>Hello&nbsp;<b>there</b></p><script>x()</script></body></html>", part("html", "7bit", "utf-8"), "Hello there"},
		{"html head cut off by the fetch", "<html><head><style>body{color:red} .a{margin:0}", part("html", "7bit", "utf-8"), ""},
		{"html tag cut off by the fetch", "<body><p>Read this</p><a href=\"https://exa", part("html", "7bit", "utf-8"), "Read this"},
		{"head left open before the body", "<html><head><title>x</title><meta charset=utf-8><body><p>Body text</p>", part("html", "7bit", "utf-8"), "Body text"},
		{"head without a body yet", "<html><head><title>Hi</title></head><table><tr><td>Cell</td></tr></table>", part("html", "7bit", "utf-8"), "Cell"},
		{"outlook conditional comment", "<html><head><title></title><!--[if mso]><xml><o:PixelsPerInch>96</o:PixelsPerInch></xml><![endif]--><style>p{}", part("html", "7bit", "utf-8"), ""},
		{"comment in the body", "<body><!--[if mso]><table><tr><td>mso only</td></tr></table><![endif]--><p>Shown</p>", part("html", "7bit", "utf-8"), "Shown"},
		{"downlevel-revealed comment", "<body><!--[if !mso]><!--><p>Not Outlook</p><!--<![endif]-->", part("html", "7bit", "utf-8"), "Not Outlook"},
		{"empty comment", "<body><p>A</p><!--><p>Visible</p><!-- c --><p>B</p>", part("html", "7bit", "utf-8"), "A Visible B"},
		{"comment cut off by the fetch", "<body><p>Shown</p><!--[if mso]><xml>96", part("html", "7bit", "utf-8"), "Shown"},
		{"comment opener inside a script", "<body><script>if(a<!--b)x()</script><p>Visible</p>", part("html", "7bit", "utf-8"), "Visible"},
		{"header is not head", "<body><header>Top</header><p>Rest</p>", part("html", "7bit", "utf-8"), "Top Rest"},
		{"noscript hidden", "<body><noscript>Enable JS</noscript><p>Real</p>", part("html", "7bit", "utf-8"), "Real"},
		{"quoted attribute with >", "<body><img alt=\"a > b\" src=x><p>Real</p>", part("html", "7bit", "utf-8"), "Real"},
		{"text starting with > in html", "<body><div>&gt; Track your order</div>\n<p>Ships today</p>", part("html", "7bit", "utf-8"), "> Track your order Ships today"},
		{"dotted capital I before the body", "<html><head><title>İndirim İlk</title></head><body bgcolor=\"#fff\"><p>Merhaba</p>", part("html", "8bit", "utf-8"), "Merhaba"},
		{"html labelled text/plain", "\r\n<!DOCTYPE html><html><head><title>x</title></head><body><p>Real text</p>", part("plain", "7bit", "utf-8"), "Real text"},
		{"html labelled text/plain after a BOM", "\ufeff<html><head></head><body><p>Real</p>", part("plain", "8bit", "utf-8"), "Real"},
		{"plain text that mentions html", "<html> starts a page, as the docs say", part("plain", "7bit", "utf-8"), "<html> starts a page, as the docs say"},
		{"zero-width filler dropped", "Sale ends today \u200c\u034f \u200c\u00ad \ufeff\u200c done", part("plain", "8bit", "utf-8"), "Sale ends today done"},
		{"joiners inside words kept", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645 \U0001F468\u200d\U0001F469\u200d\U0001F467", part("plain", "8bit", "utf-8"), "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645 \U0001F468\u200d\U0001F469\u200d\U0001F467"},
		{"long text is cut", long, part("plain", "7bit", "utf-8"), strings.TrimSpace(long[:snippetRunes]) + "…"},
		{"invalid UTF-8 removed", "ok \xff\xfe there", part("plain", "8bit", "utf-8"), "ok there"},
	}
	for _, tt := range tests {
		if got := snippet([]byte(tt.raw), tt.part); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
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
}
