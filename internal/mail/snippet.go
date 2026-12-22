package mail

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	nethtml "golang.org/x/net/html"

	"github.com/kspears/postbox/internal/render"
)

const (
	// Bytes of the body part read for a snippet, as sent (base64 decodes to three quarters).
	// HTML mail often spends its first 10 to 20 KB on the head and layout tables before any
	// text. One size for every part keeps one FETCH per part path; a short plain part sends
	// only what it has.
	snippetFetch = 32 << 10
	snippetRunes = 160 // longest snippet shown, unless the pool sets SnippetLength
)

// textAt is where a message's text part is, and what reading it needs: what textPart picks,
// without the rest of the structure, which can hold the envelopes of attached messages.
type textAt struct {
	uid  imap.UID
	path []int
	part *imap.BodyStructureSinglePart // its type, encoding and parameters only
}

// textOf is textAt for the message uid of structure bs, and false when it has no text part.
func textOf(uid imap.UID, bs imap.BodyStructure) (textAt, bool) {
	path, part := textPart(bs)
	if part == nil {
		return textAt{}, false
	}
	return textAt{uid, path, &imap.BodyStructureSinglePart{
		Type: part.Type, Subtype: part.Subtype, Params: part.Params, Encoding: part.Encoding,
	}}, true
}

// snippetText is the start of a message's text, and whether more of it followed.
type snippetText struct {
	text string
	cut  bool
}

// snippets returns the start of each message's text, keyed by UID.
func (c *Conn) snippets(texts []textAt) (map[imap.UID]snippetText, error) {
	type want struct {
		part    *imap.BodyStructureSinglePart
		section *imap.FetchItemBodySection
	}
	wanted := map[imap.UID]want{}
	sections := map[string]*imap.FetchItemBodySection{}
	for _, m := range texts {
		// One section per part path, shared by every message whose text sits at that path.
		key := fmt.Sprint(m.path)
		s := sections[key]
		if s == nil {
			s = section(m.path, snippetFetch)
			sections[key] = s
		}
		wanted[m.uid] = want{part: m.part, section: s}
	}
	out := map[imap.UID]snippetText{}
	if len(wanted) == 0 {
		return out, nil
	}
	// A pool that sets SnippetLength reads a snippet's cut from the flag; webmail reads it
	// from the "…" a snippet cut by length ends in.
	runes, marked := snippetRunes, true
	if c.pool != nil {
		runes, marked = c.pool.snippetLength(), c.pool.SnippetLength == 0
	}

	// One FETCH per distinct section, so no message is asked for a part it does not have. They
	// run one after another: go-imap cannot say which of several pipelined FETCHes an untagged
	// answer belongs to.
	bySection := map[*imap.FetchItemBodySection]imap.UIDSet{}
	for uid, w := range wanted {
		set := bySection[w.section]
		set.AddNum(uid)
		bySection[w.section] = set
	}
	for s, uids := range bySection {
		bufs, err := c.Fetch(uids, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{s}}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			raw := b.FindBodySection(s)
			text, cut := snippet(raw, wanted[b.UID].part, runes, marked)
			out[b.UID] = snippetText{text, cut}
		}
	}
	return out, nil
}

// textPart picks the part a person would read first: the first non-empty text/plain part that
// is not an attachment, else the first such text/html part. path is nil for a single-part message.
func textPart(bs imap.BodyStructure) (path []int, part *imap.BodyStructureSinglePart) {
	if bs == nil {
		return nil, nil
	}
	var htmlPath []int
	var htmlPart *imap.BodyStructureSinglePart
	bs.Walk(func(p []int, s imap.BodyStructure) bool {
		single, ok := s.(*imap.BodyStructureSinglePart)
		if !ok || part != nil {
			return part == nil
		}
		if isAttachment(single) {
			return true
		}
		switch strings.ToLower(single.MediaType()) {
		case "text/plain":
			// Some senders send an empty plain part beside the HTML one.
			if single.Size > 0 {
				path, part = slices.Clone(p), single
			}
		case "text/html":
			if htmlPart == nil {
				htmlPath, htmlPart = slices.Clone(p), single
			}
		}
		return part == nil
	})
	if part == nil {
		path, part = htmlPath, htmlPart
	}
	// A single-part message is fetched as BODY[TEXT], not BODY[1].
	if _, multi := bs.(*imap.BodyStructureMultiPart); !multi {
		path = nil
	}
	return path, part
}

var quotedLines = regexp.MustCompile(`(?m)^\s*>.*$`)

// markup finds a common HTML tag, as some senders leave in a plain part: a paragraph, a line
// break, a link, a table cell. The name must end at a space, a slash or the bracket, so an
// address in angle brackets (<a@example.com>) is not a tag, and the attributes must close on
// the same line within 1000 characters (room for a tracking link), so a stray "<a few" does not
// swallow what follows.
var markup = regexp.MustCompile(`(?i)</?(?:a|b|br|div|em|font|h[1-6]|hr|i|img|li|ol|p|span|strong|table|tbody|td|th|tr|u|ul)(?:\s[^<>\n]{0,1000})?/?>`)

// plainMarkup drops the tags from a plain part that holds two or more, and decodes its
// entities. A single tag may be one the sender wrote about, so it stays.
func plainMarkup(text string) string {
	if len(markup.FindAllStringIndex(text, 2)) < 2 {
		return text
	}
	return nethtml.UnescapeString(markup.ReplaceAllString(text, " "))
}

