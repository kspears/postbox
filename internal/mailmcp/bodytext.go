package mailmcp

import (
	"slices"
	"strings"

	nethtml "golang.org/x/net/html"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/render"
)

// Body length limits, in characters (spec, "Tools"). Kept small so a read sends no more of a
// mailbox than triage needs; truncated bodies are read on with uid and offset.
const (
	bodyLimit  = 4_000
	totalLimit = 16_000
)

// maxSourceBytes is the most of one message's body part the server reads, as sent and once
// decoded: far under Postbox's 4 MiB, because turning HTML into text holds about a hundred times
// its size in memory while it runs, and the container has 256 MiB. A longer body is read as its
// start, and the result says so.
const maxSourceBytes = 512 << 10

// The lines that end the text of a body not read whole: longer than maxSourceBytes, too
// complex to convert (compose.VisibleText), or with a broken transfer encoding.
const (
	msgBodyCut     = "[The rest of this message is too long to read here.]"
	msgBodyComplex = "[The rest of this message is too complex to read here.]"
	// msgUnreadable is the body of a message the mail server would not give the structure of.
	msgUnreadable = "[The mail server could not read this message.]"
	// msgConvertFailed is the body of a message the helper could not turn into text, within its
	// time and memory (see convert).
	msgConvertFailed = "[This message could not be turned into text.]"
	msgBodyDamaged   = "[The rest of this message could not be decoded.]"
)

// bodyEnd is the line that ends a body's text when it is not the whole body, or "".
func bodyEnd(src pbmail.Source, complex bool) string {
	switch {
	case complex:
		return msgBodyComplex
	case src.Truncated:
		return msgBodyCut
	case src.Damaged:
		return msgBodyDamaged
	}
	return ""
}

// bodyText is a message body as plain text, without what Postbox's rendering would hide from a
// person. An HTML body first goes through prepareHTML. cut reports that the text is not the
// whole body, which is too complex to convert (see compose.VisibleText).
func bodyText(source string, html bool) (text string, cut bool) {
	if !html {
		return strings.TrimSpace(source), false
	}
	if lower := strings.ToLower(source); strings.Contains(lower, "hidden") || strings.Contains(lower, "<head") || strings.Contains(lower, "/>") {
		source = prepareHTML(source)
	}
	res := render.HTML(source, render.Options{})
	return compose.VisibleText(res.HTML, res.CSS)
}

// inHead are the elements that may stand in a document's head; any other start tag ends it.
var inHead = map[string]bool{
	"base": true, "basefont": true, "bgsound": true, "link": true, "meta": true, "noframes": true,
	"noscript": true, "script": true, "style": true, "template": true, "title": true,
}

// headText are the elements of a head whose content is not the head's own: text in them does
// not end it, and a template's tags are its own.
var headText = map[string]bool{"noframes": true, "noscript": true, "script": true, "style": true, "template": true, "title": true}

// rawText are the elements after whose start tag x/net/html's tokenizer, as a browser, reads raw
// text up to the end tag, even when the start tag is written self-closed (<script/>).
var rawText = map[string]bool{
	"iframe": true, "noembed": true, "noframes": true, "noscript": true, "plaintext": true, "script": true,
	"style": true, "textarea": true, "title": true, "xmp": true,
}

// prepareHTML readies a body for the sanitiser, which drops the attribute hidden and drops the
// content of a head up to its end tag. Every element with the hidden attribute carries
// display:none in its style instead, so its text stays hidden. A head left open is closed where
// the HTML parsing rules close it: at a body tag, at a start tag that cannot be in a head, at
// text outside its title, style, script and the like, or at an end tag of body, html or br; a
// later head tag is dropped, as a browser ignores it. Otherwise the body would vanish with the
// head. A self-closed raw-text tag (<script/>) is written as a start tag, as the tokenizer reads
// it. It goes over the tags once and builds no tree, since it runs on mail before compose's
// work budget (see compose.VisibleText); every other byte stays as it was.
func prepareHTML(doc string) string {
	var b strings.Builder
	changed := false
	head := 0    // 0 before a head, 1 inside it, 2 after it
	inside := "" // the element of headText the tokenizer is in, within the head
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			break
		}
		raw := string(z.Raw()) // before TagName or Token, which lower the tag name in place
		start := tt == nethtml.StartTagToken || tt == nethtml.SelfClosingTagToken
		var t nethtml.Token
		var name string
		switch {
		case start:
			t = z.Token()
			name = t.Data
			if tt == nethtml.SelfClosingTagToken && rawText[name] {
				// The sanitiser would count it as no element, then its end tag as one, and show
				// a script's or style's raw text.
				t.Type, tt = nethtml.StartTagToken, nethtml.StartTagToken
				raw, changed = t.String(), true
			}
		case tt == nethtml.EndTagToken:
			n, _ := z.TagName()
			name = string(n)
		}
		closeHead := false
		switch {
		case inside != "":
			if tt == nethtml.EndTagToken && name == inside {
				inside = ""
			}
		case name == "head" && start:
			if head == 0 {
				head = 1
			} else {
				raw, changed = "", true
			}
		case name == "head":
			if head == 1 {
				head = 2
			} else {
				raw, changed = "", true
			}
		case head != 1:
		case start:
			if !inHead[name] {
				closeHead = true
			} else if headText[name] && tt == nethtml.StartTagToken {
				inside = name
			}
		case tt == nethtml.EndTagToken:
			closeHead = name == "body" || name == "html" || name == "br"
		case tt == nethtml.TextToken:
			closeHead = strings.TrimLeft(raw, " \t\n\f\r") != ""
		}
		if closeHead {
			b.WriteString("</head>")
			head, changed = 2, true
		}
		if start && raw != "" && unhide(&t) {
			changed = true
			raw = t.String()
		}
		b.WriteString(raw)
	}
	if !changed {
		return doc
	}
	return b.String()
}

// unhide moves t's hidden attribute, if it has one, into its style as display:none.
func unhide(t *nethtml.Token) bool {
	i := slices.IndexFunc(t.Attr, func(a nethtml.Attribute) bool { return a.Key == "hidden" })
	if i < 0 {
		return false
	}
	t.Attr = append(t.Attr[:i:i], t.Attr[i+1:]...)
	for i, a := range t.Attr {
		if a.Key == "style" {
			t.Attr[i].Val = "display:none;" + a.Val
			return true
		}
	}
	t.Attr = append(t.Attr, nethtml.Attribute{Key: "style", Val: "display:none"})
	return true
}

// cut returns text from character offset on, at most limit characters, and whether more
// follows.
func cut(text string, offset, limit int) (string, bool) {
	r := []rune(text)
	offset = min(max(offset, 0), len(r))
	r = r[offset:]
	if len(r) > limit {
		return string(r[:limit]), true
	}
	return string(r), false
}
