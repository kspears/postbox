package mailmcp

import (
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
// person. An HTML body's hidden attribute becomes display:none first, because the sanitiser
// drops the attribute and the text would show; this is origin/main's code, and it runs only in
// the conversion helper (see convert), whose memory limit bounds the tree it builds. cut reports
// that the text is not the whole body, which is too complex to convert (see compose.VisibleText).
// ok is false when the hidden attributes could not be rewritten: the body is then not read at
// all, because its hidden text would show.
func bodyText(source string, html bool) (text string, cut, ok bool) {
	if !html {
		return strings.TrimSpace(source), false, true
	}
	if strings.Contains(strings.ToLower(source), "hidden") {
		if source, ok = unhideAttribute(source); !ok {
			return "", false, false
		}
	}
	res := render.HTML(source, render.Options{})
	text, cut = compose.VisibleText(res.HTML, res.CSS)
	return text, cut, true
}

// unhideAttribute rewrites every element with the hidden attribute to carry display:none in its
// style instead. It reports false when the body cannot be parsed, which is one nested deeper
// than the parser allows, or written back: origin/main reads such a body as it was sent, hidden
// text included.
func unhideAttribute(doc string) (string, bool) {
	root, err := nethtml.Parse(strings.NewReader(doc))
	if err != nil {
		return "", false
	}
	found := false
	var walk func(*nethtml.Node)
	walk = func(n *nethtml.Node) {
		if n.Type == nethtml.ElementNode {
			for i, a := range n.Attr {
				if strings.EqualFold(a.Key, "hidden") {
					n.Attr = append(n.Attr[:i], n.Attr[i+1:]...)
					setStyle(n)
					found = true
					break
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	if !found {
		return doc, true
	}
	var b strings.Builder
	if err := nethtml.Render(&b, root); err != nil {
		return "", false
	}
	return b.String(), true
}

func setStyle(n *nethtml.Node) {
	for i, a := range n.Attr {
		if strings.EqualFold(a.Key, "style") {
			n.Attr[i].Val = "display:none;" + a.Val
			return
		}
	}
	n.Attr = append(n.Attr, nethtml.Attribute{Key: "style", Val: "display:none"})
}

// cut returns text from character offset on, at most limit characters, and whether more
// follows. It walks text rather than converting it to runes, so a long text is not copied;
// each byte that is not UTF-8 counts as one character and becomes U+FFFD, as in a conversion.
func cut(text string, offset, limit int) (string, bool) {
	offset = max(offset, 0)
	var b strings.Builder
	n := 0
	for _, r := range text {
		switch {
		case n < offset:
		case n-offset < limit:
			b.WriteRune(r)
		default:
			return b.String(), true
		}
		n++
	}
	return b.String(), false
}
