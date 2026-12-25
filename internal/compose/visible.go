package compose

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
	nethtml "golang.org/x/net/html"

	"github.com/kspears/postbox/internal/render"
)

// VisibleText is HTMLToText for a body as Postbox renders it, leaving out the text that
// rendering hides from a person: an element styled display:none, visibility:hidden, a zero
// font size or an opacity under 0.1, by its style attribute or by a rule in sheet whose
// selector is a plain tag, class or id. html and sheet are render.HTML's output, so both are already filtered. Text hidden by
// a more complex selector is kept. Given more sheets, it leaves out what any one of them hides,
// with a Gap in place of each thing that only a sheet in more hides.
//
// The cascade is applied simply: rules in order of specificity, then of appearance, then the
// style attribute, !important after the rest; visibility and font size are inherited, display
// and opacity are not but hide what is inside. Inside @media for a screen, however deep, only
// declarations that hide count: its conditions are not read, so a rule there can hide more
// from Claude than a person sees, never show Claude what a person does not.
//
// cut reports that the text is not all of it: html passed the work budget (see budget) or its
// text passed textLimit, and is converted up to where it passed it, or the parser refused it,
// nested over 512 deep, and the text is empty. The caller marks it. unsure reports that the text
// can hold what webmail does not show: the address of a link no part of which is seen, which it
// has not given more sheets, or what a table inside a <p> brings with it (see page).
func VisibleText(html, sheet string, more ...string) (text string, cut, unsure bool) {
	root, cut, err := parseBudgeted(html)
	if err != nil {
		return "", true, false
	}
	unsure = tableInP(root, false)
	for i, p := range pruners(sheet, more) {
		p.gaps = i > 0
		p.prune(root, false, false, false)
		unsure = unsure || p.unseen
	}
	text, full := treeToText(root, textLimit(html))
	return text, cut || full, unsure
}

// page starts the document webmail shows a body in. With it, a <table> ends the <p> it stands in;
// without, as VisibleText and origin/main parse a body, it does not, so what follows can stand
// inside other elements.
const page = "<!doctype html>"

// tableInP reports a table inside a <p> in n, itself in one if in.
func tableInP(n *nethtml.Node, in bool) bool {
	in = in || n.Data == "p" && n.Type == nethtml.ElementNode
	for c := range n.ChildNodes() {
		if in && c.Data == "table" && c.Type == nethtml.ElementNode || tableInP(c, in) {
			return true
		}
	}
	return false
}

