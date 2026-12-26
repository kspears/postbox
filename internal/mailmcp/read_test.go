package mailmcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	"github.com/kspears/postbox/internal/render"
)

func TestWrap(t *testing.T) {
	got := wrap("hello")
	lines := strings.Split(got, "\n")
	if len(lines) != 4 || lines[1] != lines[3] || len(lines[1]) != 16 || lines[2] != "hello" ||
		lines[0] != strings.Replace(wrapSentence, "<token>", lines[1], 1) {
		t.Fatalf("wrap: %q", got)
	}
}

// bodyText is the reading of a body that counts, the last one.
func bodyText(source string, html bool) (text string, cut bool, was string, ok bool) {
	rs, ok := readings(source, html)
	if !ok {
		return "", false, "", false
	}
	r := rs[len(rs)-1]
	return r.text, r.cut, r.was, true
}

func TestBodyTextDropsHiddenText(t *testing.T) {
	html := `<html><head><style>.x{display:none}</style></head><body>
<p>Visible words</p><p hidden>attribute hidden</p><p class="x">sheet hidden</p>
<p style="display:none">inline hidden</p><script>alert(1)</script></body></html>`
	got, _, _, _ := bodyText(html, true)
	if !strings.Contains(got, "Visible words") {
		t.Errorf("visible text missing: %q", got)
	}
	for _, s := range []string{"attribute hidden", "sheet hidden", "inline hidden", "alert", "<p>"} {
		if strings.Contains(got, s) {
			t.Errorf("%q left in %q", s, got)
		}
	}
}

// The hidden attribute hides whatever the length of the element's own style: display:none is
// written in front of it, and must not take it past the length the sanitiser drops whole.
func TestHiddenAttributeWithLongStyle(t *testing.T) {
	const limit = 64 << 10
	for _, n := range []int{100, limit - 14, limit - 13, limit - 12, limit - 1, limit, limit + 1, limit + 13} {
		// The rest of the style still counts beside the attribute, whatever its length: a rule that
		// overrides display does not show what opacity hides.
		style := "opacity:0;"
		if n > limit {
			style = "display:none;" + style // which the limit does not count
		}
		style += strings.Repeat(" ", n-len(style))
		got, _, _, _ := bodyText("<style>p{display:block!important}</style><p>Visible words</p><p hidden style=\""+style+"\">transparent</p>", true)
		if !strings.Contains(got, "Visible words") || strings.Contains(got, "transparent") {
			t.Errorf("transparent, with a style of %d bytes: %q", n, got)
		}
	}
	for _, n := range []int{100, limit - 14, limit - 13, limit - 12, limit - 1, limit, limit + 1, 4 * limit} {
		style := "color:red;" + strings.Repeat(" ", n-len("color:red;"))
		for _, tag := range []string{"p", "label"} {
			html := "<body><p>Visible words</p><" + tag + ` hidden style="` + style + `">attribute hidden</` + tag + "></body>"
			got, _, _, _ := bodyText(html, true)
			if !strings.Contains(got, "Visible words") || strings.Contains(got, "attribute hidden") {
				t.Errorf("<%s> with a style of %d bytes: %q", tag, n, got)
			}
		}
	}
}

// Text that a style sheet hides is not read when the sanitiser cuts the sheet for its length
// (render.MaxStyleSheet). A body as long as is read holds such a sheet only when the sheet grows
// as it is read; the body is then not read at all. Any other is read as it was before the limit.
func TestLongStyleSheetHidesOrIsNotRead(t *testing.T) {
	const rule = ".x{display:none}"
	fill := func(unit string, n int) string { return strings.Repeat(unit, n/len(unit)) }
	for _, size := range []int{100 << 10, maxSourceBytes} {
		for name, tt := range map[string]struct {
			open, close string // around the rule and what fills the body up
			unit        string // of the filling
			grows       int    // how many times longer it is once read
		}{
			"spaces":              {"<style>", "</style>", " ", 1},
			"one value":           {"<style>p{font-size:", "}</style>", "1 ", 1},
			"selectors":           {"<style>", "a{color:red}</style>", "a,", 1},
			"blocks":              {"<style>", "</style>", "</style><style>", 1},
			"NULs":                {"<style>", "</style>", "\x00", 3},
			"svg, < written out":  {"<svg><style>", "</style></svg>", "< ", 2},
			"svg, quotes written": {"<svg><style>", "</style></svg>", `""`, 5},
		} {
			for _, hides := range []string{`<p class="x">`, `<p class="x" hidden>`, `<label class="x">`, `<p class="x"><b hidden>y</b>`} {
				for _, first := range []bool{true, false} {
					start, end := tt.open, tt.close+"<p>Visible words</p>"+hides+"SECRET"
					if tt.unit == "1 " || tt.unit == "a," {
						// The rule has to stand outside the one that is filled.
						start = "<style>" + rule + "</style>" + start
					} else if first {
						start += rule
					} else {
						end = "{}" + rule + end
					}
					body := start + fill(tt.unit, size-len(start)-len(end)) + end
					got, _, was, ok := bodyText(body, true)
					where := fmt.Sprintf("%s, %d KiB, %s, rule first %v", name, size>>10, hides, first)
					if strings.Contains(got, "SECRET") {
						t.Errorf("%s: hidden text is read", where)
					}
					if !ok && (got != "" || was != "") {
						t.Errorf("%s: not read, but gives %.100q", where, got+was)
					}
					if tt.grows == 1 && (!ok || !strings.Contains(got, "Visible words")) {
						t.Errorf("%s: ok %v, %.100q", where, ok, got)
					}
					if tt.grows == 3 && size > render.MaxStyleSheet/3+1000 && ok {
						t.Errorf("%s: read, though its style sheet is cut", where)
					}
				}
			}
		}
	}
}

