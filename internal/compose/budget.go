package compose

import (
	"slices"
	"strings"

	nethtml "golang.org/x/net/html"
)

// The work one HTML document may cost to turn into text. The parser does more than linear work
// for some shapes of HTML a sender can write, and the steps after it walk what it builds, so
// rather than trust each step to be linear, budget counts what drives that work, with the
// parser's own tokenizer, before anything is built. A document past a budget is turned into
// text up to the tag that passes it, and the text is marked as cut.
//
// The budget cuts the costly shapes found so far, cheaply; it is not a proof that parsing is
// bounded, and inputs it counted too low have been found more than once. The MCP server bounds
// conversion from outside, in a child process; webmail has no bound beyond this.
//
// So that budget reads exactly the tags the parser reads, the parser is given budget's copy of
// the document, written back token by token, rather than the document itself, and reads it
// once. The copy holds no "<" but where budget read a tag or a comment:
//   - text is written with "<" as &lt;, so the parser can never read a tag where budget read
//     text; in raw text the parser does not decode (a <style>, <script> and their kin) "&" is
//     written &amp; too, and both are undone in the tree for those elements;
//   - a comment, and what the tokenizer reads as one (a CDATA section, a bogus comment), is
//     written as a comment;
//   - a tag is written as it was.
//
// So the parser's tokenizer ends raw text where budget's did. It reads raw text after the same
// start tags as budget's (the tokenizer decides that from the tag's name, and the parser can
// only turn it off, in SVG and MathML), and raw text ends only at "</" and its name, or, in a
// script, after "<!--" and "<script" change its escaped state: each needs a "<", which the copy
// has nowhere in raw text, so the parser's raw text ends at the end tag budget wrote. Where the
// parser does not read raw text, in SVG or MathML, it reads the copy's escaped text as text.
// CDATA sections, which the parser reads only in SVG or MathML, are comments in the copy.
//
// What changes: in SVG or MathML, the parser decodes the entities in a <style>, <title> or their
// kin, so markup written after one there is text, where the document itself would give tags
// (after a <plaintext>, all the rest of the document). A CDATA section is the tokenizer's bogus
// comment in the copy, which ends at its first ">", so what follows that ">", "]]>" included,
// is read as markup or text as the parser finds it there.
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
	// maxStackWork bounds its searches of its stack of open elements: each tag is charged the
	// stack's depth. Measured at about 60 ns each on a laptop for the shapes tested, so the
	// deep-then-end-tag shapes are cut in about a third of a second; a large newsletter costs
	// 230,000.
	maxStackWork = 5_000_000
	// maxDepth is how deep the parser lets elements nest.
	maxDepth = 512
	// copyBytes is the attribute bytes that cost a copy as much as one more attribute: a copy
	// shares its values with the element copied, but the steps after the parser read them again
	// for each copy, a style to decide what it hides, an address to write after a link.
	copyBytes = 64
)

// rawTags are the start tags after which the tokenizer reads raw text, until the matching end
// tag: the parser decodes no entities in it but in a title or textarea (rcdata).
var rawTags = map[string]bool{
	"iframe": true, "noembed": true, "noframes": true, "noscript": true, "plaintext": true,
	"script": true, "style": true, "xmp": true, "textarea": true, "title": true,
}

// rcdata holds the raw-text elements whose entities the parser decodes.
var rcdata = map[string]bool{"textarea": true, "title": true}

var (
	escapeRaw   = strings.NewReplacer("&", "&amp;", "<", "&lt;")
	unescapeRaw = strings.NewReplacer("&amp;", "&", "&lt;", "<")
)

// TooComplex ends the text of a document cut at a budget.
const TooComplex = "[The rest of this message is too complex to show as text.]"

// formatting holds the elements the parser keeps in its list of active formatting elements.
var formatting = map[string]bool{
	"a": true, "b": true, "big": true, "code": true, "em": true, "font": true, "i": true, "nobr": true,
	"s": true, "small": true, "strike": true, "strong": true, "tt": true, "u": true,
}

