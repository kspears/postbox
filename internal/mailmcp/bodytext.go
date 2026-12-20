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
// person. An HTML body first goes through prepareHTML, which only hides more. cut reports that
// the text is not the whole body, which is too complex to convert (see compose.VisibleText).
func bodyText(source string, html bool) (text string, cut bool) {
	if !html {
		return strings.TrimSpace(source), false
	}
	prepared := source
	if strings.Contains(strings.ToLower(source), "hidden") {
		prepared = prepareHTML(source)
	}
	res := render.HTML(prepared, render.Options{})
	return compose.VisibleText(res.HTML, res.CSS)
}

// prepareHTML readies a body for the sanitiser, so that the text it shows is never more than
// Postbox's own rendering of the body shows: an element with the hidden attribute, which the
// sanitiser drops, carries display:none in its style instead, so its text stays hidden, but only
// when the sanitiser keeps the tag as written without the attribute (asked of the sanitiser once
// per distinct tag): a tag it would drop, kept, can change the tree, as an <a> inside an <a>
// closes the outer one. It goes over the tags once and builds no tree, since it runs on mail
// before compose's work budget (see compose.VisibleText); every other byte stays as it was.
func prepareHTML(doc string) string {
	var b strings.Builder
	changed := false
	keeps := map[string]bool{} // whether the sanitiser keeps a hidden tag, by the tag as written
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			break
		}
		raw := string(z.Raw()) // before Token, which lowers the tag name in place
		if tt == nethtml.StartTagToken || tt == nethtml.SelfClosingTagToken {
			t := z.Token()
			if hidden(t) {
				ok, seen := keeps[raw]
				if !seen {
					ok = render.KeepsStartTag(withoutHidden(t).String(), t.Data)
					keeps[raw] = ok
				}
				if ok {
					unhide(&t)
					raw, changed = t.String(), true
				}
			}
		}
		b.WriteString(raw)
	}
	if !changed {
		return doc
	}
	return b.String()
}

// hidden reports whether t carries the hidden attribute.
func hidden(t nethtml.Token) bool {
	return slices.ContainsFunc(t.Attr, func(a nethtml.Attribute) bool { return a.Key == "hidden" })
}

// withoutHidden is t without its hidden attribute, as Postbox's sanitiser, which drops that
// attribute, reads it.
func withoutHidden(t nethtml.Token) nethtml.Token {
	t.Attr = slices.DeleteFunc(slices.Clone(t.Attr), func(a nethtml.Attribute) bool { return a.Key == "hidden" })
	return t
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