// Of a body longer than is read, webmail uses style that is not read here. As long as no rule there
// hides text, all that is read here shows in webmail too: a rule that shows text counts for both.
func TestLongStyleSheetShowsTheSameText(t *testing.T) {
	const body = `<p>Hello</p><p class="x" style="display:none">SECRET</p>`
	for _, show := range []string{".x{display:block!important}", ".x{color:red}"} {
		for _, before := range []int{0, 100 << 10, maxSourceBytes - 1000} {
			fill := func(n int) string { return strings.Repeat("td{color:red}\n", n/14) }
			doc := "<style>" + fill(before) + show + "</style>" + body + "<style>" + fill(700<<10) + "</style>"
			read, _, _, ok := bodyText(doc[:maxSourceBytes], true)
			page := render.HTML(doc, render.Options{})
			shown, _, _ := compose.VisibleText("<!doctype html>"+page.HTML, page.CSS)
			if !ok || !render.StyleCut(doc) || !strings.Contains(shown, "Hello") {
				t.Fatalf("%s after %d bytes: read %v, cut %v, webmail shows %q", show, before, ok, render.StyleCut(doc), shown)
			}
			if strings.Contains(read, "SECRET") != strings.Contains(shown, "SECRET") {
				t.Errorf("%s after %d bytes: read here %q, webmail shows %q", show, before, read, shown)
			}
		}
	}
}

// The rewrite of hidden attributes can take a style element out of the body. When webmail cuts the
// sheet because of it, the body is not read: the rules after it would count here alone.
func TestStyleCutOnlyInWebmail(t *testing.T) {
	for nuls, read := range map[int]bool{1000: true, 180_000: false} {
		doc := "<p hidden>z</p><svg><![CDATA[ ><style>" + strings.Repeat("\x00", nuls) + "{}</style> ]]></svg>" +
			`<style>.x{display:block!important}</style><p>Hello</p><p class="x" style="display:none">SECRET</p>`
		page := render.HTML(doc, render.Options{})
		if shown, _, _ := compose.VisibleText("<!doctype html>"+page.HTML, page.CSS); strings.Contains(shown, "SECRET") != read {
			t.Fatalf("%d NULs: webmail shows %q", nuls, shown)
		}
		got, _, _, ok := bodyText(doc, true)
		if ok != read || strings.Contains(got, "SECRET") != read {
			t.Errorf("%d NULs: ok %v, read %q", nuls, ok, got)
		}
	}
}

// The rewrite of hidden attributes writes the body's tree back out, and the style in it can then
// mean something else. Text is read only if it shows with the style as sent, which webmail uses,
// and with the style as rewritten.
func TestHiddenRewriteKeepsStyle(t *testing.T) {
	const none = `<p class="x" style="display:none">SECRET</p>`
	for name, tt := range map[string]struct {
		doc     string
		webmail bool // SECRET shows in webmail
	}{
		"string becomes a rule": {`<svg><style>a{color:"}.x{display:block!important}"}</style></svg>` + none, false},
		"rules change order": {`<p class="x">SECRET</p><table><style>.x{display:block}</style>` +
			`<svg><style>.x{display:none}</style></svg></table>`, false},
		"self-closed style counts": {`<style/>{}.x{display:block!important}</style>` + none, false},
		"on a tag webmail removes": {`<style/>{}.x{display:block!important}</style>` +
			`<label class="x" style="display:none">SECRET</label>`, true},
		"only the rewrite hides": {`<p class="x">SECRET</p><table><style>.x{display:none}</style>` +
			`<svg><style>.x{display:block}</style></svg></table>`, true},
	} {
		doc := "<p hidden>z</p><p>Hello</p>" + tt.doc
		page := render.HTML(doc, render.Options{})
		if shown, _, _ := compose.VisibleText("<!doctype html>"+page.HTML, page.CSS); strings.Contains(shown, "SECRET") != tt.webmail {
			t.Errorf("%s: webmail shows %q", name, shown)
		}
		if got, cut, _, ok := bodyText(doc, true); !ok || cut || !strings.Contains(got, "Hello") || strings.Contains(got, "SECRET") {
			t.Errorf("%s: read %q, cut %v, ok %v", name, got, cut, ok)
		}
	}
}

