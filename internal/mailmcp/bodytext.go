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
// person, or would hide but for the sanitiser removing the tag that hides it (see
// compose.DropHidden). An HTML body's hidden attribute becomes display:none first, because the
// sanitiser drops the attribute and the text would show; that rewrite runs only in the
// conversion helper (see convert), whose memory limit bounds the tree it builds. cut reports
// that the text is not the whole body, which is too complex to convert (see compose.VisibleText).
// codeHidden reports that a code word (see redactCodes) went with a removed tag's text, so a
// code it named can stand in text without it. ok is false when the hidden attributes could not
// be rewritten: the body is then not read at all, because its hidden text would show.
func bodyText(source string, html bool) (text string, cut, codeHidden, ok bool) {
	if !html {
		return strings.TrimSpace(source), false, false, true
	}
	doc, ok := unhide(source)
	if !ok {
		return "", false, false, false
	}
	res := render.HTML(doc, render.Options{})
	text, cut = compose.VisibleText(res.HTML, res.CSS)
	// source, not doc: a tree written back out does not always parse to the same tree.
	visible, dropCut := compose.DropHidden(source, res.CSS)
	if visible == source {
		return text, cut, false, true
	}
	if doc, ok = unhide(visible); !ok {
		return "", false, false, false
	}
	before := codeWords(text)
	// The sheet stays the whole body's: its text can be among what was dropped.
	text, cut = compose.VisibleText(render.HTML(doc, render.Options{}).HTML, res.CSS)
	return text, cut || dropCut, codeWords(text) < before, true
}

// unhide is unhideAttribute for a body that may have the attribute.
func unhide(doc string) (string, bool) {
	if !strings.Contains(strings.ToLower(doc), "hidden") {
		return doc, true
	}
	return unhideAttribute(doc)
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
