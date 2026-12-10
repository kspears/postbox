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
	rules := parseRules(css)
	slices.SortStableFunc(rules, func(a, b cssRule) int { return cmp.Compare(a.specificity, b.specificity) })
	prune(root, rules, false, false)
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

// parseRules returns css's rules with simple selectors, in order.
func parseRules(css string) []cssRule {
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
			if ok && slices.Contains([]string{"screen", "all", "only screen"}, strings.TrimSpace(media)) {
				rules = append(rules, parseRules(body)...)
			}
			continue
		}
		decls := parseDecls(body)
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

func (r cssRule) matches(n *nethtml.Node) bool {
	switch r.selector[0] {
	case '.':
		return slices.Contains(strings.Fields(attr(n, "class")), r.selector[1:])
	case '#':
		return attr(n, "id") == r.selector[1:]
	default:
		return strings.ToLower(n.Data) == r.selector
	}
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

func style(n *nethtml.Node, rules []cssRule) computed {
	var c computed
	var decls []decl
	for _, r := range rules {
		if r.matches(n) {
			decls = append(decls, r.decls...)
		}
	}
	decls = append(decls, parseDecls(attr(n, "style"))...)
	for _, important := range []bool{false, true} {
		for _, d := range decls {
			if d.important == important {
				c.set(d)
			}
		}
	}
	return c
}

// prune removes what a person would not see. hidden and zero are the inherited visibility
// and font size.
func prune(n *nethtml.Node, rules []cssRule, hidden, zero bool) {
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