// The rewrite of hidden attributes also settles how tags nest, as a browser would, and webmail's
// sanitiser leaves them otherwise. What webmail then hides or drops is not read.
func TestHiddenRewriteNesting(t *testing.T) {
	const none = ` style="display:none">`
	for _, doc := range []string{
		`<button><div` + none + `x<button>SECRET</button></div></button>`,
		`<main><div` + none + `x</main>SECRET</div>`,
		`<p` + none + `x<form>SECRET</form></p>`,
		`<a href="https://x.test/"` + none + `x<a>SECRET</a></a>`,
		`<svg><p>SECRET</p></svg>`,
		`<math><b>SECRET</b></math>`,
		`<svg><style><b>SECRET</b></style></svg>`,
		`<svg><![CDATA[x]]><p>SECRET ]]></p></svg>`,
		`<svg><p><a href="https://x.test/SECRET">x</a></p></svg>`,
		`<head><p>SECRET</p>`,
	} {
		doc = "<p>Hello</p><p hidden>z</p>" + doc
		page := render.HTML(doc, render.Options{})
		if shown, _, _ := compose.VisibleText("<!doctype html>"+page.HTML, page.CSS); strings.Contains(shown, "SECRET") {
			t.Errorf("%s: webmail shows %q", doc, shown)
		}
		r := job{Source: doc, HTML: true}.run()
		if r.Failed || strings.Contains(r.Text, "SECRET") || !r.Cut && !strings.Contains(r.Text, "Hello") {
			t.Errorf("%s: %+v", doc, r)
		}
	}
}

// A drawing's style in a CDATA section, as drawing programs write it, costs nothing of the text.
func TestHiddenRewriteKeepsDrawings(t *testing.T) {
	doc := `<div hidden>Preheader</div><p>Hello</p><svg><style><![CDATA[ .a{fill:#fff} ]]></style><text class="a">Logo</text></svg>` +
		`<!--[if mso]><b>x</b><![endif]--><p>Bye ]]> <a href="https://x.test/">now</a></p>`
	if r := (job{Source: doc, HTML: true}).run(); r.Cut || r.Text != "Hello\nBye ]]> now <https://x.test/>" {
		t.Errorf("%+v", r)
	}
}

// An address that is not read still parts what stood around it: glued to a word, a link's token
// would not be masked.
func TestHiddenLinkAddressLeavesSpace(t *testing.T) {
	const link = `Go<a href="https://x.test/"></a>https://x.test/?k=qwerty`
	for _, doc := range []string{link, link + "<label hidden>x</label>", `<label style="display:none">x</label>` + link} {
		if r := (job{Source: doc, HTML: true, Redact: true}).run(); r.Text != "Go https://x.test/?[…]" {
			t.Errorf("%s: %+v", doc, r)
		}
	}
}

// Leaving an address out shows nothing that was masked with it there: a number it parted, or one
// it was the code word of. The words around it stay.
func TestHiddenLinkAddressKeepsMasks(t *testing.T) {
	const link = `<a href="https://x.test/login">x</a>`
	for _, tt := range []struct{ doc, secret string }{
		{`<p>card 4539 1488 <label hidden>` + link + `</label>0343 6467 charged</p>`, "4539"},
		{`<p>SSN 212-67-<label style="display:none">` + link + `</label>4038 on file, charged</p>`, "212"},
		{`<p>https://x.test/?k=abc<label hidden>` + link + `</label>defqwerty charged</p>`, "qwerty"},
		{`<p>card 4539 1488 <a href="mailto:"></a>0343 6467 charged</p>`, "4539"},
		{`<p>SSN <a href="mailto:">212-67-</a>4038 on file, charged</p>`, "212"},
		{`<p>see https://x.test/r?token=<a href="mailto:">abc</a>defqwerty charged</p>`, "qwerty"},
		{`<p>Hi <a href="https://x.test/login"></a> 482913 charged</p>`, "482913"},
		{`<p>Hi <a href="https://x.test/login"></a>482913 charged</p>`, "482913"},
	} {
		// The empty link makes a body be read twice.
		for _, doc := range []string{tt.doc, tt.doc + `<a href="https://x.test/"></a>`, "<p hidden>z</p>" + tt.doc} {
			r := job{Source: doc, HTML: true, Redact: true}.run()
			if strings.Contains(r.Text, tt.secret) || !strings.Contains(r.Text, "charged") {
				t.Errorf("%s: %+v", doc, r)
			}
		}
	}
}

