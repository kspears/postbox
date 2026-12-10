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
// and opacity are not but hide what is inside. Rules inside @media apply as forScreen says,
// however deep.
func VisibleText(html, sheet string) string {
	root, err := nethtml.Parse(strings.NewReader(html))
	if err != nil {
		return ""
	}
	prune(root, indexSheet(sheet), false, false)
	return treeToText(root)
}

// The properties that hide, as indexes.
const (
	display = iota
	visibility
	fontSize
	opacity
	nProps
)

// decl is a declaration of a property that hides: its index, and its value, lowercased; for a
// font shorthand, the size alone.
type decl struct {
	prop      int
	value     string
	important bool
}

// winner is the last value of one property, normal or !important, that a selector's rules
// give: rank is its rule's place in the cascade order, 0 when there is none.
type winner struct {
	rank  int
	value string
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
	applies := []bool{true} // for each open block, whether its rules apply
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
		open := applies[len(applies)-1]
		switch gt {
		case css.BeginAtRuleGrammar:
			applies = append(applies, open && strings.EqualFold(string(data), "@media") && forScreen(tokenText(p.Values())))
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
			applies = append(applies, open)
		case css.DeclarationGrammar:
			if d, ok := declaration(data, p.Values()); ok {
				rule[d.prop][boolIndex(d.important)] = &d
			}
		case css.EndRulesetGrammar, css.EndAtRuleGrammar:
			if gt == css.EndRulesetGrammar && open {
				position++
				file(idx, selectors, rule, position)
			}
			if len(applies) > 1 {
				applies = applies[:len(applies)-1]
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
					st[prop][imp] = winner{specificity<<40 | position, d.value}
				}
			}
		}
	}
}

// viewport is the window width, in CSS pixels, media queries are read against: a desktop mail
// reader. Claude is shown what a person at this width sees.
const viewport = 1024

// widthFeature is a media condition on the window's width, in px, em or rem.
var widthFeature = regexp.MustCompile(`^\(((?:min-|max-)?(?:device-)?width):([0-9]*\.?[0-9]+)(px|em|rem)\)$`)

// forScreen reports whether a media query list applies on a screen viewport pixels wide: one
// of its queries has the type screen or all, or none, and only width conditions that hold
// there. Any other condition counts as false: ignoring it could also apply a rule that shows
// text no person sees.
func forScreen(list string) bool {
	for _, q := range strings.Split(strings.ToLower(list), ",") {
		if queryHolds(strings.Join(strings.Fields(q), " ")) {
			return true
		}
	}
	return false
}

func queryHolds(q string) bool {
	parts := strings.Split(q, " and ")
	if t := strings.TrimPrefix(parts[0], "only "); !strings.HasPrefix(t, "(") {
		if t != "screen" && t != "all" {
			return false
		}
		parts = parts[1:]
	}
	for _, cond := range parts {
		m := widthFeature.FindStringSubmatch(strings.ReplaceAll(cond, " ", ""))
		if m == nil {
			return false
		}
		v, _ := strconv.ParseFloat(m[2], 64)
		if m[3] != "px" {
			v *= 16
		}
		switch {
		case strings.HasPrefix(m[1], "min-") && viewport < v,
			strings.HasPrefix(m[1], "max-") && viewport > v,
			!strings.Contains(m[1], "-") && viewport != v:
			return false
		}
	}
	return true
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
	d.value = strings.ToLower(strings.TrimSpace(tokenText(values)))
	if loc := importantSuffix.FindStringIndex(d.value); loc != nil {
		d.value, d.important = strings.TrimSpace(d.value[:loc[0]]), true
	}
	switch strings.ToLower(string(property)) {
	case "display":
		d.prop = display
	case "visibility":
		d.prop = visibility
	case "font-size":
		d.prop = fontSize
	case "font":
		d.prop, d.value = fontSize, shorthandSize(d.value)
		return d, d.value != ""
	case "opacity":
		d.prop = opacity
	default:
		return d, false
	}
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

// style is what the cascade gives n for the three properties that hide, by index; empty when
// nothing sets one.
func style(n *nethtml.Node, idx ruleIndex) [nProps]string {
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
	var c [nProps]string
	for imp := range 2 {
		for prop, w := range best {
			if w[imp].rank > 0 {
				c[prop] = w[imp].value
			}
		}
		for _, d := range inline {
			if boolIndex(d.important) == imp {
				c[d.prop] = d.value
			}
		}
	}
	return c
}

// prune removes what a person would not see. hidden and zero are the inherited visibility
// and font size.
func prune(n *nethtml.Node, rules ruleIndex, hidden, zero bool) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch c.Type {
		case nethtml.TextNode:
			if hidden || zero {
				n.RemoveChild(c)
			}
		case nethtml.ElementNode, nethtml.DocumentNode:
			st := style(c, rules)
			if st[display] == "none" || faint(st[opacity]) {
				n.RemoveChild(c)
				break
			}
			h, z := hidden, zero
			if v := st[visibility]; v != "" {
				h = v == "hidden" || v == "collapse"
			}
			if size := st[fontSize]; size != "" {
				z = zeroSize(size) || zero && relativeSize(size)
			}
			prune(c, rules, h, z)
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
