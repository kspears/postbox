package compose

import (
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
// the document, written back token by token, rather than the document itself. They differ in
// one way: text holds no "<", written &lt; instead, and comments are written as comments. The
// parser reads that text as the same characters, but can no longer read tags where the
// tokenizer read text, which it would in raw text inside foreign content (an SVG <style>) and in
// CDATA sections there.
//
// Ordinary mail stays far inside each: a large newsletter has a few thousand elements, a few
// attributes each, tens of kilobytes of style, and closes most of its formatting elements.
const (
	maxElements   = 50_000
	maxAttributes = 150_000
	// maxStyleBytes is the text of style elements and style attributes together.
	maxStyleBytes = 512 << 10
	// maxCopies bounds the formatting elements the parser may copy. One left open is copied
	// into each block after the one it was in, so 400 left open before 2,000 paragraphs make
	// 800,000 copies of a few hundred bytes each.
	maxCopies = 200_000
	// maxListWork bounds the parser's scans of its list of formatting elements.
	maxListWork = 20_000_000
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
	// of them.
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

// budget returns its copy of doc for the parser: all of it, or up to the tag that passes a
// budget, with cut set.
//
// The parser copies formatting elements from its list of active ones, so budget keeps a list
// that never holds fewer of any kind than the parser's:
//   - An end tag takes the newest formatting element of its name off the list only when no
//     fence came after that element. Without a fence there is no marker between them, so the
//     parser takes off that element too, if it still holds it.
//   - Elements of one name and attributes count three times at most (the parser keeps three,
//     its Noah's Ark clause), and a counts once (a new a takes the old one off).
//
// Copies happen when an element leaves the stack of open elements while still in the list:
// the next text or start tag copies it back, unless it is structural. So the first such text or
// tag after one that may take an element off the stack is charged one copy of everything the
// list holds. A formatting end
// tag, or an a or nobr start tag, may run the adoption agency, which makes at most 32 copies
// (8 rounds of 4), and only when an element that can hold a block opened after the formatting
// element; such an end tag is charged 32.
func budget(doc string) (out string, cut bool, t tally) {
	type open struct {
		key          string
		fence, block int
	}
	var (
		fence, block, active int
		dirty, inStyle       bool
		count                = map[string]int{}
		stacks               = map[string][]open{}
	)
	adoption := func(tag string) {
		if s := stacks[tag]; len(s) > 0 && block > s[0].block {
			t.copies += 32
		}
	}
	var b strings.Builder
	b.Grow(len(doc))
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			return b.String(), false, t
		}
		raw := string(z.Raw()) // before TagName, which lowers the name in place
		if inStyle {
			t.style += len(raw)
		}
		switch tt {
		case nethtml.TextToken:
			raw = strings.ReplaceAll(raw, "<", "&lt;")
			if dirty {
				t.copies += active
				dirty = false
			}
		case nethtml.CommentToken, nethtml.DoctypeToken:
			raw = z.Token().String()
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			name, more := z.TagName()
			tag := string(name)
			// The Noah's Ark key, the name and attributes; every a shares one.
			keyed := formatting[tag] && tag != "a"
			var key strings.Builder
			if keyed {
				key.WriteString(tag)
			}
			k := 0
			for more {
				var akey, val []byte
				akey, val, more = z.TagAttr()
				k++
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
			t.work += active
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
				t.work += active * (k + 1) // the Noah's Ark comparison
				kk := tag
				if keyed {
					kk = key.String()
				}
				stacks[tag] = append(stacks[tag], open{kk, fence, block})
				active += weight(kk, count[kk]+1) - weight(kk, count[kk])
				count[kk]++
			}
		case nethtml.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			t.work += active
			if tag == "br" && dirty { // the parser reads </br> as <br>
				t.copies += active
			}
			dirty = true
			if tag == "style" {
				inStyle = false
			}
			if formatting[tag] {
				t.work += 8 * active
				adoption(tag)
				if s := stacks[tag]; len(s) > 0 && s[len(s)-1].fence == fence {
					kk := s[len(s)-1].key
					stacks[tag] = s[:len(s)-1]
					active += weight(kk, count[kk]-1) - weight(kk, count[kk])
					count[kk]--
				}
			}
		}
		if t.over() {
			return b.String(), true, t
		}
		b.WriteString(raw)
	}
}