// The words around an address that is left out, or beside one, stay.
func TestHiddenLinkAddressKeepsWords(t *testing.T) {
	for doc, want := range map[string]string{
		`<a href="https://x.test/"></a>Important update`:                                       "Important update",
		`<a href="https://x.test/123456789"></a>Important update`:                              "Important update",
		`<p>Please <a href="mailto:">email</a>.</p><a href="https://x.test/"></a>`:             "Please email.",
		`<p>Go<a href="https://x.test/a">on</a>, now</p><a href="https://x.test/b">&nbsp;</a>`: "Goon <https://x.test/a>, now",
		`<p>Name<label hidden>x</label>, please</p><a href="https://x.test/"></a>`:             "Name, please",
	} {
		if r := (job{Source: doc, HTML: true, Redact: true}).run(); r.Text != want {
			t.Errorf("%s: %+v", doc, r)
		}
	}
}

// Characters no font draws can spell text for a model: where webmail drops them they are left out.
func TestHiddenRewriteUnseenText(t *testing.T) {
	secret := strings.Map(func(r rune) rune { return r + 0xE0000 }, "SECRET")
	for _, doc := range []string{
		`<p hidden>z</p><p>Hello</p><svg><p>` + secret + `</p></svg>`,
		`<p hidden>z</p><p>Hello</p><svg><p>` + secret + ` ]]></p></svg>`,
		`<p>Hello</p><p hidden>z</p><head><p>` + secret + `</p>`,
	} {
		if r := (job{Source: doc, HTML: true}).run(); strings.Contains(r.Text, secret) || !r.Cut && r.Text != "Hello" {
			t.Errorf("%+q: %+v", doc, r)
		}
	}
}

// Webmail's page has a doctype, so there a table ends the paragraph it stands in.
func TestTableInParagraph(t *testing.T) {
	for doc, want := range map[string]string{
		`<p>Hello<table></table><span style="display:none"></p>SECRET`:                                      "Hello",
		`<p hidden>z</p><p>Hello<table></table><span style="display:none"></p>SECRET`:                       "Hello",
		`<!doctype html><p hidden>z</p><p>Hello<table></table><span style="display:none"></p>SECRET`:        "Hello",
		`<!doctype html><div hidden>z</div><p style="display:none">x<table><tr><td>Hello</td></tr></table>`: "Hello",
		`<!doctype html><div hidden>z</div><p style="font-size:0">x<table><tr><td>Hello</td></tr></table>`:  "Hello",
		`<p>Hello<table><tr><td>there</td></tr></table>you</p>`:                                             "Hello\nthere\nyou",
	} {
		page := render.HTML(doc, render.Options{})
		if shown, _, _ := compose.VisibleText("<!doctype html>"+page.HTML, page.CSS); strings.Contains(shown, "SECRET") {
			t.Errorf("%s: webmail shows it", doc)
		}
		if r := (job{Source: doc, HTML: true}).run(); r.Cut || r.Text != want {
			t.Errorf("%s: %+v", doc, r)
		}
	}
}

// Raw text and CDATA after an svg cannot be taken out by themselves: a body where they show other
// words or addresses once rewritten is not read.
func TestHiddenRewriteFixedText(t *testing.T) {
	var fonts strings.Builder
	for i := range 400 {
		fmt.Fprintf(&fonts, "<font size=%d>", i)
	}
	for _, doc := range []string{
		// Past the work budget, what the text shows is not known.
		`<p hidden>z</p><svg></svg><p>SECRET ]]></p>` + fonts.String() + strings.Repeat("<p>x</p>", 3000),
		`<svg></svg><div hidden>SEC RET ]]></div><svg><p>SECRET ]]></p></svg>`,
		`<p hidden>z</p><svg><style><p><a href="https://x.test/SECRET"><img src="cid:a"></a></p></style></svg>`,
	} {
		if r := (job{Source: doc, HTML: true}).run(); !r.Cut || r.Text != "" {
			t.Errorf("%.200s: cut %v, %.200q", doc, r.Cut, r.Text)
		}
	}
	// Webmail, which does not hide by the attribute, showing more of it is no reason.
	r := job{Source: `<p>Hello</p><svg></svg><p hidden>a ]]> b</p><p>c ]]> d</p>`, HTML: true}.run()
	if r.Cut || r.Text != "Hello\nc ]]> d" {
		t.Errorf("%+v", r)
	}
}