// DropHidden returns doc, an HTML body as sent, without the text that is hidden by a tag
// render.HTML removes while keeping its text (a <label>, a <form>, a custom element): the
// hiding goes with the tag, so VisibleText cannot see it in the sanitised body. sheet and more
// are VisibleText's for doc, and what hides is what VisibleText says hides. A doc with no such
// tag is returned as it is.
//
// Only text and link addresses are taken out, never a tag, and each text leaves a Dropped in its
// place, for the caller to take out of VisibleText's text: text decides where the parser reopens a <b> left open. So
// the result parses to the tree doc does, and cannot show what doc would not. Which go is read from a tree of doc with
// every tag in place, as a browser builds it, since the removed tags decide what is inside
// what. That tree is built from a copy with a mark in place of each text and address, and one
// whose mark is not in the tree once pruned goes. The marks start with a random number, so a
// sender cannot write one.
//
// cut reports that doc passed the work budget (see budget), and what is past it is dropped; or
// that the result is empty, because the parser refused doc or the text to drop cannot be
// edited (see fixed).
func DropHidden(doc, sheet string, more ...string) (visible string, cut bool) {
	ps := pruners(sheet, more)
	if !slices.ContainsFunc(ps, func(p *pruner) bool { return p.hiddenByRemoved(doc) }) {
		return doc, false
	}
	mark := fmt.Sprintf("m%08x-", rand.Uint32())
	var marked strings.Builder
	// hidden is what each marked token becomes if it is hidden, by its place in doc.
	hidden := map[int]string{}
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	at, foreign := 0, false
	var fixed []int // the tokens that cannot be edited
	for tt := z.Next(); tt != nethtml.ErrorToken; tt = z.Next() {
		raw := string(z.Raw())
		if foreign && cannotEdit(tt, raw) {
			fixed = append(fixed, at)
		}
		switch tt {
		case nethtml.TextToken:
			// White space, and the NUL the parser ignores, reopen nothing and stay.
			if strings.Trim(string(z.Text()), " \t\r\n\f\x00") != "" {
				hidden[at] = Dropped
				raw = fmt.Sprintf("%s%d;", mark, at)
			}
			marked.WriteString(raw)
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			t := filteredToken(z)
			foreign = foreign || t.Data == "svg" || t.Data == "math"
			// A link keeps its tag, with an address treeToText leaves out. One the sanitiser
			// removes shows no address, and would be kept if it had this one.
			if t.Data == "a" && attr(&nethtml.Node{Attr: t.Attr}, "href") != "" && !render.Unwraps(t) {
				setHref(t, noAddress)
				hidden[at] = t.String()
				setHref(t, fmt.Sprintf("%s%d;", mark, at))
			}
			marked.WriteString(t.String())
		default:
			marked.WriteString(raw)
		}
		at += len(z.Raw())
	}
	root, cut, err := parseBudgeted(marked.String())
	if err != nil {
		return "", true
	}
	// Read from the tree, where a second <body> or <html> has added its attributes to the first.
	for n := range root.Descendants() {
		n.Attr = hideByAttr(n.Attr)
	}
	for _, p := range ps {
		p.links = mark
		p.prune(root, false, false, false)
	}
	for n := range root.Descendants() {
		marks := attr(n, "href")
		if n.Type == nethtml.TextNode {
			marks = n.Data
		}
		for _, m := range strings.Split(marks, mark)[1:] {
			place, _, _ := strings.Cut(m, ";")
			if i, err := strconv.Atoi(place); err == nil {
				delete(hidden, i)
			}
		}
	}
	if slices.ContainsFunc(fixed, func(i int) bool { _, ok := hidden[i]; return ok }) {
		return "", true
	}
	var b strings.Builder
	z = nethtml.NewTokenizer(strings.NewReader(doc))
	at = 0
	for z.Next() != nethtml.ErrorToken {
		raw := z.Raw()
		if s, ok := hidden[at]; ok {
			b.WriteString(s)
		} else {
			b.Write(raw)
		}
		at += len(raw)
	}
	return b.String(), cut
}

// DropUnseen returns doc, an HTML body as sent, without the text and link addresses that show
// once rewrite has changed it and not in render.HTML's rendering of doc itself, in webmail's
// page: a parse and a write-back settle how tags nest, and the sanitiser, which removes tags one
// by one, leaves them nested otherwise, as page does. sheet is the style of the rewritten body
// and sent that of doc, and what hides is what VisibleText says hides. A doc with no such text is
// returned as it is.
//
// As in DropHidden, no tag is taken out, each text leaves a Dropped, and marks in place of the
// texts and addresses tell which show. cut reports that text was dropped because doc passed the
// work budget, or that the result is empty: rewrite failed, or a text that cannot be edited (see
// cannotEdit) shows only once rewritten.
func DropUnseen(doc string, rewrite func(string) (string, bool), sheet, sent string) (visible string, cut bool) {
	mark := fmt.Sprintf("m%08x-", rand.Uint32())
	marked, n, fixed := replaceShown(doc, func(i int) (string, bool) { return mark + strconv.Itoa(i) + ";", true })
	web, webRest, webCut, err := shownMarks(page, marked, sent, mark, n)
	if err != nil {
		return "", true
	}
	marked, ok := rewrite(marked)
	if !ok {
		return "", true
	}
	read, rest, readCut, err := shownMarks("", marked, sheet, mark, n)
	if err != nil || readCut && fixed {
		return "", true
	}
	for _, w := range webRest {
		if len(rest) > 0 && rest[0] == w {
			rest = rest[1:]
		}
	}
	if len(rest) > 0 { // words webmail does not show, or not in this order
		return "", true
	}
	dropped := false
	visible, _, _ = replaceShown(doc, func(i int) (string, bool) {
		// Past the budget, what shows is not known.
		if web[i] || !read[i] && !readCut {
			return "", false
		}
		dropped = true
		return "", true
	})
	if !dropped {
		return doc, false
	}
	return visible, webCut || readCut
}

