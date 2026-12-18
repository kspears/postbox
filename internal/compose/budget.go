package compose

import (
	"math/rand/v2"
	"strconv"
	"strings"

	nethtml "golang.org/x/net/html"
)

// The work one HTML document may cost to turn into text. The parser does more than linear work
// for some shapes of HTML a sender can write, and the steps after it walk what it builds, so
// rather than trust each step to be linear, budget counts what drives that work, with the
// parser's own tokenizer, before anything is built. A document past a budget is turned into
// text up to the tag that passes it, and the text is marked as cut.
//
// So that budget reads exactly the tags the parser reads, the parser is given budget's copy of
// the document, written back token by token, rather than the document itself. Its text holds no
// "<", written &lt; instead, so the parser can never read a tag where budget read text.
//
// The tokenizer alone cannot tell everywhere how the parser will read what follows a tag: the
// text of a <style>, <title> or their kin is raw text in HTML and markup in SVG or MathML, and
// <![CDATA[ starts a CDATA section only in SVG or MathML. So budget guesses, starting from HTML,
// and marks each such place in its copy; parseBudgeted checks the guesses in the tree the parser
// builds, and reads a document with a wrong guess again with the parser's answer, as many as
// maxReadings times. Raw text both read as raw has its escaping undone in the tree, so the text
// is the document's.
//
// Ordinary mail stays far inside each: a large newsletter has a few thousand elements, a few
// attributes each, tens of kilobytes of style, and closes most of its formatting elements.
const (
	maxElements   = 50_000
	maxAttributes = 150_000
	// maxStyleBytes is the text of style elements and style attributes together.
	maxStyleBytes = 512 << 10
	// maxCopies bounds the formatting elements the parser may copy, weighed by what each
	// carries (see tally). One left open is copied into each block after the one it was in, so
	// 400 left open before 2,000 paragraphs make 800,000 copies. A weight is about the memory of
	// an element or of an attribute, so the copies take some tens of megabytes at most; a large
	// newsletter weighs 250,000.
	maxCopies = 600_000
	// maxListWork bounds the parser's scans of its list of formatting elements.
	maxListWork = 20_000_000
	// copyBytes is the attribute bytes that cost a copy as much as one more attribute: a copy
	// shares its values with the element copied, but the steps after the parser read them again
	// for each copy, a style to decide what it hides, an address to write after a link.
	copyBytes = 64
	// maxReadings bounds how many times a document is read to settle budget's guesses.
	maxReadings = 4
)

// Raw text: what the tokenizer reads after these start tags, until the matching end tag.
const (
	rawText = 1 + iota // entities are not decoded
	rcdata             // entities are decoded (title, textarea)
	cdata              // a CDATA section
)

var rawTags = map[string]int{
	"iframe": rawText, "noembed": rawText, "noframes": rawText, "noscript": rawText, "plaintext": rawText,
	"script": rawText, "style": rawText, "xmp": rawText, "textarea": rcdata, "title": rcdata,
}

// svgHTML and mathHTML hold the SVG and MathML elements whose content the parser reads as
// HTML (and a MathML annotation-xml whose encoding is HTML); breakout holds the start tags that
// end SVG or MathML content (and font with color, face or size).
var (
	svgHTML  = map[string]bool{"foreignobject": true, "desc": true, "title": true}
	mathHTML = map[string]bool{"mi": true, "mo": true, "mn": true, "ms": true, "mtext": true}
	breakout = map[string]bool{
		"b": true, "big": true, "blockquote": true, "body": true, "br": true, "center": true, "code": true,
		"dd": true, "div": true, "dl": true, "dt": true, "em": true, "embed": true, "h1": true, "h2": true,
		"h3": true, "h4": true, "h5": true, "h6": true, "head": true, "hr": true, "i": true, "img": true,
		"li": true, "listing": true, "menu": true, "meta": true, "nobr": true, "ol": true, "p": true,
		"pre": true, "ruby": true, "s": true, "small": true, "span": true, "strong": true, "strike": true,
		"sub": true, "sup": true, "table": true, "tt": true, "u": true, "ul": true, "var": true,
	}
)