// Rows with no end tags nest in webmail's rendering up to its work budget: what is past it is not
// read, and the body is marked.
func TestHiddenRewritePastBudget(t *testing.T) {
	doc := `<p hidden>z</p><p>Hello</p><table>` + strings.Repeat("<tr><td>r", 5000) + `</table><p>END</p>`
	if r := (job{Source: doc, HTML: true}).run(); !r.Cut || !strings.HasPrefix(r.Text, "Hello") || strings.Contains(r.Text, "END") {
		t.Errorf("cut %v: %.100q", r.Cut, r.Text)
	}
}

// The address of a link is read only if something of the link shows.
func TestHiddenLinkAddress(t *testing.T) {
	const link = `<a href="https://x.test/SECRET">x</a>`
	for doc, want := range map[string]bool{
		`<div style="visibility:hidden">` + link + `</div>`:                                               false,
		`<div style="font-size:0">` + link + `</div>`:                                                     false,
		`<a href="https://x.test/SECRET"></a>`:                                                            false,
		`<p hidden>z</p><a href="/b"><select><a href="https://x.test/SECRET">&#8203;&nbsp;<img></a>Hello`: false,
		`<a href="https://x.test/SECRET"><b hidden>x</b></a>`:                                             false,
		`<div style="font-size:0"><a href="https://x.test/SECRET"><img src="cid:a"></a></div>`:            true,
		link: true,
		`<a href="https://x.test/SECRET"><label hidden>x</label></a>`: false,
		`<a href="https://x.test/SECRET">&zwnj;&#847;&nbsp;</a>`:      false,
	} {
		if got, _, _, ok := bodyText("<p>Hello</p>"+doc, true); !ok || !strings.Contains(got, "Hello") || strings.Contains(got, "SECRET") != want {
			t.Errorf("%s: %q", doc, got)
		}
	}
}

