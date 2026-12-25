package mailmcp

import (
	"index/suffixarray"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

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
	// msgUnreadable is the body of a message whose structure could not be read.
	msgUnreadable = pbmail.UnreadableText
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

// reading is a body's text. cut reports that it is not the whole body, which is too complex to
// convert (see compose.VisibleText). was is the text before each time hidden text was taken out
// of it, for keepMasks.
type reading struct {
	text string
	cut  bool
	was  []string
}

// readings is a message body as plain text, without what Postbox's rendering would hide from a
// person, or would hide but for the sanitiser removing the tag that hides it (see
// compose.DropHidden). An HTML body's hidden attribute becomes display:none first, because the
// sanitiser drops the attribute and the text would show; that rewrite runs only in the
// conversion helper (see convert), whose memory limit bounds the tree it builds.
//
// The rewrite can change what the body's style means: a style element moves, or its text is
// escaped. The first reading leaves out what the style as rewritten hides. If webmail's, the
// style as sent, is another one, a second reading leaves out what either hides, and the first says
// what the second may show (see keepShown).
//
// ok is false when the hidden attributes could not be rewritten, or the style sheet was cut for
// its length (render.MaxStyleSheet): the body is then not read at all, because its hidden text
// would show. A body of maxSourceBytes holds a sheet that long only when the sheet grows as it is
// read: a NUL becomes three bytes, and unhide writes the < of a style element inside an svg as
// four.
func readings(source string, html bool) (rs []reading, ok bool) {
	if !html {
		return []reading{{text: strings.TrimSpace(source)}}, true
	}
	doc, ok := unhide(source)
	if !ok {
		return nil, false
	}
	// source too, which is what webmail reads: unhide can take a long style element out, and the
	// rules after it, cut there, would count here.
	if render.StyleCut(source) || render.StyleCut(doc) {
		return nil, false
	}
	res := render.HTML(doc, render.Options{})
	sheets := []string{res.CSS}
	if doc != source {
		if sent := render.StyleSheet(source); sent != res.CSS {
			sheets = append(sheets, sent)
		}
	}
	var r reading
	r.text, r.cut = compose.VisibleText(res.HTML, res.CSS)
	for i := range sheets {
		more := sheets[1 : i+1]
		// source, not doc: a tree written back out does not always parse to the same tree.
		visible, dropCut := compose.DropHidden(source, res.CSS, more...)
		if visible != source || i > 0 {
			if doc, ok = unhide(visible); !ok {
				return nil, false
			}
			// The sheets stay the whole body's: their text can be among what was dropped.
			text, again := compose.VisibleText(render.HTML(doc, render.Options{}).HTML, res.CSS, more...)
			if i > 0 {
				// A space, so that what stood before and after a gap does not become one word.
				text = strings.ReplaceAll(text, compose.Dropped, compose.Dropped+" ")
			}
			// A cut conversion counts though a later one is whole: was then ends at the cut, and
			// what masks a number can be past it.
			r = reading{closeGaps(text), r.cut || again || dropCut, append(r.was, r.text)}
		}
		rs = append(rs, r)
	}
	return rs, true
}

// keepShown is s, a second reading, with each word that first, the first one, does not show as
// "[…]": a hidden text can be what masked a link's token, or what made a quote be left out.
func keepShown(s, first string) string {
	shown := suffixarray.New([]byte(first))
	return word.ReplaceAllStringFunc(s, func(w string) string {
		if shown.Lookup([]byte(w), 1) == nil {
			return "[…]"
		}
		return w
	})
}

var word = regexp.MustCompile(`\S+`)

var goneLine = regexp.MustCompile(`(?m)^[ \t]*` + compose.Dropped + `[ \t` + compose.Dropped + `]*(?:\n|\z)`)

// closeGaps takes compose.Dropped out of s, with the lines that hold nothing else. A number is
// kept two spaces from a letter or digit the text taken out parted it from: no number rule of
// redact reads across two, so the numbers of a table's cells are not taken for one.
func closeGaps(s string) string {
	parts := strings.Split(goneLine.ReplaceAllString(s, ""), compose.Dropped)
	var b strings.Builder
	last := ' ' // the last rune written
	for _, part := range parts {
		if part == "" {
			continue
		}
		next, _ := utf8.DecodeRuneInString(part)
		if unicode.IsDigit(last) && (unicode.IsDigit(next) || unicode.IsLetter(next)) || unicode.IsLetter(last) && unicode.IsDigit(next) {
			b.WriteString("  ")
		}
		b.WriteString(part)
		last, _ = utf8.DecodeLastRuneInString(part)
	}
	return strings.TrimSpace(blankLines.ReplaceAllString(b.String(), "\n\n"))
}

var blankLines = regexp.MustCompile(`\n{3,}`)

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

// setStyle puts display:none first in n's style.
func setStyle(n *nethtml.Node) {
	for i, a := range n.Attr {
		if strings.EqualFold(a.Key, "style") {
			n.Attr[i].Val = render.Hide(a.Val)
			return
		}
	}
	n.Attr = append(n.Attr, nethtml.Attribute{Key: "style", Val: render.Hide("")})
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
