package compose

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	nethtml "golang.org/x/net/html"
)

// parsedFormatting counts the formatting elements the parser built: those of the source and
// its copies.
func parsedFormatting(doc string) int {
	root, err := nethtml.Parse(strings.NewReader(doc))
	if err != nil {
		return -1
	}
	n := 0
	var walk func(*nethtml.Node)
	walk = func(x *nethtml.Node) {
		if x.Type == nethtml.ElementNode && x.Namespace == "" && formatting[x.Data] {
			n++
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return n
}

// pieces are what the generated documents are made of: formatting elements open and closed,
// with a few attributes so the parser's three-alike rule both applies and does not; blocks
// that close them; and the fences, raw text and foreign content where the parser and budget
// could read the same bytes differently.
var pieces = []string{
	"<b>", "</b>", "<i>", "</i>", "<font color=1>", "<font color=2>", "<font color=%d>", "</font>",
	"<a href=1>", "<a href=%d>", "</a>", "<nobr>", "</nobr>", "<strong class=x>", "</strong>", "<b/>",
	"<p>", "</p>", "<div>", "</div>", "<h1>", "</h1>", "<ul><li>", "<li>", "</ul>", "<br>", "</br>",
	"<blockquote>", "</blockquote>", "<span>", "</span>", "<img>", "<hr>", "<pre>", "</pre>",
	"<table>", "</table>", "<tr>", "</tr>", "<td>", "</td>", "<th>", "<caption>", "</caption>",
	"<object>", "</object>", "<marquee>", "</marquee>", "<template>", "</template>",
	"<svg>", "</svg>", "<math>", "</math>", "<![CDATA[", "]]>", "<style>", "</style>",
	"<textarea>", "</textarea>", "<title>", "</title>", "<plaintext>", "<select>", "</select>",
	"<button>", "</button>", "<form>", "</form>", "<!--", "-->", "x", "x", "x", " ", "\n",
	"<xmp>", "</xmp>", "<noscript>", "</noscript>", "<iframe>", "</iframe>", "<desc>", "<foreignObject>",
	"<mi>", "<mtext>", "<annotation-xml encoding=text/html>", "<a title='</style>'>", "<!--</style>-->",
}

func generate(r *rand.Rand, n int) string {
	var b strings.Builder
	for range n {
		p := pieces[r.IntN(len(pieces))]
		if strings.Contains(p, "%d") {
			p = fmt.Sprintf(p, r.IntN(1000))
		}
		b.WriteString(p)
	}
	return b.String()
}

// budget never counts fewer formatting elements, with their copies, than the parser builds:
// what makes its bound on copies a bound. Checked over generated documents and the shapes
// that make the parser copy most.
func TestBudgetOverCounts(t *testing.T) {
	check := func(doc string) {
		t.Helper()
		eachReading(doc, func(out string, cut bool, tl tally) {
			real := parsedFormatting(out)
			if !cut && real > tl.formatting+tl.copies {
				t.Fatalf("budget counted %d formatting elements and %d copies, the parser built %d:\n%q",
					tl.formatting, tl.copies, real, doc)
			}
		})
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 30_000 {
		check(generate(r, 1+r.IntN(200)))
	}
	// Formatting elements opened, then anything, then end tags that may or may not close
	// them, then paragraphs that each receive a copy of whatever is still open: "<p>x" is
	// charged once per paragraph, as the parser copies once, so a list that counts too few
	// shows.
	// Where the end tags fall: inside a fence, which the parser may not let them reach past,
	// and out of it again.
	fenced := [][2]string{
		{"", ""}, {"<table><td>", "</td></table>"}, {"<table><tr><th>", "</table>"}, {"<table><caption>", "</caption></table>"},
		{"<object>", "</object>"}, {"<object><table>", "</table></object>"}, {"<marquee>", "</marquee>"},
		{"<applet>", "</applet>"}, {"<template>", "</template>"}, {"<svg>", "</svg>"}, {"<math>", "</math>"},
		{"<svg><title>", "</title></svg>"}, {"<table><td><svg>", "</svg></td></table>"}, {"<svg><font><font><font>", "</svg>"},
	}
	opens := []string{"<b>", "<i>", "<a href=%d>", "<font color=%d>", "<font color=%d>", "<em class=%d>", "<nobr>", "<s>"}
	closes := []string{"</b>", "</i>", "</a>", "</font>", "</font>", "</em>", "</nobr>", "</s>"}
	for range 10_000 {
		var b strings.Builder
		b.WriteString(generate(r, r.IntN(20)))
		for range r.IntN(60) {
			b.WriteString(fmt.Sprintf(opens[r.IntN(len(opens))], r.IntN(1000)))
		}
		b.WriteString(generate(r, r.IntN(30)))
		fence := fenced[r.IntN(len(fenced))]
		b.WriteString(fence[0])
		for range r.IntN(60) {
			b.WriteString(closes[r.IntN(len(closes))])
		}
		b.WriteString(fence[1])
		b.WriteString(strings.Repeat("<p>x", 20+r.IntN(100)))
		check(b.String())
	}
	var b strings.Builder
	b.WriteString("<p>")
	for i := range 300 {
		fmt.Fprintf(&b, "<font color=%d>", i)
	}
	b.WriteString("</p>")
	b.WriteString(strings.Repeat("<p>x</p>", 500))
	check(b.String())
	check(strings.Repeat("<a href=1><div>x", 300) + strings.Repeat("</a>", 300))
	check(strings.Repeat("<b><p>x", 300) + strings.Repeat("</b>x", 300))
	// Found by the generator: </br>, which the parser reads as <br>, and a button that closes
	// an open button and copies what it closed back in the same tag.
	check(strings.Repeat("<blockquote><strong class=x></blockquote></br>", 50))
	check("<button><blockquote><font color=1><button>")
}

// eachReading calls f with each of budget's readings of doc, as parseBudgeted makes them.
func eachReading(doc string, f func(out string, cut bool, t tally)) {
	var foreign map[int]bool
	for range maxReadings {
		out, cut, tl, marks := scan(doc, foreign, "test-")
		f(out, cut, tl)
		root, err := nethtml.Parse(strings.NewReader(out))
		if err != nil {
			return
		}
		var right bool
		if foreign, right = answers(marks, settle(root, "test-", len(marks))); right {
			return
		}
	}
}

// fonts is the shape that made the parser copy most: n formatting elements left open, each
// different, then paragraphs, each of which receives a copy of all n.
func fonts(n, paras int) string {
	var b strings.Builder
	b.WriteString("<p>")
	for i := range n {
		fmt.Fprintf(&b, "<font color=%d>", i)
	}
	b.WriteString("</p>")
	b.WriteString(strings.Repeat("<p>x</p>", paras))
	return b.String()
}

// allocated is the memory f allocates, in bytes.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// 400 open fonts before 20,000 paragraphs, 170 KB, would be 8 million copies, gigabytes; the
// budget stops the parse where the copies pass it, and says so.
func TestBudgetFormattingCopies(t *testing.T) {
	doc := fonts(400, 20_000)
	var text string
	var cut bool
	mem := allocated(func() { text, cut = VisibleText(doc, "") })
	if !cut || !strings.Contains(text, "x") {
		t.Errorf("visible text: cut %v, %d bytes", cut, len(text))
	}
	if mem > 150<<20 {
		t.Errorf("visible text allocated %d MB", mem>>20)
	}
	mem = allocated(func() { text = HTMLToText(doc) })
	if !strings.HasSuffix(text, "\n\n"+TooComplex) {
		t.Errorf("HTMLToText not marked: …%q", text[max(0, len(text)-80):])
	}
	if mem > 150<<20 {
		t.Errorf("HTMLToText allocated %d MB", mem>>20)
	}
}

// Each budget, passed alone, cuts the document before the tag that passes it.
func TestBudgetCuts(t *testing.T) {
	for name, doc := range map[string]string{
		"elements":   strings.Repeat("<i></i>", maxElements+1),
		"attributes": strings.Repeat("<p a0 a1 a2 a3 a4 a5 a6 a7 a8 a9>", maxAttributes/10+1),
		"style":      "<style>" + strings.Repeat("p{}", maxStyleBytes/3+1) + "</style><p>after",
		"inline":     strings.Repeat(`<p style="`+strings.Repeat("x", 1000)+`">`, maxStyleBytes/1000+1),
		"copies":     fonts(400, 2000),
	} {
		out, cut, _ := budget(doc)
		if !cut || len(out) >= len(doc) || out == "" {
			t.Errorf("%s: kept %d of %d bytes, cut %v", name, len(out), len(doc), cut)
			continue
		}
		if _, again, _ := budget(out); again {
			t.Errorf("%s: what was kept passes the budget too", name)
		}
	}
}

// newsletter is a large newsletter as builders write them: nested tables, a style sheet, every
// element styled inline, Outlook's conditional comments, and the sloppiness of old templates
// (a font left open in each cell, a link around a whole table). stories sets its size: 200 make
// about 510 KB.
func newsletter(stories int) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html><head><meta charset="utf-8"><style>`)
	for i := range 400 {
		fmt.Fprintf(&b, ".c%d{font-family:Helvetica,Arial,sans-serif;font-size:14px;line-height:20px;color:#333333;padding:0 10px}\n", i)
	}
	b.WriteString(`@media screen and (max-width:600px){.c1{display:none!important}}</style></head><body style="margin:0;padding:0">`)
	b.WriteString(`<!--[if mso]><table role="presentation" width="600"><tr><td><![endif]-->`)
	b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background:#f4f4f4"><tr><td align="center">`)
	b.WriteString(`<font face="Arial, sans-serif" size="2">`)
	for i := range stories {
		fmt.Fprintf(&b, `<table role="presentation" width="600" cellpadding="0" cellspacing="0" border="0" class="c%d" style="background:#ffffff;margin:0 auto;border-collapse:collapse">`, i%400)
		fmt.Fprintf(&b, `<tr><td style="padding:20px 30px 0 30px"><a href="https://news.example.test/s/%d?utm_source=n&amp;utm_medium=email" style="text-decoration:none">`+
			`<img src="https://img.example.test/%d.jpg" width="540" height="300" alt="Story %d" style="display:block;width:100%%;max-width:540px;height:auto;border:0"></a></td></tr>`, i, i, i)
		fmt.Fprintf(&b, `<tr><td style="padding:10px 30px;font-family:Helvetica,Arial,sans-serif"><h2 style="margin:0 0 10px 0;font-size:22px;line-height:28px;color:#111111">`+
			`<a href="https://news.example.test/s/%d" style="color:#111111;text-decoration:none">Headline number %d about something</a></h2>`, i, i)
		fmt.Fprintf(&b, `<p style="margin:0 0 12px 0;font-size:15px;line-height:22px;color:#444444">A paragraph of the story, with <b>bold</b>, <em>emphasis</em>, `+
			`<strong style="color:#c00">strong words</strong> and <a href="https://news.example.test/r/%d" style="color:#1a73e8">a link</a>. `+strings.Repeat("More words of the story follow here. ", 12)+`</p>`, i)
		b.WriteString(`<font color="#888888" size="1">Posted today</td></tr>`)
		fmt.Fprintf(&b, `<tr><td style="padding:0 30px 20px 30px"><a href="https://news.example.test/b/%d"><table role="presentation" cellpadding="0" cellspacing="0"><tr>`+
			`<td style="background:#1a73e8;border-radius:4px;padding:10px 18px"><span style="color:#ffffff;font-weight:bold">Read more</span></td></tr></table></a></td></tr></table>`, i)
		b.WriteString("\n")
	}
	b.WriteString(`</font></td></tr></table><!--[if mso]></td></tr></table><![endif]-->`)
	b.WriteString(`<p style="font-size:11px;color:#999"><a href="https://news.example.test/unsubscribe">Unsubscribe</a> | <a href="https://news.example.test/prefs">Preferences</a></p></body></html>`)
	return b.String()
}

// Ordinary mail stays well inside every budget: the repository's HTML fixtures, hostile and
// plain, and a newsletter of the largest size the MCP server reads, at half of each budget.
func TestBudgetLeavesMailAlone(t *testing.T) {
	docs := map[string]string{"newsletter": newsletter(200)}
	files, _ := filepath.Glob("../../testdata/hostile/*.eml")
	seeds, _ := filepath.Glob("../../deploy/ci/seed/*/*.eml")
	more, _ := filepath.Glob("../../deploy/ci/seed/*/*/*.eml")
	for _, f := range slices.Concat(files, seeds, more) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		o, err := Parse(raw, "INBOX", 1)
		if err != nil || o.HTML == "" {
			continue
		}
		docs[filepath.Base(f)] = o.HTML
	}
	if len(docs) < 10 {
		t.Fatalf("only %d documents", len(docs))
	}
	for name, doc := range docs {
		_, cut, tl := budget(doc)
		if cut || tl.elements > maxElements/2 || tl.attrs > maxAttributes/2 || tl.style > maxStyleBytes/2 ||
			tl.copies > maxCopies/2 || tl.work > maxListWork/2 {
			t.Errorf("%s (%d bytes): cut %v, %+v", name, len(doc), cut, tl)
		}
		if name == "newsletter" {
			t.Logf("newsletter, %d bytes: %+v", len(doc), tl)
		}
	}
}