// fences are the start tags after which budget lets no end tag close an earlier formatting
// element: those that can put a marker in the parser's list, which an end tag does not reach
// past; those that bound the scope the parser looks for the element in (table, and select,
// whose end tags it ignores), where it leaves the element active; and those that start
// foreign content, where an end tag may close a foreign element instead.
var fences = map[string]bool{
	"td": true, "th": true, "caption": true, "applet": true, "marquee": true, "object": true, "template": true,
	"table": true, "select": true, "svg": true, "math": true,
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
	work, stack        int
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
		t.copies > maxCopies || t.work > maxListWork || t.stack > maxStackWork
}

// parseBudgeted is the parser's tree of doc read within the budgets, and whether a budget cut it.
func parseBudgeted(doc string) (*nethtml.Node, bool, error) {
	out, cut, _ := budget(doc)
	root, err := nethtml.Parse(strings.NewReader(out))
	if err != nil {
		return nil, cut, err
	}
	unescapeRawText(root, false)
	return root, cut, nil
}

// unescapeRawText undoes budget's escaping of raw text in the elements the parser read raw: in
// their text, and, for a plaintext, whose raw text runs to the end, in the copies of formatting
// elements the parser puts it in, or after it, where a table moves it.
func unescapeRawText(x *nethtml.Node, raw bool) {
	for c := x.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == nethtml.TextNode && (raw || isRaw(c.PrevSibling) && c.PrevSibling.Data == "plaintext") {
			c.Data = unescapeRaw.Replace(c.Data)
		}
		unescapeRawText(c, raw || isRaw(c))
	}
}

// isRaw reports whether x is an element whose text the parser read raw, undecoded.
func isRaw(x *nethtml.Node) bool {
	return x != nil && x.Type == nethtml.ElementNode && x.Namespace == "" && rawTags[x.Data] && !rcdata[x.Data]
}

