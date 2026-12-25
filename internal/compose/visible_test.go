package compose

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestVisibleText(t *testing.T) {
	html := `<p>Shown</p>
<p style="display: none">inline none</p>
<p style="visibility:hidden">inline hidden</p>
<p style="font-size:0px">zero size</p>
<p style="font-size: 0 !important">zero important</p>
<p class="a sneaky">by class</p>
<p id="secret">by id</p>
<span>by tag</span>
<div class="x"><p>nested under complex</p></div>
<p style="font-size:10px">Also shown</p>`
	css := `.sneaky{display:none}#secret{visibility:hidden}span{font-size:0}@media all{.other{display:none}}div p{display:none}`
	got, _, _ := VisibleText(html, css)
	for _, gone := range []string{"inline none", "inline hidden", "zero size", "zero important", "by class", "by id", "by tag"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q left in: %q", gone, got)
		}
	}
	for _, kept := range []string{"Shown", "Also shown", "nested under complex"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%q missing: %q", kept, got)
		}
	}
}

func TestVisibleTextHides(t *testing.T) {
	for _, c := range []struct{ html, css string }{
		{`<p style="font:0/0 a">x</p>`, ""},
		{`<p class="i" style="display:block">x</p>`, `.i{display:none ! important}`},
		{`<p style="font: bold 0 serif">x</p>`, ""},
		{`<p style="font-size:0mm">x</p>`, ""},
		{`<p style="font-size:calc(0px)">x</p>`, ""},
		{`<p style="font-size:clamp(0px,0vw,0px)">x</p>`, ""},
		{`<p style="font-size:+0px">x</p>`, ""},
		{`<p style="font-size:0e0px">x</p>`, ""},
		{`<p style="font-size:0.5px">x</p>`, ""},
		{`<div style="font-size:0"><p style="font-size:2em">x</p></div>`, ""},
		{`<p class="a">x</p>`, `@media screen{.a{display:none}}`},
		{`<p class="a">x</p>`, `.a{display:block}.a{display:none}`},
		{`<p class="a" style="display:block">x</p>`, `.a{display:none!important}`},
		{`<p class="a">x</p>`, `@media screen and (min-width:1px){.a{display:none}}`},
		{`<p class="a">x</p>`, `@media only screen and (min-width: 40em) and (max-width:1200px){.a{display:none}}`},
		{`<p class="a">x</p>`, `@media (min-device-width:601px){.a{display:none}}`},
		{`<p class="a">x</p>`, `@media (width >= 1px){.a{display:none}}`},
		{`<p class="a">x</p>`, `@media not print{.a{display:none}}`},
		{`<p class="a">x</p>`, `@media {.a{display:none}}`},
		{`<p class="a">x</p>`, `@media (min-width:0){.a{font-size:0}}`},
		{`<p class="r">x</p>`, `.r{display:none}@media (width:1024px){.r{display:block}}`},
		{`<p class="r">x</p>`, `.r{display:none}@media screen{.r{display:block!important}}`},
		{`<p class="d">x</p>`, `.d{opacity:0}@media (min-width:600px){.d{opacity:1}}`},
		{`<p style="opacity:0">x</p>`, ""},
		{`<p class="r">x</p>`, `.r{display:none}@media (min-width:99999px){.r{display:block}}`},
		{`<div style="opacity:5%"><p style="opacity:1">x</p></div>`, ""},
		{`<p class="a">x</p>`, `.a{opacity:.05}`},
		// A browser's own style sheet hides rp; the sanitiser lets it through.
		{`<p>Hello<ruby><rp>x</rp></ruby></p>`, ""},
		{`<rp>x</rp>`, ""},
	} {
		if got, _, _ := VisibleText(c.html, c.css); strings.Contains(got, "x") {
			t.Errorf("%s with %q: kept %q", c.html, c.css, got)
		}
	}
}

func TestVisibleTextKeeps(t *testing.T) {
	for _, c := range []struct{ html, css string }{
		{`<p class="c">x</p>`, `@media print{.c{display:none}}`},
		{`<p style="font-size:-5px">x</p>`, ""},
		{`<p class="d">x</p>`, `@media print{@media screen{.d{display:none}}}`},
		{`<p class="d">x</p>`, `@media screen{.d{display:block}}`},
		{`<p style="opacity:0.5">x</p>`, ""},
		{`<p class="a">x</p>`, `.a{display:none}.a{display:block}`},
		{`<p class="b" style="display:block">x</p>`, `.b{display:none}`},
		{`<p style="display:none;display:block">x</p>`, ""},
		{`<div style="visibility:hidden"><p style="visibility:visible">x</p></div>`, ""},
		{`<div style="font-size:0"><p style="font-size:14px">x</p></div>`, ""},
		{`<p id="i">x</p>`, `p{display:none}#i{display:block}`},
		{`<p style="font:12px/1.5 Arial">x</p>`, ""},
		{`<p style="font: 700 14px serif">x</p>`, ""},
	} {
		if got, _, _ := VisibleText(c.html, c.css); !strings.Contains(got, "x") {
			t.Errorf("%s with %q: dropped, got %q", c.html, c.css, got)
		}
	}
}

// A style sheet built to make reading slow: many rules for one class and many elements
// carrying it, or one element carrying many classes. Matching each rule against each element
// would take minutes; the index keeps it linear.
func TestVisibleTextLargeStyleSheet(t *testing.T) {
	const n = 150000
	css := strings.Repeat(".a{display:block}", n) + ".a{display:none}"
	html := strings.Repeat(`<p class="a">x`, maxElements-10) + "<p>kept</p>"
	var classes strings.Builder
	for i := range n {
		fmt.Fprintf(&classes, "c%d ", i)
	}
	html += `<p class="` + classes.String() + `a">gone</p>`
	start := time.Now()
	got, _, _ := VisibleText(html, css)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if strings.TrimSpace(got) != "kept" {
		t.Fatalf("got %q, want only the unstyled paragraph", got)
	}
}

// A long value in a rule or a style attribute is read once, not once per element it styles:
// 40,000 numbers in a font size over 4,000 paragraphs took a minute when it was.
func TestVisibleTextLongValue(t *testing.T) {
	value := strings.Repeat("1 ", 40_000)
	for name, doc := range map[string][2]string{
		"rule":      {strings.Repeat("<p>x", 4000), "p{font-size:" + value + "}"},
		"attribute": {strings.Repeat(`<p style="font-size:`+value[:2000]+`">x`, 4000), ""},
	} {
		start := time.Now()
		got, _, _ := VisibleText(doc[0], doc[1])
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
		if !strings.Contains(got, "x") {
			t.Errorf("%s: text lost", name)
		}
	}
}

// A long selector list over a long declaration block, and @media nested deep: shapes the
// style sheet filter keeps, each about 2 MB. Both still hide the paragraph.
func TestVisibleTextCraftedStyleSheet(t *testing.T) {
	const n = 150000
	for name, css := range map[string]string{
		"selectors times declarations": strings.Repeat("p,", n) + "p{" + strings.Repeat("color:red;", n) + "display:none}",
		"nested @media":                strings.Repeat("@media screen{", n) + "p{display:none}" + strings.Repeat("}", n),
		"quoted brace":                 `.a{font-family:"}"} p{display:none}`,
		"media list":                   "@media print,\n  screen{p{display:none}}",
	} {
		start := time.Now()
		got, _, _ := VisibleText("<p>text</p>", css)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
		if strings.TrimSpace(got) != "" {
			t.Errorf("%s: got %q, want the paragraph hidden", name, got)
		}
	}
}