// replaceShown is doc with its texts and the addresses of the links render.HTML keeps, n of them,
// replaced by what with gives for each, by its place among them: "" takes it out, leaving a
// Dropped or noAddress. with reports false for one to keep. fixed reports a text that cannot be
// edited, which is left as it is and not counted.
func replaceShown(doc string, with func(i int) (string, bool)) (out string, n int, fixed bool) {
	var b strings.Builder
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	foreign := false
	for tt := z.Next(); tt != nethtml.ErrorToken; tt = z.Next() {
		raw := string(z.Raw())
		switch {
		case foreign && cannotEdit(tt, raw):
			fixed = true
		case tt == nethtml.TextToken:
			text := string(z.Text())
			if strings.Trim(text, " \t\r\n\f\x00") == "" {
				break
			}
			if s, ok := with(n); ok {
				if !strings.ContainsFunc(text, seen) {
					s = unseenMark(s) // so that it does not make a link count as seen
				}
				raw = cmp.Or(s, Dropped)
			}
			n++
		case tt == nethtml.StartTagToken || tt == nethtml.SelfClosingTagToken:
			t := z.Token()
			foreign = foreign || t.Data == "svg" || t.Data == "math"
			if t.Data != "a" || attr(&nethtml.Node{Attr: t.Attr}, "href") == "" || render.Unwraps(t) {
				break
			}
			if s, ok := with(n); ok {
				setHref(t, noAddress+s)
				raw = t.String()
			}
			n++
		}
		b.WriteString(raw)
	}
	return b.String(), n, fixed
}

// shownMarks reports which of n marks show in start and render.HTML's rendering of doc, styled by
// sheet, and the words of the other text, and the other addresses, that do.
func shownMarks(start, doc, sheet, mark string, n int) (shown []bool, rest []string, cut bool, err error) {
	root, cut, err := parseBudgeted(start + render.HTML(doc, render.Options{}).HTML)
	if err != nil {
		return nil, nil, cut, err
	}
	p := pruners(sheet, nil)[0]
	p.gaps = true // which takes the addresses of unseen links out
	p.prune(root, false, false, false)
	shown = make([]bool, n)
	for n := range root.Descendants() {
		s := attr(n, "href")
		if n.Type == nethtml.TextNode {
			s = readMark(strings.ReplaceAll(n.Data, Gap, ""))
		}
		for i, m := range strings.Split(s, mark) {
			if i > 0 {
				var place string
				place, m, _ = strings.Cut(m, ";")
				if at, err := strconv.Atoi(place); err == nil && at >= 0 && at < len(shown) {
					shown[at] = true
				}
			}
			if n.Type == nethtml.TextNode {
				rest = append(rest, strings.Fields(m)...)
			}
		}
		if n.Type == nethtml.ElementNode && s != "" && !strings.Contains(s, mark) {
			rest = append(rest, "<"+s+">")
		}
	}
	return shown, rest, cut, nil
}

// tags is where Unicode's tag characters start: ASCII again, in characters no font draws.
const tags = 0xE0000

// unseenMark is s, which is ASCII, in tag characters.
func unseenMark(s string) string {
	return strings.Map(func(r rune) rune { return r + tags }, s)
}

// readMark undoes unseenMark.
func readMark(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= tags && r < tags+0x80 {
			return r - tags
		}
		return r
	}, s)
}

// cannotEdit reports a token after an <svg> or <math> that an edit could change the tree of: there
// a parser can read tags in raw text, and a CDATA section up to its end.
func cannotEdit(tt nethtml.TokenType, raw string) bool {
	return tt == nethtml.TextToken && markup.MatchString(raw) || strings.Contains(raw, "]]>")
}