// element is one of the elements scan takes to be open in SVG or MathML: its name, its
// namespace ("" for HTML), and whether the parser reads its content as SVG or MathML.
type element struct {
	name, space string
	foreign     bool
}

func newElement(name, space string, htmlEncoding bool) element {
	html := space == "svg" && svgHTML[name] ||
		space == "math" && (mathHTML[name] || name == "annotation-xml" && htmlEncoding)
	return element{name, space, !html}
}

// markAttr marks budget's copy of each raw-text start tag, so parseBudgeted finds its element.
const markAttr = "data-postbox-budget"

var (
	escapeRaw   = strings.NewReplacer("&", "&amp;", "<", "&lt;")
	unescapeRaw = strings.NewReplacer("&amp;", "&", "&lt;", "<")
)

// mark is a place where budget guessed how the parser reads what follows: at, its offset in the
// document; kind, rawText, rcdata or cdata; foreign, the guess that the parser is in SVG or
// MathML there, so does not read raw text, and reads a CDATA section.
type mark struct {
	at, kind int
	foreign  bool
}

// TooComplex ends the text of a document cut at a budget.
const TooComplex = "[The rest of this message is too complex to show as text.]"

// formatting holds the elements the parser keeps in its list of active formatting elements.
var formatting = map[string]bool{
	"a": true, "b": true, "big": true, "code": true, "em": true, "font": true, "i": true, "nobr": true,
	"s": true, "small": true, "strike": true, "strong": true, "tt": true, "u": true,
}

// fences are the start tags after which budget lets no end tag close an earlier formatting
// element: those that can put a marker in the parser's list, which an end tag does not reach
// past, and those that start foreign content, where an end tag may close a foreign element
// instead.
var fences = map[string]bool{
	"td": true, "th": true, "caption": true, "applet": true, "marquee": true, "object": true, "template": true,
	"svg": true, "math": true,
}

// quiet holds start tags that never take an element off the parser's stack of open elements.
var quiet = map[string]bool{
	"b": true, "big": true, "code": true, "em": true, "font": true, "i": true, "s": true, "small": true,
	"strike": true, "strong": true, "tt": true, "u": true, "span": true, "br": true, "img": true, "wbr": true,
}

// structural holds start tags the parser never copies formatting elements before: block,
// table and head elements, in every insertion mode. Copies wait for the text or tag after.
var structural = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "center": true, "details": true,
	"dialog": true, "dir": true, "div": true, "dl": true, "fieldset": true, "figcaption": true, "figure": true,
	"footer": true, "header": true, "hgroup": true, "main": true, "menu": true, "nav": true, "ol": true,
	"p": true, "search": true, "section": true, "summary": true, "ul": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "pre": true, "listing": true, "form": true, "li": true,
	"dd": true, "dt": true, "plaintext": true, "table": true, "hr": true, "textarea": true, "iframe": true,
	"noembed": true, "caption": true, "col": true, "colgroup": true, "tbody": true, "td": true, "tfoot": true,
	"th": true, "thead": true, "tr": true, "html": true, "body": true, "head": true, "frameset": true,
	"base": true, "link": true, "meta": true, "style": true, "script": true, "title": true, "template": true,
	"noframes": true,
}

// tally is what budget counted.
type tally struct {
	elements, attrs, style int
	// formatting is the formatting start tags, copies a bound on the copies the parser makes
	// of them, each weighed by what it carries: 1, and 1 more for each attribute and for each
	// copyBytes of their names and values.
	formatting, copies int
	work               int
}

// weight is how many of c open formatting elements with key the parser's list can hold.
func weight(key string, c int) int {
	if key == "a" {
		return min(c, 1)
	}
	return min(c, 3)
}

func (t tally) over() bool {
	return t.elements > maxElements || t.attrs > maxAttributes || t.style > maxStyleBytes ||
		t.copies > maxCopies || t.work > maxListWork
}