// What only the style as sent hides can be why something beside it is masked or left out: a code
// word, a space before a link, the line a quote starts with. That stays masked or left out.
func TestHiddenRewriteKeepsMasks(t *testing.T) {
	const rewritten = `<style/>{}.x{display:inline!important}.y{display:none}</style><p hidden>z</p><p>Hello</p>`
	const x = `<span class="x" style="display:none">`
	for name, tt := range map[string]struct{ doc, secret string }{
		"code word":           {`<p>` + x + `your code</span> 482913</p>`, "482913"},
		"code word uncovered": {`<div>` + x + `your code</span><label style="display:none">` + strings.Repeat("word ", 60) + `</label> 482913</div>`, "482913"},
		"space before a link": {`<p>Go` + x + ` to </span><span class="y"> now </span>https://x.test/?k=qwerty</p>`, "qwerty"},
		"start of a link":     {`<p>` + x + `https://x.test/</span>?k=qwerty</p>`, "qwerty"},
		"end of a token":      {`<p>https://x.test/qwerty8Kx9Lm` + x + `2Pq4Rt6Vw8Yz</span></p>`, "qwerty"},
		"number in pieces":    {`<p>Rooms 48, 29, 4829 and 13 are free.</p><p>` + strings.Repeat("word ", 60) + `</p><p>Your code is 48` + x + `</span>29` + x + `</span>13</p>`, "48 29"},
		"token in pieces":     {`<p>Tokens: qw, er, ty, z.</p><p>https://x.test/r?k=qw` + x + `</span>er` + x + `</span>ty</p>`, "er ty"},
		"start of a quote":    {`<div>` + x + `From: Bob</span></div><div>Sent: Monday</div><div>Subject: Plan</div><p>qwerty</p>`, "qwerty"},
	} {
		r := job{Source: rewritten + tt.doc, HTML: true, Redact: true, Strip: true}.run()
		if r.Failed || !strings.Contains(r.Text, "Hello") || strings.Contains(r.Text, "your") || strings.Contains(r.Text, tt.secret) {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

// What webmail and the first reading both show is read as it is, though the sheets differ.
func TestHiddenRewriteLosesNothingShown(t *testing.T) {
	const filler = "Thanks for shopping with us again this year. "
	order := `<p>Your order 48291 is ready.</p><p>Please login to see it.</p><p>` + strings.Repeat(filler, 3) + `</p><p>Order 48291 ships Monday.</p>`
	for name, tt := range map[string]struct{ doc, want string }{
		"number masked elsewhere": {`<svg><style>text{font-family:"Arial",sans-serif}</style></svg>` + order, "Order 48291 ships Monday."},
		"with something hidden":   {`<style/>{}.x{display:block!important}</style><p class="x" style="display:none">SECRET</p>` + order, "Order 48291 ships Monday."},
		"no-break space":          {`<style/>{}.x{display:inline!important}</style><p><span class="x" style="display:none"> </span>&nbsp;Hello there</p>`, "Hello there"},
	} {
		r := job{Source: "<p hidden>z</p><p>Hi</p>" + tt.doc, HTML: true, Redact: true, Strip: true}.run()
		if !strings.Contains(r.Text, tt.want) || strings.Contains(r.Text, "SECRET") || strings.Contains(r.Text, "[…]") {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestCutCountsCharacters(t *testing.T) {
	text := strings.Repeat("é", 10)
	got, more := cut(text, 2, 5)
	if got != strings.Repeat("é", 5) || !more {
		t.Errorf("cut: %q %v", got, more)
	}
	if got, more := cut(text, 8, 5); got != "éé" || more {
		t.Errorf("tail: %q %v", got, more)
	}
}

func TestCursor(t *testing.T) {
	c, err := parseCursor("1796614111.42")
	if err != nil || c.UID != 42 || c.Date.Unix() != 1796614111 {
		t.Errorf("parse: %+v %v", c, err)
	}
	for _, bad := range []string{"x", "1.", ".2", "1.-2"} {
		if _, err := parseCursor(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestKept(t *testing.T) {
	tests := []struct {
		folder string
		flags  []imap.Flag
		want   bool
	}{
		{"INBOX", []imap.Flag{kwMoved}, true},
		{"Archive", []imap.Flag{kwMoved}, false},
		{"Archive", []imap.Flag{kwKept}, true},
		{"INBOX", nil, false},
	}
	for _, tt := range tests {
		if got := isKept(tt.folder, tt.flags); got != tt.want {
			t.Errorf("%s %v: %v", tt.folder, tt.flags, got)
		}
	}
}

// Text hidden by an element the sanitiser removes while keeping its text is not read, in the
// process and through the helper: hidden, display:none, a class rule and a zero size.
func TestHiddenOnRemovedElements(t *testing.T) {
	run := func(doc string) string {
		j := job{Source: doc, HTML: true, Redact: true}
		got := j.run()
		if r, err := convert(t.Context(), "a@example.test", j); err != nil || r.Failed || r.Text != got.Text {
			t.Errorf("%s: helper gave %q, failed %v, %v; run %q", doc, r.Text, r.Failed, err, got.Text)
		}
		return got.Text
	}
	for _, tag := range []string{"label", "button", "form", "legend", "x-y", "dialog", "datalist"} {
		for _, hide := range []string{`hidden`, `style="display:none"`, `class="h"`, `style="font-size:0"`} {
			doc := fmt.Sprintf(`<style>.h{display:none}</style><p>Before</p><%s %s>SECRET <b>SECRET</b></%[1]s><p>After</p>`, tag, hide)
			if got := run(doc); strings.Join(strings.Fields(got), " ") != "Before After" {
				t.Errorf("%s: %q", doc, got)
			}
		}
		// The same element shown reads as before.
		doc := fmt.Sprintf(`<style>.h{display:none}</style><p>Before</p><%s class="k">Shown</%[1]s><p>After</p>`, tag)
		if got := run(doc); strings.Join(strings.Fields(got), " ") != "Before Shown After" {
			t.Errorf("%s: %q", doc, got)
		}
	}
	if got := run(`<style>.h{display:none}</style><label style="display:none">SECRET1</label><button hidden>SECRET2</button>` +
		`<form hidden>SECRET3</form><label class="h">SECRET4</label><x-y hidden>SECRET5</x-y><legend style="font-size:0">SECRET6</legend>`); got != "" {
		t.Errorf("all six: %q", got)
	}
}

// The hidden attribute is read from the body as sent: written back out for the sanitiser, these
// parse to another tree, where a hidden button or nobr ends before the text.
func TestHiddenAttributeMisnested(t *testing.T) {
	for _, tag := range []string{"button", "nobr"} {
		doc := fmt.Sprintf(`A<%[1]s hidden><table><%[1]s></%[1]s>SECRET</table></%[1]s>B`, tag)
		if got := (job{Source: doc, HTML: true}).run().Text; strings.Contains(got, "SECRET") {
			t.Errorf("%s: %q", doc, got)
		}
	}
	// A later body or html tag adds its attributes to the first.
	for _, doc := range []string{`<body style="margin:0"><p>SECRET</p><body hidden>`, `<html style="margin:0"><p>SECRET</p><html hidden style="color:red">`} {
		if got := (job{Source: doc, HTML: true}).run().Text; got != "" {
			t.Errorf("%s: %q", doc, got)
		}
	}
}

// A number masked beside hidden text stays masked without it, and what main shows stays shown.
func TestHiddenTextKeepsMasks(t *testing.T) {
	const visa = "4111111111111111"
	for doc, want := range map[string]string{
		`<label style="display:none">Your verification code is</label><p>482913</p>`:                                                                                                           "[number]",
		`<x-pre hidden>Your sign-in code</x-pre><h1>482913</h1><p>Enter it to continue.</p>`:                                                                                                   "[number]\nEnter it to continue.",
		`<p>Card <b>` + visa + `</b><button hidden> Copy </button>Visa</p>`:                                                                                                                    "Card [card ••1111]   Visa",
		`<p>Your code: <b>482913</b><button hidden> Copy </button>Expires in 10 minutes</p>`:                                                                                                   "Your code: [code]   Expires in 10 minutes",
		`SSN<label hidden>: </label>123-45-6789`:                                                                                                                                               "SSN   [ssn]",
		`<p>Card 4111 1111<label hidden> x</label> 1111 1111 charged.</p>`:                                                                                                                     "Card [card] charged.",
		`<form hidden>Login</form><p>` + strings.Repeat("a ", 30) + `Order 482913, $42.10.</p>`:                                                                                                strings.Repeat("a ", 30) + "Order 482913, $42.10.",
		`SSN<label hidden>: </label>123-45-6789. Order 123, item 45, ext 6789.`:                                                                                                                "SSN   [ssn]. Order 123, item 45, ext 6789.",
		`<table><tr><td><label hidden>Qty </label>2</td><td><label hidden>Price </label>40</td></tr></table>`:                                                                                  "2   40",
		`<table><tr><td>Qty</td><td>2</td><td><label hidden>-</label>14 March</td></tr></table>`:                                                                                               "Qty2   14 March",
		`<label hidden>Your code is</label><p>482 913</p><p>Room 482, seat 913. ` + strings.Repeat("a ", 30) + `Order 482 913</p>`:                                                             "[number]\nRoom 482, seat 913. " + strings.Repeat("a ", 30) + "Order [number]",
		`code ` + strings.Repeat("a", 37) + `<label hidden>x</label>482913`:                                                                                                                    "code " + strings.Repeat("a", 37) + "   [code]",
		`Your code: 48291<label hidden> or </label> 3377`:                                                                                                                                      "Your code: [number]",
		`<form hidden>Login</form><p>Ref 100234 2026-12-14 10:30, 45.99 USD</p>`:                                                                                                               "Ref [number] 2026-12-14 10:30, 45.99 USD",
		`<style>.m{display:none}</style><table><tr><td><label class=m>Order: </label>88213</td><td><label class=m>Qty: </label>2</td><td><label class=m>Price: </label>4000</td></tr></table>`: "88213   2   4000",
		`<p>Login to see</p><table><tr><td><label hidden>Units: </label>150</td><td><label hidden>Sold: </label>120</td></tr></table>`:                                                         "Login to see\n150   120",
		`A</p><label hidden>x</label></p>B`:                                                                                                                                                    "A\n\nB",
		`<form hidden>Login</form><p>Order 5188505</p><p>` + strings.Repeat("a ", 30) + `<a href="https://shop.test/o/5188505">Track 5188505</a></p>`:                                          "Order [number]\n" + strings.Repeat("a ", 30) + "Track [number] <https://shop.test/o/5188505>",
		`<label hidden>Your code: </label>see https://x.test/o/482913 and 482913`:                                                                                                              "see https://x.test/o/[number] and [number]",
		`<label hidden>x</label><p>Order 100234: https://shop.test/o?id=100234</p>`:                                                                                                            "Order 100234: https://shop.test/o?[…]",
		`<form hidden>Login</form><p>Paid $45.99 on 2026-12-14. See https://shop.test/u</p>`:                                                                                                   "Paid $45.99 on 2026-12-14. See https://shop.test/u",
	} {
		if got := (job{Source: doc, HTML: true, Redact: true}).run().Text; got != want {
			t.Errorf("%s:\n got  %q\n want %q", doc, got, want)
		}
	}
	// A phone number beside a short number and a decimal fraction are shown (see exempt), but not
	// one that is masked with the hidden text in place.
	for doc, want := range map[string]string{
		`<label hidden>x</label><p>Call 555-123-4567 24 hours a day</p>`:               "Call 555-123-4567 24 hours a day",
		`<label hidden>x</label><p>Press 1 555-123-4567</p><p>Got 0.123451206 SOL</p>`: "Press 1 555-123-4567\nGot 0.123451206 SOL",
		`Account <label hidden>12</label> 555-123-4567 24 now`:                         "Account   [number] now",
		`Call 555-123-4567 24<label hidden> 9876</label> hours`:                        "Call [number] hours",
		`Call 555-123-4567<label hidden> 9876</label> 24 hours`:                        "Call [number] hours",
		`Call 555-123-4567 2<label hidden>x</label>4 hours`:                            "Call [number]   4 hours",
		`Got 0.123451206<label hidden> 77</label> SOL`:                                 "Got 0.[number] SOL",
		`Ref 12<label hidden>34</label>.123451206 SOL`:                                 "Ref [number] SOL",
		`https://x.test/<label hidden>a</label> 555-123-4567 24`:                       "https://x.test/ 555-123-4567 24",
		`<label hidden>https://x.test/</label>555-123-4567 24`:                         "[number]",
		`https://x.test/<label hidden>x </label>555-123-4567 24`:                       "https://x.test/[number]",
		`<p><label hidden>x</label></p>https://x.test/555-123-4567 24`:                 "https://x.test/[number ••6724]",
		`https://x.test/?a=(<label hidden>3</label> 0.123451206 SOL`:                   "https://x.test/?[…] 0.[number] SOL",
		`https://x.test/?a=<label hidden>(</label>4111 1111 1111 1111 now`:             "https://x.test/?[…] [number] now",
	} {
		if got := (job{Source: doc, HTML: true, Redact: true}).run().Text; got != want {
			t.Errorf("%s:\n got  %q\n want %q", doc, got, want)
		}
	}
	// With quotes taken out, a number stands where it does on main without them.
	for doc, want := range map[string]string{
		`<p>Hi</p><form hidden>Your code:</form><blockquote><p>` + strings.Repeat("quoted words ", 9) + `</p></blockquote><p>482913</p>`: "Hi\n> [quoted text omitted]\n[number]",
		`<label hidden>Login</label><p>Yes, PO 556677 is right.</p><blockquote><p>Is PO 556677 right?</p></blockquote>`:                  "Yes, PO [number] is right.\n> [quoted text omitted]",
		`<div>It is 482913</div><label hidden>x</label><blockquote><p>What code?</p></blockquote>`:                                       "It is 482913\n> [quoted text omitted]",
	} {
		if got := (job{Source: doc, HTML: true, Strip: true, Redact: true}).run().Text; got != want {
			t.Errorf("%s:\n got  %q\n want %q", doc, got, want)
		}
	}
}

// A body too complex to convert with its hidden text in place shows no digit, though without the
// text it converts whole: the word that has the number masked can be past the cut.
func TestHiddenTextPastCut(t *testing.T) {
	long := strings.Repeat("z", 4000)
	for doc, want := range map[string]string{
		`<p>Use 482913</p><label style="display:none"><a href="mailto:` + long + `">` + strings.Repeat("<p><i></i></p>", 12000) + `</a>is your code</label>`:                                     "Use [number]",
		`<p>Call 555-123-4567 24</p><label style="display:none"><a href="https://y.test/` + long + `">` + strings.Repeat("<p><i></i></p>", 12000) + `</a>9876</label><p>Got 0.123451206 SOL</p>`: "Call [number]\n\nGot [number] SOL",
	} {
		if r := (job{Source: doc, HTML: true, Redact: true}).run(); r.Text != want || !r.Cut {
			t.Errorf("%.40s: got %.200q, cut %v; want %q, cut", doc, r.Text, r.Cut, want)
		}
	}
}

// Elements a browser's own style sheet hides: rp is let through by the sanitiser and dropped;
// dialog and datalist are not let through, so their text is shown in Postbox's reader as plain
// text, and is read as shown.
func TestBrowserHiddenElements(t *testing.T) {
	for doc, want := range map[string]string{
		`<p>Hello<ruby><rp>RP TEXT</rp></ruby></p>`: "Hello",
		`<p>Hello</p><dialog>Shown</dialog>`:        "Hello\nShown",
		`<p>Hello</p><datalist>Shown</datalist>`:    "Hello\nShown",
	} {
		if got, _, _, _ := bodyText(doc, true); got != want {
			t.Errorf("%s: %q, want %q", doc, got, want)
		}
	}
}