// hiddenByRemoved reports whether doc has a tag that hides what is inside it and that
// render.HTML removes, keeping its text. A void one, such as a hidden checkbox, holds none.
func (p *pruner) hiddenByRemoved(doc string) bool {
	z := nethtml.NewTokenizer(strings.NewReader(doc))
	for tt := z.Next(); tt != nethtml.ErrorToken; tt = z.Next() {
		if tt != nethtml.StartTagToken && tt != nethtml.SelfClosingTagToken {
			continue
		}
		t := filteredToken(z)
		st := p.style(&nethtml.Node{Data: t.Data, Attr: hideByAttr(t.Attr)})
		if !void[t.Data] && slices.ContainsFunc(st[:], func(e effect) bool { return e.hides }) && render.Unwraps(t) {
			return true
		}
	}
	return false
}

// filteredToken is z's current tag with its style filtered as render.HTML filters it, so that
// a declaration a browser would not read does not count.
func filteredToken(z *nethtml.Tokenizer) nethtml.Token {
	t := z.Token()
	for i, a := range t.Attr {
		if a.Key == "style" {
			t.Attr[i].Val = render.FilterInlineStyle(a.Val)
		}
	}
	return t
}

// hideByAttr is attrs with display:none in the style if there is a hidden attribute.
func hideByAttr(attrs []nethtml.Attribute) []nethtml.Attribute {
	if !slices.ContainsFunc(attrs, func(a nethtml.Attribute) bool { return a.Key == "hidden" }) {
		return attrs
	}
	attrs = slices.Clone(attrs)
	i := slices.IndexFunc(attrs, func(a nethtml.Attribute) bool { return a.Key == "style" })
	if i < 0 {
		i = len(attrs)
		attrs = append(attrs, nethtml.Attribute{Key: "style"})
	}
	attrs[i].Val = "display:none;" + attrs[i].Val
	return attrs
}

// markup finds a tag or a comment in text, which only raw text (a <style>, a <noembed>) can hold.
var markup = regexp.MustCompile(`<[a-zA-Z/!?]`)

// Dropped stands for a text that was taken out (see DropHidden): a code point no text uses.
const Dropped = "\uFDD0"

// Gap is a Dropped that VisibleText itself leaves, for what only its further sheets hide and for
// the address of a link no part of which is seen.
const Gap = "\uFDD1"

// noAddress stands for a link address that was taken out: one the sanitiser keeps, with its link,
// and treeToText leaves out.
const noAddress = "mailto:"

// seen reports a character a person can see: no space, control or format character, one Unicode
// has a font draw nothing for, or placeholder for what was taken out.
func seen(r rune) bool {
	return !unicode.IsSpace(r) && !unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) && !strings.ContainsRune(Dropped+Gap, r)
}

func dropHref(n *nethtml.Node) {
	n.Attr = slices.DeleteFunc(n.Attr, func(a nethtml.Attribute) bool { return a.Key == "href" })
}

func setHref(t nethtml.Token, to string) {
	for i, a := range t.Attr {
		if a.Key == "href" {
			t.Attr[i].Val = to
		}
	}
}

// The properties that hide, as indexes.
const (
	display = iota
	visibility
	fontSize
	opacity
	nProps
)

// decl is a declaration of a property that hides: its index, and what its value does.
type decl struct {
	prop      int
	effect    effect
	important bool
}

// effect is what a declaration's value does, decided once when it is read: a value can be as
// long as its sender likes, and an element must not cost a reading of it.
type effect struct {
	set bool // the value is not empty
	// hides: display:none, visibility hidden or collapse, a zero font size, opacity under 0.1.
	hides bool
	// relative: a font size that scales the inherited one.
	relative bool
}

// winner is the last value of one property, normal or !important, that a selector's rules
// give: rank is its rule's place in the cascade order, 0 when there is none.
type winner struct {
	rank   int
	effect effect
}

// selectorStyle holds a selector's winners, by property and importance.
type selectorStyle [nProps][2]winner

// ruleIndex maps a selector ("p", ".note", "#id") to its winners. Only the last declaration
// of each property can count, so an element costs one lookup per tag, class and id whatever
// the number of rules: a style sheet repeating one rule many times cannot make reading slow.
type ruleIndex map[string]*selectorStyle

