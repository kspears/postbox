package compose

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"

	nethtml "golang.org/x/net/html"
)

// VisibleText is HTMLToText for a body as Postbox renders it, leaving out the text that
// rendering hides from a person: an element styled display:none, visibility:hidden or a zero
// font size, by its style attribute or by a rule in css whose selector is a plain tag, class
// or id. html and css are render.HTML's output, so both are already filtered. Text hidden by a
// more complex selector is kept.
//
// The cascade is applied simply: rules in order of specificity, then of appearance, then the
// style attribute, !important after the rest; visibility and font size are inherited, display
// is not. Rules inside @media apply only for "screen" and "all".
func VisibleText(html, css string) string {
	root, err := nethtml.Parse(strings.NewReader(html))
	if err != nil {
		return ""
	}
	rules := parseRules(css, 0)
	slices.SortStableFunc(rules, func(a, b cssRule) int { return cmp.Compare(a.specificity, b.specificity) })
	prune(root, indexRules(rules), false, false)
	return treeToText(root)
}

type decl struct {
	prop, value string
	important   bool
}

type cssRule struct {
	selector    string
	specificity int
	decls       []decl
}

// simpleSelector is a selector the cascade understands: a tag, a class or an id.
var simpleSelector = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9]*|[.#][a-zA-Z_-][a-zA-Z0-9_-]*)$`)

// maxMediaDepth is how deep @media blocks nest before their rules are ignored. Each level
// rescans its block, so without a limit a block nested thousands deep costs depth times length.
const maxMediaDepth = 3

// parseRules returns css's rules with simple selectors, in order. nesting is how many @media
// blocks enclose css.
func parseRules(css string, nesting int) []cssRule {
	var rules []cssRule
	for css != "" {
		open := strings.IndexByte(css, '{')
		if open < 0 {
			break
		}
		prelude := strings.TrimSpace(css[:open])
		end, depth := open, 0
		for ; end < len(css); end++ {
			if css[end] == '{' {
				depth++
			} else if css[end] == '}' {
				if depth--; depth == 0 {
					break
				}
			}
		}
		body := css[open+1 : min(end, len(css))]
		css = css[min(end+1, len(css)):]
		if strings.HasPrefix(prelude, "@") {
			media, ok := strings.CutPrefix(strings.ToLower(prelude), "@media")
			if ok && nesting < maxMediaDepth && slices.Contains([]string{"screen", "all", "only screen"}, strings.TrimSpace(media)) {
				rules = append(rules, parseRules(body, nesting+1)...)
			}
			continue
		}
		// Only the last declaration of each hiding property can count, so a rule's selectors
		// share at most six: a long selector list over a long block cannot multiply.
		decls := hiding(parseDecls(body))
		for _, sel := range strings.Split(prelude, ",") {
			sel = strings.TrimSpace(sel)
			if !simpleSelector.MatchString(sel) {
				continue
			}
			spec := 1
			switch sel[0] {
			case '.':
				spec = 10
			case '#':
				spec = 100
			default:
				sel = strings.ToLower(sel)
			}
			rules = append(rules, cssRule{selector: sel, specificity: spec, decls: decls})
		}
	}
	return rules
}

// hiding keeps, of decls, the last declaration of each hiding property, normal and
// !important.
func hiding(decls []decl) []decl {
	var last [3][2]*decl
	for i, d := range decls {
		if p := property(d); p >= 0 {
			last[p][boolIndex(d.important)] = &decls[i]
		}
	}
	var out []decl
	for _, byImportance := range last {
		for _, d := range byImportance {
			if d != nil {
				out = append(out, *d)
			}
		}
	}
	return out
}

// importantSuffix is !important, with the space CSS allows after the bang.
var importantSuffix = regexp.MustCompile(`!\s*important$`)

func parseDecls(s string) []decl {
	var out []decl
	for _, d := range strings.Split(s, ";") {
		prop, value, ok := strings.Cut(d, ":")
		if !ok {
			continue
		}
		value = strings.ToLower(strings.TrimSpace(value))
		important := false
		if loc := importantSuffix.FindStringIndex(value); loc != nil {
			value, important = value[:loc[0]], true
		}
		out = append(out, decl{strings.ToLower(strings.TrimSpace(prop)), strings.TrimSpace(value), important})
	}
	return out
}

// computed is what the cascade gives an element for the three properties that hide.
type computed struct {
	display, visibility, fontSize string
}

func (c *computed) set(d decl) {
	switch d.prop {
	case "display":
		c.display = d.value
	case "visibility":
		c.visibility = d.value
	case "font-size":
		c.fontSize = d.value
	case "font":
		if size := shorthandSize(d.value); size != "" {
			c.fontSize = size
		}
	}
}

// winner is the last declaration of one property, normal or !important, that a selector's
// rules give: rank is its rule's place in the cascade order, -1 when there is none.
type winner struct {
	rank  int
	value decl
}

// selectorStyle holds a selector's winners, by property (display, visibility, font size) and
// importance.
type selectorStyle [3][2]winner

// ruleIndex maps a selector ("p", ".note", "#id") to its winners. Only the last declaration
// of each property can count, so an element costs one lookup per tag, class and id whatever
// the number of rules: a style sheet repeating one rule many times cannot make reading slow.
type ruleIndex map[string]*selectorStyle

func indexRules(rules []cssRule) ruleIndex {
	idx := ruleIndex{}
	for rank, r := range rules {
		st := idx[r.selector]
		if st == nil {
			st = &selectorStyle{}
			for p := range st {
				st[p] = [2]winner{{rank: -1}, {rank: -1}}
			}
			idx[r.selector] = st
		}
		for _, d := range r.decls {
			if p := property(d); p >= 0 {
				st[p][boolIndex(d.important)] = winner{rank, d}
			}
		}
	}
	return idx
}

// property numbers the three properties that hide, or -1 for any other, and for a font
// shorthand with no size.
func property(d decl) int {
	switch d.prop {
	case "display":
		return 0
	case "visibility":
		return 1
	case "font-size":
		return 2
	case "font":
		if shorthandSize(d.value) != "" {
			return 2
		}
	}
	return -1
}

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}

func style(n *nethtml.Node, idx ruleIndex) computed {
	var matched []*selectorStyle
	keys := []string{strings.ToLower(n.Data), "#" + attr(n, "id")}
	for _, class := range strings.Fields(attr(n, "class")) {
		keys = append(keys, "."+class)
	}
	for _, k := range keys {
		if st := idx[k]; st != nil {
			matched = append(matched, st)
		}
	}
	inline := parseDecls(attr(n, "style"))
	var c computed
	for imp, important := range []bool{false, true} {
		for p := range 3 {
			best := winner{rank: -1}
			for _, st := range matched {
				if w := st[p][imp]; w.rank > best.rank {
					best = w
				}
			}
			if best.rank >= 0 {
				c.set(best.value)
			}
		}
		for _, d := range inline {
			if d.important == important {
				c.set(d)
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
			if st.display == "none" {
				n.RemoveChild(c)
				break
			}
			h, z := hidden, zero
			if st.visibility != "" {
				h = st.visibility == "hidden" || st.visibility == "collapse"
			}
			if st.fontSize != "" {
				z = zeroSize(st.fontSize) || zero && relativeSize(st.fontSize)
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