// htmlText reduces the start of an HTML document to its text, leaving out the elements whose
// text is never content (render.NotContent), and stops once it has more than a snippet's
// worth, runes characters. The tokenizer follows a browser's rules for comments (Outlook's conditional ones hold
// text such as "96"), raw-text elements and quoted attributes, and drops a tag or comment the
// fetch cut off. Text hidden by CSS stays: a sender's hidden preheader is meant as the preview.
func htmlText(doc string, runes int) string {
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	var b strings.Builder
	var open []string // the non-content elements around the current token, innermost last
	shown := 0
	for shown <= runes {
		tt := z.Next()
		switch tt {
		case nethtml.ErrorToken:
			return b.String()
		case nethtml.TextToken:
			if len(open) > 0 {
				continue
			}
			text := z.Text()
			b.Write(text)
			b.WriteByte(' ')
			for _, r := range string(text) {
				if r != utf8.RuneError && !unicode.IsSpace(r) && !invisibleRune(r) {
					shown++
				}
			}
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)
			// As in a browser, a head left open ends at <body> or at a tag a head cannot hold.
			if tag == "body" || len(open) == 1 && open[0] == "head" && !slices.Contains(headElements, tag) {
				open = open[:0]
			}
			if tt == nethtml.StartTagToken && render.NotContent(tag) {
				open = append(open, tag)
			}
		case nethtml.EndTagToken:
			name, _ := z.TagName()
			if i := slices.Index(open, string(name)); i >= 0 {
				open = open[:i]
			}
		}
	}
	return b.String()
}

// headElements are the elements a head may hold.
var headElements = []string{"base", "link", "meta", "noscript", "script", "style", "template", "title"}

// isHTML reports whether a body part's text is to be read as HTML: it says so, or its text is
// an HTML document whatever its label.
func isHTML(part *imap.BodyStructureSinglePart, text string) bool {
	return strings.EqualFold(part.Subtype, "html") || looksLikeHTML(text)
}

// looksLikeHTML reports a document that is HTML whatever its part says: some senders label
// their HTML text/plain.
func looksLikeHTML(text string) bool {
	doc := strings.TrimLeft(text[:min(len(text), 4096)], " \t\r\n\ufeff")
	starts := func(prefix string) bool {
		return len(doc) >= len(prefix) && strings.EqualFold(doc[:len(prefix)], prefix)
	}
	if !starts("<!doctype html") && !starts("<html") && !starts("<?xml") {
		return false
	}
	doc = strings.ToLower(doc)
	// An XML document is HTML only when it is XHTML.
	if starts("<?xml") && !strings.Contains(doc, "<html") {
		return false
	}
	return headOrBody.MatchString(doc)
}

// headOrBody finds a head or body start tag, not a <header>.
var headOrBody = regexp.MustCompile(`<(?:head|body)[\s/>]`)

// invisible reports a word made only of the zero-width characters bulk mail pads its preview
// text with. Such characters inside a word (a Persian ZWNJ, an emoji ZWJ sequence) stay.
func invisible(word string) bool {
	for _, r := range word {
		if !invisibleRune(r) {
			return false
		}
	}
	return true
}

func invisibleRune(r rune) bool { return unicode.Is(unicode.Cf, r) || r == '\u034f' }

// snippet turns the first bytes of a body part into a line of plain text, at most runes
// characters, and reports whether more of the text followed: it was cut at runes, the fetch
// stopped before the part ended, or decoding failed part-way. With marked, a text cut at runes
// ends in "…", as webmail shows it.
func snippet(raw []byte, part *imap.BodyStructureSinglePart, runes int, marked bool) (string, bool) {
	more := len(raw) >= snippetFetch
	// The fetch stops part-way, possibly inside a base64 quantum or a "=XX" escape: trim to
	// what decodes, then decode as a whole body would be. Data trimmed is a fault the decoder
	// would have met; a soft line break's "=" is not data.
	trimmed := false
	switch strings.ToLower(part.Encoding) {
	case "base64":
		raw = bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, raw)
		n := len(raw) / 4 * 4
		trimmed = len(bytes.Trim(raw[n:], "=")) > 0
		raw = raw[:n]
	case "quoted-printable":
		if i := bytes.LastIndexByte(raw, '='); i >= 0 && len(raw)-i < 3 {
			trimmed = len(bytes.TrimSpace(raw[i+1:])) > 0
			raw = raw[:i]
		}
	}
	decoded, err := io.ReadAll(textDecoder(bytes.NewReader(raw), part)) // keep what decoded
	more = more || err != nil || trimmed

	text := string(decoded)
	if isHTML(part, text) {
		text = htmlText(text, runes)
	} else {
		// A read that stops in a quoted line, which goes, ends where the kept text was written.
		last := strings.TrimRightFunc(text, unicode.IsSpace)
		more = more && !quotedLines.MatchString(last[strings.LastIndexByte(last, '\n')+1:])
		text = plainMarkup(quotedLines.ReplaceAllString(text, ""))
	}
	text = strings.ToValidUTF8(text, "")
	// Fields splits on every Unicode space, the non-breaking one included.
	words := slices.DeleteFunc(strings.Fields(text), invisible)
	text = strings.Join(words, " ")
	if utf8.RuneCountInString(text) > runes {
		cut := 0
		for range runes {
			_, size := utf8.DecodeRuneInString(text[cut:])
			cut += size
		}
		text, more = strings.TrimSpace(text[:cut]), true
		if marked {
			text += "…"
		}
	}
	return text, more && text != ""
}