// simpleSelector is a selector the cascade understands: a tag, a class or an id.
var simpleSelector = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9_-]*|[.#][a-zA-Z_-][a-zA-Z0-9_-]*)$`)

// indexSheet reads sheet in one pass, with the parser render.FilterStyleSheet uses, so it
// sees the rules the browser does. Each rule keeps only its last declaration of each property
// before it is filed under its selectors, so the work grows with the sheet's length alone.
func indexSheet(sheet string) ruleIndex {
	idx := ruleIndex{}
	p := css.NewParser(parse.NewInputString(sheet), false)
	// For each open block: whether its rules apply, and whether it is inside @media.
	type block struct{ applies, media bool }
	blocks := []block{{applies: true}}
	var prelude strings.Builder
	var selectors []string
	var rule [nProps][2]*decl
	position := 0
	for {
		gt, _, data := p.Next()
		if gt == css.ErrorGrammar {
			if render.AtEnd(p) {
				break
			}
			continue
		}
		top := blocks[len(blocks)-1]
		open := top.applies
		switch gt {
		case css.BeginAtRuleGrammar:
			media := strings.EqualFold(string(data), "@media")
			blocks = append(blocks, block{open && media && forScreen(tokenText(p.Values())), top.media || media})
		case css.QualifiedRuleGrammar:
			prelude.Write(data)
			prelude.WriteString(tokenText(p.Values()))
			prelude.WriteString(",")
		case css.BeginRulesetGrammar:
			prelude.Write(data)
			prelude.WriteString(tokenText(p.Values()))
			selectors = strings.Split(prelude.String(), ",")
			prelude.Reset()
			rule = [nProps][2]*decl{}
			blocks = append(blocks, block{open, top.media})
		case css.DeclarationGrammar:
			if d, ok := declaration(data, p.Values()); ok && (!top.media || d.effect.hides) {
				rule[d.prop][boolIndex(d.important)] = &d
			}
		case css.EndRulesetGrammar, css.EndAtRuleGrammar:
			if gt == css.EndRulesetGrammar && open {
				position++
				file(idx, selectors, rule, position)
			}
			if len(blocks) > 1 {
				blocks = blocks[:len(blocks)-1]
			}
		}
	}
	return idx
}

// file records a rule's declarations under each of its simple selectors.
func file(idx ruleIndex, selectors []string, rule [nProps][2]*decl, position int) {
	for _, sel := range selectors {
		sel = strings.TrimSpace(sel)
		if !simpleSelector.MatchString(sel) {
			continue
		}
		specificity := 1
		switch sel[0] {
		case '.':
			specificity = 2
		case '#':
			specificity = 3
		default:
			sel = strings.ToLower(sel)
		}
		st := idx[sel]
		if st == nil {
			st = &selectorStyle{}
			idx[sel] = st
		}
		for prop := range rule {
			for imp, d := range rule[prop] {
				if d != nil {
					st[prop][imp] = winner{specificity<<40 | position, d.effect}
				}
			}
		}
	}
}

// forScreen reports whether a media query list can apply on a screen: one of its queries has
// the type screen or all, or none, or is negated. Conditions are not read (see VisibleText).
func forScreen(list string) bool {
	if strings.TrimSpace(list) == "" {
		return true // an empty list matches every medium
	}
	for _, q := range strings.Split(strings.ToLower(list), ",") {
		words := strings.Fields(strings.ReplaceAll(q, "(", " ("))
		if len(words) > 0 && words[0] == "only" {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		if t := words[0]; t == "screen" || t == "all" || t == "not" || strings.HasPrefix(t, "(") {
			return true
		}
	}
	return false
}

// effectOf decides what value, lowercased, does for property prop.
func effectOf(prop int, value string) effect {
	e := effect{set: value != ""}
	switch prop {
	case display:
		e.hides = value == "none"
	case visibility:
		e.hides = value == "hidden" || value == "collapse"
	case fontSize:
		e.hides, e.relative = zeroSize(value), relativeSize(value)
	default:
		e.hides = faint(value)
	}
	return e
}

func tokenText(tokens []css.Token) string {
	var b strings.Builder
	for _, t := range tokens {
		b.Write(t.Data)
	}
	return b.String()
}

// importantSuffix is !important, with the space CSS allows after the bang.
var importantSuffix = regexp.MustCompile(`!\s*important$`)

// declaration reads a declaration of a property that hides; ok is false for any other, and
// for a font shorthand with no size.
func declaration(property []byte, values []css.Token) (d decl, ok bool) {
	switch strings.ToLower(string(property)) {
	case "display":
		d.prop = display
	case "visibility":
		d.prop = visibility
	case "font-size", "font":
		d.prop = fontSize
	case "opacity":
		d.prop = opacity
	default:
		return d, false
	}
	value := strings.ToLower(strings.TrimSpace(tokenText(values)))
	if loc := importantSuffix.FindStringIndex(value); loc != nil {
		value, d.important = strings.TrimSpace(value[:loc[0]]), true
	}
	if strings.EqualFold(string(property), "font") {
		if value = shorthandSize(value); value == "" {
			return d, false
		}
	}
	d.effect = effectOf(d.prop, value)
	return d, true
}

// inlineDecls reads a style attribute's declarations of properties that hide.
func inlineDecls(style string) []decl {
	var out []decl
	p := css.NewParser(parse.NewInputString(style), true)
	for {
		gt, _, data := p.Next()
		if gt == css.ErrorGrammar {
			if render.AtEnd(p) {
				return out
			}
			continue
		}
		if gt == css.DeclarationGrammar {
			if d, ok := declaration(data, p.Values()); ok {
				out = append(out, d)
			}
		}
	}
}

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}

// style is what the cascade gives n for the properties that hide, by index; not set when
// nothing sets one.
func style(n *nethtml.Node, idx ruleIndex) [nProps]effect {
	var best selectorStyle
	consider := func(key string) {
		st := idx[key]
		if st == nil {
			return
		}
		for prop := range st {
			for imp, w := range st[prop] {
				if w.rank > best[prop][imp].rank {
					best[prop][imp] = w
				}
			}
		}
	}
	if len(idx) > 0 {
		consider(n.Data)
		if id := attr(n, "id"); id != "" {
			consider("#" + id)
		}
		for _, class := range strings.Fields(attr(n, "class")) {
			consider("." + class)
		}
	}
	var inline []decl
	if s := attr(n, "style"); s != "" {
		inline = inlineDecls(s)
	}
	var c [nProps]effect
	for imp := range 2 {
		for prop, w := range best {
			if w[imp].rank > 0 {
				c[prop] = w[imp].effect
			}
		}
		for _, d := range inline {
			if boolIndex(d.important) == imp {
				c[d.prop] = d.effect
			}
		}
	}
	return c
}

// styleKey is what decides an element's style: its tag, id, class and style attribute.
type styleKey struct{ tag, id, class, style string }

// pruner removes what a person would not see, deciding each style once: the parser copies an
// element left open into every block after it, so thousands of elements can share one long
// style or class.
type pruner struct {
	rules ruleIndex
	// links, when set, takes the address off a link no part of which is seen, for the visibility
	// or font size it inherits from an element render.HTML removes. It is how the address of a
	// link render.HTML keeps starts (see DropHidden).
	links string
	// gaps leaves a Gap in place of each thing removed, and removes the address of every link
	// no part of which is seen; without it, unseen reports that there is such an address.
	gaps, unseen bool
	seen         map[styleKey][nProps]effect
}

// pruners is a pruner for each sheet.
func pruners(sheet string, more []string) []*pruner {
	var ps []*pruner
	for _, s := range append([]string{sheet}, more...) {
		ps = append(ps, &pruner{rules: indexSheet(s), seen: map[styleKey][nProps]effect{}})
	}
	return ps
}

// remove takes c out of n.
func (p *pruner) remove(n, c *nethtml.Node) {
	if p.gaps {
		n.InsertBefore(&nethtml.Node{Type: nethtml.TextNode, Data: Gap}, c)
	}
	n.RemoveChild(c)
}

func (p *pruner) style(n *nethtml.Node) [nProps]effect {
	k := styleKey{n.Data, attr(n, "id"), attr(n, "class"), attr(n, "style")}
	st, ok := p.seen[k]
	if !ok {
		st = style(n, p.rules)
		p.seen[k] = st
	}
	return st
}

// prune removes what a person would not see. hidden and zero are the inherited visibility
// and font size, and removed whether an element render.HTML removes set one. shows reports that text or an image to see is left in n.
func (p *pruner) prune(n *nethtml.Node, hidden, zero, removed bool) (shows bool) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch c.Type {
		case nethtml.TextNode:
			if hidden || zero {
				p.remove(n, c)
				break
			}
			shows = shows || strings.ContainsFunc(c.Data, seen)
		case nethtml.ElementNode, nethtml.DocumentNode:
			st := p.style(c)
			// rp is hidden by a browser's own style sheet. Of the other elements that sheet
			// hides, dialog and datalist are not let through the sanitiser.
			if st[display].hides || st[opacity].hides || c.Type == nethtml.ElementNode && c.Data == "rp" {
				p.remove(n, c)
				break
			}
			h, z := hidden, zero
			if v := st[visibility]; v.set {
				h = v.hides
			}
			if size := st[fontSize]; size.set {
				z = size.hides || zero && size.relative
			}
			r := removed || p.links != "" && (st[visibility].hides || st[fontSize].hides) &&
				!strings.HasPrefix(attr(c, "href"), p.links) && // a link with a mark is kept
				render.Unwraps(nethtml.Token{Type: nethtml.StartTagToken, Data: c.Data, Attr: c.Attr})
			// A font size does not hide an image; newsletters set it to zero around them.
			inside := p.prune(c, h, z, r) || c.Data == "img" && !h
			if r && c.Data == "a" && (h || z) && !inside {
				// Nothing of the link is seen, so neither is its address.
				dropHref(c)
			}
			if href := attr(c, "href"); c.Data == "a" && href != "" && !inside {
				written := !strings.HasPrefix(href, "mailto:") // by treeToText
				p.unseen = p.unseen || written && !p.gaps
				if p.gaps {
					dropHref(c)
				}
				if p.gaps && written {
					n.InsertBefore(&nethtml.Node{Type: nethtml.TextNode, Data: Gap}, next)
				}
			}
			shows = shows || inside
		}
		c = next
	}
	return shows
}

