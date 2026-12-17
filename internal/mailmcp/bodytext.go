package mailmcp

import (
	"context"
	"strings"

	nethtml "golang.org/x/net/html"

	"github.com/kspears/postbox/internal/compose"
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

// msgBodyCut ends the text of a body longer than maxSourceBytes.
const msgBodyCut = "[The rest of this message is too long to read here.]"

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

// bodyText is a message body as plain text, without what Postbox's rendering would hide from a
// person. An HTML body's hidden attribute becomes display:none first, because the sanitiser
// drops the attribute and the text would show.
func bodyText(source string, html bool) string {
	if !html {
		return strings.TrimSpace(source)
	}
	if strings.Contains(strings.ToLower(source), "hidden") {
		source = unhideAttribute(source)
	}
	res := render.HTML(source, render.Options{})
	return compose.VisibleText(res.HTML, res.CSS)
}

// unhideAttribute rewrites every element with the hidden attribute to carry display:none in its
// style instead.
func unhideAttribute(doc string) string {
	root, err := nethtml.Parse(strings.NewReader(doc))
	if err != nil {
		return doc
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
		return doc
	}
	var b strings.Builder
	if err := nethtml.Render(&b, root); err != nil {
		return doc
	}
	return b.String()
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