// budget returns its copy of doc for the parser: all of it, or up to the tag that passes a
// budget, with cut set.
//
// The parser copies formatting elements from its list of active ones, so budget keeps a list
// meant never to hold fewer of any kind than the parser's:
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
//
// Most tags make the parser look through its stack of open elements, for an element in scope
// or one to close, so each tag is charged the stack's depth, from a stack budget keeps that is
// meant never to be shallower than the parser's (see stack). And </p> and </br> are elements: the parser
// makes a p or br for them.
func budget(doc string) (out string, cut bool, t tally) {
	type open struct {
		key                string
		fence, block, cost int
	}
	var (
		merged         = map[string]int{} // attributes html and body may have gathered
		fence, block   int
		listed, active int // what the list holds, counted and weighed
		dirty, inStyle bool
		count          = map[string]int{}
		stacks         = map[string][]open{}
		heaviest       = map[string]int{} // the heaviest element on each stack
		raw            string             // the raw-text element the next token is in
		elements       stack
	)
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
	// depth is a bound on the parser's stack: what budget's holds, twice over for the table
	// sections and rows the parser adds unwritten, the copies of formatting elements it pushes,
	// and html, head and body.
	depth := func() int { return min(maxDepth, 2*len(elements.names)+listed+3) }
	var b strings.Builder
	b.Grow(len(doc))
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			return b.String(), false, t
		}
		text := string(z.Raw()) // before TagName, which lowers the name in place
		in := raw
		raw = ""
		if inStyle {
			t.style += len(text)
		}
		switch tt {
		case nethtml.TextToken:
			if in != "" && !rcdata[in] {
				text = escapeRaw.Replace(text)
			} else {
				text = strings.ReplaceAll(text, "<", "&lt;")
			}
			if dirty {
				t.copies += active
				dirty = false
			}
		case nethtml.CommentToken, nethtml.DoctypeToken:
			text = z.Token().String()
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			name, more := z.TagName()
			tag := string(name)
			// The Noah's Ark key, the name and attributes; every a shares one.
			keyed := formatting[tag] && tag != "a"
			var key strings.Builder
			if keyed {
				key.WriteString(tag)
			}
			k, bytes := 0, 0
			for more {
				var akey, val []byte
				akey, val, more = z.TagAttr()
				k++
				bytes += len(akey) + len(val)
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
			t.stack += depth()
			// A later html or body start tag with attributes has them merged into the element:
			// the parser builds a set of every attribute the element has gathered so far, as
			// large as that many attributes, so they count again.
			if (tag == "html" || tag == "body") && k > 0 {
				t.attrs += merged[tag]
				merged[tag] += k
			}
			elements.start(tag)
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
			if rawTags[tag] {
				raw = tag
			}
		case nethtml.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			t.work += listed
			t.stack += depth()
			elements.end(tag)
			if tag == "p" || tag == "br" { // the parser may make a p, and reads </br> as <br>
				t.elements++
			}
			if tag == "br" && dirty {
				t.copies += active
			}
			dirty = true
			if tag == "style" {
				inStyle = false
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
		if t.over() {
			return b.String(), true, t
		}
		b.WriteString(text)
	}
}

// stack is budget's estimate of the parser's stack of open elements, which it can keep only
// roughly: it takes an element off only where it judges the parser surely does too, meaning to
// hold at least the parser's elements but for those the parser adds itself (see depth in
// budget).
type stack struct {
	names   []string
	foreign int // the svg and math elements it holds
}

// void holds the elements that are never open.
var void = map[string]bool{
	"area": true, "base": true, "basefont": true, "bgsound": true, "br": true, "col": true, "embed": true,
	"frame": true, "hr": true, "image": true, "img": true, "input": true, "keygen": true, "link": true,
	"meta": true, "param": true, "source": true, "track": true, "wbr": true,
}

// scoped holds the end tags the parser closes by looking for the element in a scope, and then
// closing it and all inside it; scopes holds the elements where budget assumes such a search
// stops (the parser's scopes are narrower).
var (
	scoped = map[string]bool{
		"address": true, "article": true, "aside": true, "blockquote": true, "button": true, "center": true,
		"details": true, "dialog": true, "dir": true, "div": true, "dl": true, "fieldset": true,
		"figcaption": true, "figure": true, "footer": true, "header": true, "hgroup": true, "listing": true,
		"main": true, "menu": true, "nav": true, "ol": true, "pre": true, "search": true, "section": true,
		"summary": true, "ul": true, "p": true, "li": true, "dd": true, "dt": true, "h1": true, "h2": true,
		"h3": true, "h4": true, "h5": true, "h6": true, "applet": true, "marquee": true, "object": true,
		"table": true, "tbody": true, "tfoot": true, "thead": true, "tr": true, "td": true, "th": true,
		"caption": true, "colgroup": true, "select": true, "template": true,
	}
	scopes = map[string]bool{
		"applet": true, "caption": true, "html": true, "table": true, "td": true, "th": true, "marquee": true,
		"object": true, "template": true, "button": true, "ol": true, "ul": true, "select": true, "svg": true,
		"math": true, "foreignobject": true, "desc": true, "title": true, "mi": true, "mo": true, "mn": true,
		"ms": true, "mtext": true, "annotation-xml": true, "frameset": true,
	}
)

// special holds the elements where the parser's search for any other end tag stops.
var special = map[string]bool{
	"address": true, "applet": true, "area": true, "article": true, "aside": true, "base": true,
	"basefont": true, "bgsound": true, "blockquote": true, "body": true, "br": true, "button": true,
	"caption": true, "center": true, "col": true, "colgroup": true, "dd": true, "details": true, "dir": true,
	"div": true, "dl": true, "dt": true, "embed": true, "fieldset": true, "figcaption": true, "figure": true,
	"footer": true, "form": true, "frame": true, "frameset": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "head": true, "header": true, "hgroup": true, "hr": true, "html": true,
	"iframe": true, "img": true, "input": true, "keygen": true, "li": true, "link": true, "listing": true,
	"main": true, "marquee": true, "menu": true, "meta": true, "nav": true, "noembed": true, "noframes": true,
	"noscript": true, "object": true, "ol": true, "p": true, "param": true, "plaintext": true, "pre": true,
	"script": true, "search": true, "section": true, "select": true, "source": true, "style": true,
	"summary": true, "table": true, "tbody": true, "td": true, "template": true, "textarea": true,
	"tfoot": true, "th": true, "thead": true, "title": true, "tr": true, "track": true, "ul": true, "wbr": true,
	"xmp": true, "mi": true, "mo": true, "mn": true, "ms": true, "mtext": true, "annotation-xml": true,
	"foreignobject": true, "desc": true, "svg": true, "math": true,
}

// closesP holds the start tags before which the parser closes an open p.
var closesP = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "center": true, "details": true,
	"dialog": true, "dir": true, "div": true, "dl": true, "fieldset": true, "figcaption": true, "figure": true,
	"footer": true, "header": true, "hgroup": true, "main": true, "menu": true, "nav": true, "ol": true,
	"p": true, "search": true, "section": true, "summary": true, "ul": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "pre": true, "listing": true, "form": true, "hr": true,
	"xmp": true, "plaintext": true, "li": true, "dd": true, "dt": true,
}