// FuzzBudget looks for a document whose formatting elements and copies budget counts too few
// of, or that makes converting it panic.
func FuzzBudget(f *testing.F) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 50 {
		f.Add(generate(r, 1+r.IntN(60)))
	}
	f.Add(fonts(20, 20))
	f.Fuzz(func(t *testing.T, doc string) {
		if len(doc) > 64<<10 {
			return
		}
		eachReading(doc, func(out string, cut bool, tl tally) {
			if real := parsedFormatting(out); !cut && real > tl.formatting+tl.copies {
				t.Fatalf("budget counted %d formatting elements and %d copies, the parser built %d", tl.formatting, tl.copies, real)
			}
		})
		HTMLToText(doc)
		VisibleText(doc, "p{display:none}")
	})
}

// The text of every hostile fixture is what it was before the budget: budget's copy of a
// document reads as the document does, raw text and CDATA sections included. The expected
// texts were written by origin/main's HTMLToText.
func TestBudgetKeepsHostileText(t *testing.T) {
	files, _ := filepath.Glob("../../testdata/hostile/*.eml")
	if len(files) < 20 {
		t.Fatalf("only %d fixtures", len(files))
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join("testdata/hostile-text", filepath.Base(f)+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		o, err := Parse(raw, "INBOX", 1)
		if err != nil {
			t.Fatal(err)
		}
		if o.Text != string(want) {
			t.Errorf("%s:\n got %q\nwant %q", filepath.Base(f), o.Text, want)
		}
	}
}

// openThenBlocks is one element left open carrying open's attributes, then n paragraphs: the
// parser copies the element into each, attributes and all.
func openThenBlocks(open string, n int) string {
	return "<p>" + open + "x" + strings.Repeat("<p>y", n)
}

// A copy is charged for what it carries, so one open element with a large attribute cannot be
// copied into thousands of blocks; what is read is bounded by the input, and marked when cut.
func TestBudgetCopyCost(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	many := numberedAttrs("a%d", 20_000)
	names := numberedAttrs(strings.Repeat("n", 200)+"%d", 600)
	for name, doc := range map[string]string{
		"style":      openThenBlocks(`<b style="color:red;`+long+`">`, 2000),
		"class":      openThenBlocks(`<b class="`+strings.Repeat("c ", 50<<10)+`">`, 2000),
		"href":       openThenBlocks(`<a href="https://x.test/`+long+`">`, 2000),
		"attributes": openThenBlocks("<b "+many+">", 2000),
		"long names": openThenBlocks("<b "+names+">", 2000),
	} {
		var text, plain string
		var cut bool
		mem := allocated(func() { text, cut = VisibleText(doc, ".c{display:none}") })
		mem2 := allocated(func() { plain = HTMLToText(doc) })
		t.Logf("%s, %d KB: visible %d KB cut %v, %d MB; text %d KB, %d MB", name, len(doc)>>10, len(text)>>10, cut, mem>>20, len(plain)>>10, mem2>>20)
		if mem > 64<<20 || mem2 > 64<<20 {
			t.Errorf("%s: allocated %d and %d MB for %d KB", name, mem>>20, mem2>>20, len(doc)>>10)
		}
		if len(text) > 10*len(doc) || len(plain) > 10*len(doc) {
			t.Errorf("%s: %d and %d bytes of text from %d", name, len(text), len(plain), len(doc))
		}
	}
}

// numberedAttrs is n attributes named by format.
func numberedAttrs(format string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, format+" ", i)
	}
	return b.String()
}

