package compose

import (
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
	nethtml "golang.org/x/net/html"
)

// VisibleText is HTMLToText for a body as Postbox renders it, leaving out the text that
// rendering hides from a person: an element styled display:none, visibility:hidden, a zero
// font size or an opacity under 0.1, by its style attribute or by a rule in sheet whose
// selector is a plain tag, class or id. html and sheet are render.HTML's output, so both are already filtered. Text hidden by
// a more complex selector is kept.
//
// The cascade is applied simply: rules in order of specificity, then of appearance, then the
// style attribute, !important after the rest; visibility and font size are inherited, display
// and opacity are not but hide what is inside. Inside @media for a screen, however deep, only
// declarations that hide count: its conditions are not read, so a rule there can hide more
// from Claude than a person sees, never show Claude what a person does not.
//
// cut reports that the text is not all of it: html passed the work budget (see budget) or its
// text passed textLimit, and is converted up to where it passed it, or the parser refused it,
// nested over 512 deep, and the text is empty. The caller marks it.
func VisibleText(html, sheet string) (text string, cut bool) {
	root, cut, err := parseBudgeted(html)
	if err != nil {
		return "", true
	}
	p := pruner{rules: indexSheet(sheet), seen: map[styleKey][nProps]effect{}}
	p.prune(root, false, false)
	text, full := treeToText(root, textLimit(html))
	return text, cut || full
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
var simpleSelector = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9]*|[.#][a-zA-Z_-][a-zA-Z0-9_-]*)$`)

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
			if p.Err() == io.EOF {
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
			if p.Err() == io.EOF {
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
	seen  map[styleKey][nProps]effect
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
// and font size.
func (p *pruner) prune(n *nethtml.Node, hidden, zero bool) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch c.Type {
		case nethtml.TextNode:
			if hidden || zero {
				n.RemoveChild(c)
			}
		case nethtml.ElementNode, nethtml.DocumentNode:
			st := p.style(c)
			// rp is hidden by a browser's own style sheet. Of the other elements that sheet
			// hides, dialog and datalist are not let through the sanitiser.
			if st[display].hides || st[opacity].hides || c.Type == nethtml.ElementNode && c.Data == "rp" {
				n.RemoveChild(c)
				break
			}
			h, z := hidden, zero
			if v := st[visibility]; v.set {
				h = v.hides
			}
			if size := st[fontSize]; size.set {
				z = size.hides || zero && size.relative
			}
			p.prune(c, h, z)
		}
		c = next
	}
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