// heading holds h1 to h6, which close one another.
var heading = map[string]bool{"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true}

// siblings holds, for start tags that close an element of their kind when it is the current
// one, the names they close.
var siblings = map[string]map[string]bool{
	"li": {"li": true}, "dd": {"dd": true, "dt": true}, "dt": {"dd": true, "dt": true},
	"option": {"option": true}, "tr": {"tr": true}, "td": {"td": true, "th": true}, "th": {"td": true, "th": true},
	"h1": heading, "h2": heading, "h3": heading, "h4": heading, "h5": heading, "h6": heading,
}

func (s *stack) top() string {
	if len(s.names) == 0 {
		return ""
	}
	return s.names[len(s.names)-1]
}

// cut takes the elements from i on off.
func (s *stack) cut(i int) {
	for _, n := range s.names[i:] {
		if n == "svg" || n == "math" {
			s.foreign--
		}
	}
	s.names = s.names[:i]
}

// start opens tag, first closing the current element where the parser surely closes it: a p
// before a block, an item before the next. In SVG or MathML, where the parser closes nothing so,
// it closes nothing.
func (s *stack) start(tag string) {
	if top := s.top(); s.foreign == 0 && (top == "p" && closesP[tag] || siblings[tag][top]) {
		s.cut(len(s.names) - 1)
	}
	if void[tag] {
		return
	}
	s.names = append(s.names, tag)
	if tag == "svg" || tag == "math" {
		s.foreign++
	}
}

// end closes tag, and what is open inside it, when the parser surely does: tag is open within
// the top maxDepth elements, with nothing inside it that the parser's search for it stops at;
// a formatting element, around which the adoption agency may leave open elements, only when it
// is the current one; a form alone; body and html never (the parser keeps them open).
func (s *stack) end(tag string) {
	if tag == "body" || tag == "html" {
		return
	}
	for i := len(s.names) - 1; i >= max(0, len(s.names)-maxDepth); i-- {
		n := s.names[i]
		if n == tag || heading[tag] && heading[n] {
			switch {
			case formatting[tag] && i != len(s.names)-1:
			case tag == "form":
				s.names = slices.Delete(s.names, i, i+1)
			default:
				s.cut(i)
			}
			return
		}
		if scoped[tag] && scopes[n] || !scoped[tag] && special[n] {
			return
		}
	}
}