// budget returns its copy of doc for the parser, with every guess HTML: see scan.
func budget(doc string) (out string, cut bool, t tally) {
	out, cut, t, _ = scan(doc, nil, "budget")
	return out, cut, t
}

// parseBudgeted is the parser's tree of doc read within the budgets, and whether a budget cut it.
func parseBudgeted(doc string) (*nethtml.Node, bool, error) {
	root, cut, _, err := readBudgeted(doc)
	return root, cut, err
}

// readBudgeted is parseBudgeted, and reports whether budget's guesses were all settled: when
// they are not, raw text the parser read as raw stays escaped.
func readBudgeted(doc string) (root *nethtml.Node, cut, settled bool, err error) {
	nonce := strconv.FormatUint(rand.Uint64(), 36) + "-"
	var foreign map[int]bool
	for i := range maxReadings {
		out, cut, _, marks := scan(doc, foreign, nonce)
		root, err := nethtml.Parse(strings.NewReader(out))
		if err != nil {
			return nil, cut, false, err
		}
		found := settle(root, nonce, len(marks))
		var right bool
		if foreign, right = answers(marks, found); !right && i < maxReadings-1 {
			continue
		}
		// Each guess right, raw text the parser read as raw is the document's again. Left
		// wrong, it stays escaped: the parser read no tag budget did not.
		for j, m := range marks {
			if !right || m.kind != rawText || found[j] == nil || found[j].Namespace != "" {
				continue
			}
			for c := found[j].FirstChild; c != nil; c = c.NextSibling {
				if c.Type == nethtml.TextNode {
					c.Data = unescapeRaw.Replace(c.Data)
				}
			}
		}
		return root, cut, right, nil
	}
	panic("unreachable")
}

// answers is how the parser read each mark, by offset, and whether every guess was right.
func answers(marks []mark, found []*nethtml.Node) (foreign map[int]bool, right bool) {
	foreign, right = make(map[int]bool, len(marks)), true
	for j, m := range marks {
		f := found[j] != nil && found[j].Namespace != ""
		foreign[m.at] = f
		right = right && f == m.foreign
	}
	return foreign, right
}

// settle takes budget's marks out of the tree, and returns for each the node that holds what
// it marked: the element of a raw-text start tag, the parent of a CDATA section; nil for a
// start tag the parser ignored.
func settle(root *nethtml.Node, nonce string, n int) []*nethtml.Node {
	found := make([]*nethtml.Node, n)
	index := func(s string) int {
		rest, ok := strings.CutPrefix(s, nonce)
		if !ok {
			return -1
		}
		i, err := strconv.Atoi(rest)
		if err != nil || i < 0 || i >= n {
			return -1
		}
		return i
	}
	var walk func(*nethtml.Node)
	walk = func(x *nethtml.Node) {
		for i, a := range x.Attr {
			if a.Key != markAttr {
				continue
			}
			if j := index(a.Val); j >= 0 {
				found[j] = x
				x.Attr = append(x.Attr[:i:i], x.Attr[i+1:]...)
				break
			}
		}
		for c := x.FirstChild; c != nil; {
			next := c.NextSibling
			if j := -1; c.Type == nethtml.CommentNode {
				if j = index(c.Data); j >= 0 {
					found[j] = x
					x.RemoveChild(c)
					// Text the mark split is one text again.
					if p := next; p != nil && p.Type == nethtml.TextNode && p.PrevSibling != nil && p.PrevSibling.Type == nethtml.TextNode {
						p.PrevSibling.Data += p.Data
						next = p.NextSibling
						x.RemoveChild(p)
					}
					c = next
					continue
				}
			}
			walk(c)
			c = next
		}
	}
	walk(root)
	return found
}

