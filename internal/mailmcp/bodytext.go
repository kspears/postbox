package mailmcp

import (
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
// convert (see compose.VisibleText). was is the text with what DropHidden took out still in it,
// for keepMasks, or empty when it took nothing.
type reading struct {
	text string
	cut  bool
	was  string
}

// readings is a message body as plain text, without what Postbox's rendering would hide from a
// person, or would hide but for the sanitiser removing the tag that hides it (see
// compose.DropHidden). An HTML body's hidden attribute becomes display:none first, because the
// sanitiser drops the attribute and the text would show; that rewrite runs only in the
// conversion helper (see convert), whose memory limit bounds the tree it builds.
//
// The rewrite can change what the body's style means, as a style element moves or its text is
// escaped, and how its tags nest. The first reading is of the body as rewritten. A second is made
// when webmail, which renders the body as sent, in a page of its own, hides more (see
// compose.DropUnseen), or when the first has the address of a link no part of which is seen. It leaves that out too, and shows no
// word more often than the first (see keepShown).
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
	sent := res.CSS
	if doc != source {
		sent = render.StyleSheet(source)
	}
	raw, cut, unsure := compose.VisibleText(res.HTML, res.CSS)
	// source, not doc: a tree written back out does not always parse to the same tree.
	visible, dropCut := compose.DropHidden(source, res.CSS)
	first := reading{text: raw, cut: cut}
	// read converts what DropHidden left. The sheets stay the whole body's: their text can be
	// among what was dropped.
	read := func(visible string, more ...string) (text string, cut, ok bool) {
		doc, ok := unhide(visible)
		if !ok {
			return "", false, false
		}
		text, cut, unsure = compose.VisibleText(render.HTML(doc, render.Options{}).HTML, res.CSS, more...)
		return text, cut, true
	}
	if visible != source {
		var again bool
		if raw, again, ok = read(visible); !ok {
			return nil, false
		}
		// A cut first conversion counts though this one is whole: was then ends at the cut, and
		// what masks a number can be past it.
		first = reading{text: closeGaps(raw), cut: cut || again || dropCut, was: first.text}
	}
	seen, seenCut := source, false
	if doc != source || unsure {
		seen, seenCut = compose.DropUnseen(source, unhide, res.CSS, sent)
	}
	more := seen != source || sent != res.CSS
	if !more && !unsure {
		return []reading{first}, true
	}
	if more {
		visible, dropCut = compose.DropHidden(seen, res.CSS, sent)
	}
	text, again, ok := read(visible, sent)
	if !ok {
		return nil, false
	}
	cut = first.cut || again || dropCut || seenCut
	if text == raw && cut == first.cut {
		return []reading{first}, true // webmail hides nothing more
	}
	// A space, so that what stood before and after a gap the first does not have does not become
	// one word.
	const parted = compose.Dropped + " "
	if more {
		text = strings.ReplaceAll(text, compose.Dropped, parted)
	}
	text = closeGaps(strings.ReplaceAll(text, compose.Gap, parted))
	return []reading{first, {text: text, cut: cut}}, true
}

// keepShown is s, a second reading, with each word it shows more often than first, the first one,
// as "[…]": a hidden text can be what masked a link's token or a number, or what made a quote be
// left out. Whole words, as a gap can part a masked one into pieces that stand in others.
func keepShown(s, first string) string {
	left := count(word, first)
	return word.ReplaceAllStringFunc(s, func(w string) string {
		if left[w] == 0 {
			return "[…]"
		}
		left[w]--
		return w
	})
}

// word is a link's address, which can stand against the word after it and have a mask with a space
// in it, or any other word.
var word = regexp.MustCompile(`<(?:\[\w+ ••\d+\]|[^\s\p{Z}>])+>|[^\s\p{Z}]+`)

var goneLine = regexp.MustCompile(`(?m)^[ \t]*` + compose.Dropped + `[ \t` + compose.Dropped + `]*(?:\n|\z)`)

// wideGap is two characters of white space with a tab, which text from HTML has nowhere else, so
// that compose.LayOut leaves a wide gap there.
const wideGap = " \t"

// closeGaps takes compose.Dropped out of s, with the lines that hold nothing else. A number is
// kept a wideGap from a letter or digit the text taken out parted it from: no number rule of redact
// reads across one, so the numbers of a table's cells are not taken for one.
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
			b.WriteString(wideGap)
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