var number = regexp.MustCompile(`([+-]?(?:\d+\.?\d*|\.\d+)(?:e[+-]?\d+)?)([a-z%]*)`)

// zeroSize reports whether a font size is zero, in any unit and inside calc() and its kin, or
// less than one pixel or point.
func zeroSize(v string) bool {
	nums := number.FindAllStringSubmatch(v, -1)
	if len(nums) == 0 {
		return false
	}
	all := true
	for _, m := range nums {
		f, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return false
		}
		if f < 0 {
			return false // a negative size is invalid, so the browser ignores it
		}
		if len(nums) == 1 && (m[2] == "px" || m[2] == "pt") && f < 1 {
			return true
		}
		all = all && f == 0
	}
	return all
}

// faint reports whether an opacity, a number or a percentage, is under 0.1: too faint to read.
// What is inside cannot be made more opaque, so it hides the whole element.
func faint(v string) bool {
	pct := strings.HasSuffix(v, "%")
	f, err := strconv.ParseFloat(strings.TrimSuffix(v, "%"), 64)
	if err != nil {
		return false
	}
	if pct {
		f /= 100
	}
	return f < 0.1
}

// relativeSize reports whether a font size scales the inherited one.
func relativeSize(v string) bool {
	return v == "smaller" || v == "larger" || strings.HasSuffix(v, "%") ||
		strings.HasSuffix(v, "em") && !strings.HasSuffix(v, "rem") || strings.HasSuffix(v, "ex") || strings.HasSuffix(v, "ch")
}

// shorthandSize finds the size in a font shorthand: the part before "/" of a token that has
// one, otherwise its last token that starts like a number.
func shorthandSize(v string) string {
	size := ""
	for _, t := range strings.Fields(v) {
		if before, _, ok := strings.Cut(t, "/"); ok {
			return before
		}
		if t[0] >= '0' && t[0] <= '9' || strings.ContainsRune("+-.", rune(t[0])) || strings.HasPrefix(t, "calc(") {
			size = t
		}
	}
	return size
}