// scan returns its copy of doc for the parser: all of it, or up to the tag that passes a
// budget, with cut set; and the places it guessed how the parser reads, marked in the copy with
// nonce. foreign holds, by offset, where to guess SVG or MathML or not; elsewhere scan guesses
// from the SVG and MathML elements it takes to be open.
//
// The parser copies formatting elements from its list of active ones, so budget keeps a list
// that never holds fewer of any kind than the parser's:
//   - An end tag takes the newest formatting element of its name off the list only when no
//     fence came after that element. Without a fence there is no marker between them, so the
//     parser takes off that element too, if it still holds it.
//   - Elements of one name and attributes count three times at most (the parser keeps three,
//     its Noah's Ark clause), and a counts once (a new a takes the old one off); an a weighs as
//     much as the heaviest a open.
//
// Copies happen when an element leaves the stack of open elements while still in the list:
// the next text or start tag copies it back, unless it is structural. So the first such text or
// tag after one that may take an element off the stack is charged a copy of everything the
// list holds. A formatting end tag, or an a or nobr start tag, may run the adoption agency,
// which makes at most 32 copies (8 rounds of 4), and only when an element that can hold a block
// opened after the formatting element; such an end tag is charged 32 copies of the heaviest
// element of its name.
func scan(doc string, foreign map[int]bool, nonce string) (out string, cut bool, t tally, marks []mark) {
	type open struct {
		key                string
		fence, block, cost int
	}
	var (
		fence, block   int
		listed, active int // what the list holds, counted and weighed
		dirty, inStyle bool
		count          = map[string]int{}
		stacks         = map[string][]open{}
		heaviest       = map[string]int{} // the heaviest element on each stack
		at, raw        int                // the offset of the next token; the kind of raw text it is
		// inside is a guess at the open elements from the outermost <svg> or <math>.
		inside []element
		// guards counts, by name, the raw-text elements guessed SVG or MathML and still open.
		guards  = map[string]int{}
		guarded int
	)
	guess := func(at int) bool {
		if f, ok := foreign[at]; ok {
			return f
		}
		return len(inside) > 0 && inside[len(inside)-1].foreign
	}
	adoption := func(tag string) {
		if s := stacks[tag]; len(s) > 0 && block > s[0].block {
			t.copies += 32 * heaviest[tag]
		}
	}
	aWeight := 0 // what the a in the list weighs
	// list changes the list by one element of tag, key and cost, added (d 1) or taken off
	// (d -1). Elements of one key weigh the same: the key holds their attributes.
	list := func(tag, key string, cost, d int) {
		c := count[key]
		count[key] = c + d
		w := weight(key, c+d) - weight(key, c)
		listed += w
		if len(stacks[tag]) == 0 {
			heaviest[tag] = 0
		}
		if tag != "a" {
			active += w * cost
			return
		}
		was := aWeight
		aWeight = 0
		if c+d > 0 {
			aWeight = heaviest["a"]
		}
		active += aWeight - was
	}
	var b strings.Builder
	b.Grow(len(doc))
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		allowCDATA := guess(at)
		z.AllowCDATA(allowCDATA)
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			return b.String(), false, t, marks
		}
		text := string(z.Raw()) // before TagName, which lowers the name in place
		here, kind, guard := at, raw, guarded > 0
		at, raw = at+len(text), 0
		if inStyle {
			t.style += len(text)
		}
		markHere := func(kind int, foreign bool) string {
			marks = append(marks, mark{here, kind, foreign})
			return nonce + strconv.Itoa(len(marks)-1)
		}
		switch tt {
		case nethtml.TextToken:
			switch {
			case kind == rawText:
				text = escapeRaw.Replace(text)
			case kind == 0 && allowCDATA && strings.HasPrefix(text, "<![CDATA["):
				text = "<!--" + markHere(cdata, true) + "-->" + escapeRaw.Replace(string(z.Text()))
			default:
				text = strings.ReplaceAll(text, "<", "&lt;")
			}
			if dirty {
				t.copies += active
				dirty = false
			}
		case nethtml.CommentToken, nethtml.DoctypeToken:
			s := z.Token().String()
			if tt == nethtml.CommentToken && strings.HasPrefix(text, "<![CDATA[") {
				s = "<!--" + markHere(cdata, false) + "-->" + s
			}
			text = s
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			name, more := z.TagName()
			tag := string(name)
			// The Noah's Ark key, the name and attributes; every a shares one.
			keyed := formatting[tag] && tag != "a"
			var key strings.Builder
			if keyed {
				key.WriteString(tag)
			}
			k, bytes, fontBreaks, htmlEncoding := 0, 0, false, false
			for more {
				var akey, val []byte
				akey, val, more = z.TagAttr()
				k++
				bytes += len(akey) + len(val)
				switch string(akey) {
				case "color", "face", "size":
					fontBreaks = tag == "font"
				case "encoding":
					e := strings.ToLower(string(val))
					htmlEncoding = e == "text/html" || e == "application/xhtml+xml"
				}
				if string(akey) == "style" {
					t.style += len(val)
				}
				if keyed {
					key.WriteByte(0)
					key.Write(akey)
					key.WriteByte(0)
					key.Write(val)
				}
			}
			t.elements++
			t.attrs += k
			t.work += listed
			q := quiet[tag]
			// A tag that is not quiet may take elements off the stack and copy them back itself
			// (button, a, nobr).
			if (dirty || !q) && !structural[tag] {
				t.copies += active
			}
			dirty = !q
			if tag == "a" || tag == "nobr" {
				adoption(tag)
			}
			if fences[tag] {
				fence++
			}
			if !q {
				block++
			}
			inStyle = inStyle || tag == "style"
			if formatting[tag] {
				t.formatting++
				t.work += listed * (k + 1) // the Noah's Ark comparison
				kk := tag
				if keyed {
					kk = key.String()
				}
				cost := 1 + k + bytes/copyBytes
				stacks[tag] = append(stacks[tag], open{kk, fence, block, cost})
				heaviest[tag] = max(heaviest[tag], cost)
				list(tag, kk, cost, 1)
			}
			f := guess(here)
			if n := len(inside); n > 0 || tag == "svg" || tag == "math" {
				var top element
				if n > 0 {
					top = inside[n-1]
				}
				switch {
				case top.foreign && (breakout[tag] || fontBreaks):
					for len(inside) > 0 && inside[len(inside)-1].foreign {
						inside = inside[:len(inside)-1]
					}
				case top.foreign && tt == nethtml.StartTagToken:
					inside = append(inside, newElement(tag, top.space, htmlEncoding))
				case tt == nethtml.StartTagToken && (tag == "svg" || tag == "math"):
					inside = append(inside, newElement(tag, tag, false))
				case tt == nethtml.StartTagToken:
					inside = append(inside, element{name: tag})
				}
			}
			if r := rawTags[tag]; r != 0 {
				n := 1 + len(tag)
				text = text[:n] + " " + markAttr + `="` + markHere(r, f) + `"` + text[n:]
				if f {
					// Guessed wrong, the parser reads raw text here, to the first end tag
					// of this name in the copy; then markup again, which budget reads
					// too. So until that end tag, no "</" is written but to start one,
					// and no end tag closes what opened before (see fences).
					z.NextIsNotRawText()
					fence++
					guards[tag]++
					guarded++
				} else {
					raw = r
				}
			}
		case nethtml.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			t.work += listed
			if guards[tag] > 0 {
				guards[tag]--
				guarded--
			}
			if tag == "br" && dirty { // the parser reads </br> as <br>
				t.copies += active
			}
			dirty = true
			if tag == "style" {
				inStyle = false
			}
			if n := len(inside); n > 0 && inside[n-1].name == tag {
				inside = inside[:n-1]
			}
			if formatting[tag] {
				t.work += 8 * listed
				adoption(tag)
				if s := stacks[tag]; len(s) > 0 && s[len(s)-1].fence == fence {
					o := s[len(s)-1]
					stacks[tag] = s[:len(s)-1]
					list(tag, o.key, o.cost, -1)
				}
			}
		}
		if guard && tt != nethtml.TextToken {
			text = text[:1] + strings.ReplaceAll(text[1:], "</", "&lt;&#47;")
		}
		if t.over() {
			return b.String(), true, t, marks
		}
		b.WriteString(text)
	}
}
