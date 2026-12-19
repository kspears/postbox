package mailmcp

import (
	"index/suffixarray"
	"regexp"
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
	prepared, recount := source, false
	if lower := strings.ToLower(source); strings.Contains(lower, "hidden") || strings.Contains(lower, "/>") {
		prepared, recount = prepareHTML(source)
	}
	res := render.HTML(prepared, render.Options{})
	text, cut = compose.VisibleText(res.HTML, res.CSS)
	if recount {
		text = keepShown(text, source)
	}
	return text, cut
}

// selfClosedStart are the elements whose content is not shown and that a browser opens even
// when the tag is written self-closed (<script/>, <template/>): the raw-text elements of
// x/net/html's tokenizer, after which it reads raw text to the end tag as after a start tag,
// and the non-void elements of render.NotContent.
var selfClosedStart = map[string]bool{
	"head": true, "iframe": true, "math": true, "noembed": true, "noframes": true, "noscript": true,
	"object": true, "plaintext": true, "script": true, "style": true, "svg": true, "template": true,
	"textarea": true, "title": true, "xmp": true,
}

// prepareHTML readies a body for the sanitiser, so that the text it shows is never more than
// Postbox's own rendering of the body shows. Every element with the hidden attribute, which the
// sanitiser drops, carries display:none in its style instead, so its text stays hidden. A
// self-closed tag of selfClosedStart is written as a start tag, so what follows it is not shown
// up to its end tag, as in a browser. recount reports such a tag whose content the sanitiser
// skips by counting (all but script and style): the counts then differ from those of the body
// as written, and bodyText keeps only text the body's own rendering shows. A head left open
// hides what follows, as it does in Postbox's reader. It goes over the tags once and builds no
// tree, since it runs on mail before compose's work budget (see compose.VisibleText); every
// other byte stays as it was.
func prepareHTML(doc string) (out string, recount bool) {
	var b strings.Builder
	changed := false
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			break
		}
		raw := string(z.Raw()) // before Token, which lowers the tag name in place
		if tt == nethtml.StartTagToken || tt == nethtml.SelfClosingTagToken {
			t := z.Token()
			rewrite := tt == nethtml.SelfClosingTagToken && selfClosedStart[t.Data]
			if rewrite {
				t.Type = nethtml.StartTagToken
				recount = recount || render.NotContent(t.Data) && t.Data != "script" && t.Data != "style"
			}
			if unhide(&t) || rewrite {
				raw, changed = t.String(), true
			}
		}
		b.WriteString(raw)
	}
	if !changed {
		return doc, false
	}
	return b.String(), recount
}

// keepShown is text without the runs of letters or digits that the rendering of source, as
// written, does not show. A suffix array of that rendering's text keeps each look-up short.
func keepShown(text, source string) string {
	res := render.HTML(source, render.Options{})
	plain, _ := compose.VisibleText(res.HTML, res.CSS)
	shown := suffixarray.New([]byte(plain))
	return textRun.ReplaceAllStringFunc(text, func(run string) string {
		if len(shown.Lookup([]byte(run), 1)) > 0 {
			return run
		}
		return ""
	})
}

// textRun is a run of letters or digits.
var textRun = regexp.MustCompile(`[\p{L}\p{N}]+`)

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