// Text is cut at a bound tied to the document's size, and the cut is marked.
func TestTextOutputCap(t *testing.T) {
	// 20,000 links each showing a long address in its text, all distinct, are text as long as
	// the document; nested in an open link that every block copies, the copies' addresses
	// are not.
	doc := `<p><a href="https://x.test/` + strings.Repeat("y", 10<<10) + `">x` + strings.Repeat("<p>z", 150)
	text, cut := VisibleText(doc, "")
	if len(text) > 9*len(doc)+(64<<10) {
		t.Errorf("%d bytes of text from %d", len(text), len(doc))
	}
	t.Logf("%d bytes from %d, cut %v", len(text), len(doc), cut)
}

// Within the budgets, the tree read through budget's copy gives the text the document's own
// tree gives, wherever the parser reads raw text or CDATA; and budget counts what the parser
// reads as markup in SVG and MathML, which the tokenizer alone reads as raw text.
func TestBudgetReadsLikeParser(t *testing.T) {
	raws := []string{
		"<style>", "</style>", "<title>", "</title>", "<textarea>", "</textarea>", "<xmp>", "</xmp>",
		"<noscript>", "</noscript>", "<iframe>", "</iframe>", "<noembed>", "</noembed>", "<noframes>",
		"</noframes>", "<script>", "</script>", "<![CDATA[", "]]>", "<svg>", "</svg>", "<math>", "</math>",
		"<mtext>", "<mi>", "<mglyph>", "<foreignObject>", "</foreignObject>", "<desc>", "<annotation-xml encoding=text/html>",
		"<table>", "<td>", "<select>", "<p>", "<b>", "&amp;", "&lt;", "<", "&", "x", " ", "<!--", "-->",
	}
	r := rand.New(rand.NewPCG(5, 6))
	const docs = 20_000
	unsettled := 0
	for range docs {
		var b strings.Builder
		for range 1 + r.IntN(40) {
			b.WriteString(raws[r.IntN(len(raws))])
		}
		doc := b.String()
		root, err := nethtml.Parse(strings.NewReader(doc))
		if err != nil {
			continue
		}
		want, _ := treeToText(root, textLimit(doc))
		read, _, settled, _ := readBudgeted(doc)
		if !settled {
			unsettled++
			continue
		}
		if got, _ := treeToText(read, textLimit(doc)); got != want {
			t.Fatalf("%q:\n got %q\nwant %q", doc, got, want)
		}
	}
	// What is left unsettled nests raw text in SVG or MathML many times over.
	if unsettled > docs/100 {
		t.Errorf("%d of %d documents unsettled", unsettled, docs)
	}
	t.Logf("%d of %d documents unsettled", unsettled, docs)
	for name, doc := range map[string]string{
		"svg style": "<svg><style>" + fonts(400, 20_000),
		"svg title": "<svg><title>" + fonts(400, 20_000),
		"math":      "<math><mi><svg><style>" + fonts(400, 20_000),
		"forged":    `<style data-postbox-budget="0">x</style><!--0--><svg><style data-postbox-budget="1">` + fonts(400, 20_000),
	} {
		var text string
		mem := allocated(func() { text = HTMLToText(doc) })
		if !strings.HasSuffix(text, TooComplex) || mem > 150<<20 {
			t.Errorf("%s: %d MB, …%q", name, mem>>20, text[max(0, len(text)-60):])
		}
	}
}
