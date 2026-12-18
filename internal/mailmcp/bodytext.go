package mailmcp

import (
	"context"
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
	msgUnreadable  = "[The mail server could not read this message.]"
	msgBodyDamaged = "[The rest of this message could not be decoded.]"
)

// maxConversions is how many bodies are turned into text at once across the process: about
// 50 MB each at most, with the processor shared anyway.
const maxConversions = 2

var conversions = make(chan struct{}, maxConversions)

// convert runs f, which turns a fetched body into text, once fewer than maxConversions others
// are running. It waits as long as ctx allows.
func convert(ctx context.Context, f func()) error {
	select {
	case conversions <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-conversions }()
	f()
	return nil
}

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
// drops the attribute and the text would show. cut reports that the text is not the whole
// body, which is too complex to convert (see compose.VisibleText).
func bodyText(source string, html bool) (text string, cut bool) {
	if !html {
		return strings.TrimSpace(source), false
	}
	if strings.Contains(strings.ToLower(source), "hidden") {
		source = unhideAttribute(source)
	}
	res := render.HTML(source, render.Options{})
	return compose.VisibleText(res.HTML, res.CSS)
}

// unhideAttribute rewrites every element with the hidden attribute to carry display:none in its
// style instead. It goes over the tags once and builds no tree, since it runs on mail before
// compose's work budget (see compose.VisibleText); every other byte stays as it was.
func unhideAttribute(doc string) string {
	var b strings.Builder
	found := false
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			break
		}
		raw := string(z.Raw()) // before Token, which lowers the tag name in place
		if tt == nethtml.StartTagToken || tt == nethtml.SelfClosingTagToken {
			if t := z.Token(); unhide(&t) {
				found = true
				raw = t.String()
			}
		}
		b.WriteString(raw)
	}
	if !found {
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
