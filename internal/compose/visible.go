package compose

import (
	"regexp"
	"strings"

	nethtml "golang.org/x/net/html"
)

// VisibleText is HTMLToText for a body as Postbox renders it, leaving out the text that
// rendering hides from a person: an element styled display:none, visibility:hidden or a zero
// font size, by its style attribute or by a rule in css whose selector is a plain tag, class
// or id. html and css are render.HTML's output, so both are already filtered. Text hidden by a
// more complex selector is kept.
func VisibleText(html, css string) string {
	root, err := nethtml.Parse(strings.NewReader(html))
	if err != nil {
		return ""
	}
	rules := hidingSelectors(css)
	prune(root, rules)
	return treeToText(root)
}

func prune(n *nethtml.Node, rules map[string]bool) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == nethtml.ElementNode && hidden(c, rules) {
			n.RemoveChild(c)
		} else {
			prune(c, rules)
		}
		c = next
	}
}

func hidden(n *nethtml.Node, rules map[string]bool) bool {
	if hides(attr(n, "style")) || rules[strings.ToLower(n.Data)] {
		return true
	}
	if id := attr(n, "id"); id != "" && rules["#"+id] {
		return true
	}
	for _, class := range strings.Fields(attr(n, "class")) {
		if rules["."+class] {
			return true
		}
	}
	return false
}

// simpleSelector is a selector hidingSelectors understands: a tag, a class or an id.
var simpleSelector = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9]*|[.#][a-zA-Z_-][a-zA-Z0-9_-]*)$`)

// hidingSelectors returns the simple selectors of css's rules that hide what they match. Rules
// inside an at-rule such as @media count as if they always applied.
func hidingSelectors(css string) map[string]bool {
	out := map[string]bool{}
	for _, block := range strings.Split(css, "}") {
		selectors, decls, ok := strings.Cut(block, "{")
		if !ok {
			continue
		}
		// An at-rule's own header ends at the last "{" before the declarations.
		if i := strings.LastIndex(decls, "{"); i >= 0 {
			selectors, decls = decls[:i], decls[i+1:]
		}
		if !hides(decls) {
			continue
		}
		for _, sel := range strings.Split(selectors, ",") {
			sel = strings.TrimSpace(sel)
			if simpleSelector.MatchString(sel) {
				if sel[0] != '.' && sel[0] != '#' {
					sel = strings.ToLower(sel)
				}
				out[sel] = true
			}
		}
	}
	return out
}

var zeroSize = regexp.MustCompile(`^[0.]+(px|pt|em|rem|ex|ch|%)?$`)

// hides reports whether a list of declarations hides its element.
func hides(decls string) bool {
	for _, d := range strings.Split(decls, ";") {
		prop, value, ok := strings.Cut(d, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		value = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "!important")))
		switch {
		case prop == "display" && value == "none",
			prop == "visibility" && (value == "hidden" || value == "collapse"),
			prop == "font-size" && zeroSize.MatchString(value):
			return true
		}
	}
	return false
}
