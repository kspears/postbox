package compose

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"
	nethtml "golang.org/x/net/html"
)

// bodies is the first plain text and the first HTML part of a message, empty when it is broken.
func bodies(raw []byte) (text, html string) {
	e, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return "", ""
	}
	e.Walk(func(_ []int, p *message.Entity, err error) error {
		mediaType, _, _ := p.Header.ContentType()
		if err != nil && !message.IsUnknownCharset(err) || !strings.HasPrefix(mediaType, "text/") {
			return err
		}
		b, _ := io.ReadAll(p.Body)
		switch s := strings.ReplaceAll(string(b), "\r\n", "\n"); {
		case mediaType == "text/plain" && text == "":
			text = s
		case mediaType == "text/html" && html == "":
			html = s
		}
		return nil
	})
	return text, html
}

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

// implied holds the elements the parser adds where none was written: the document's frame, and
// a table's sections and rows.
var implied = map[string]bool{"html": true, "head": true, "body": true, "tbody": true, "tr": true, "colgroup": true}

// overCounts reports whether the tree the parser builds from budget's copy of doc holds more
// elements and attributes than budget counted, copies included, not counting those it implies
// itself, and what each side holds.
func overCounts(doc string) (over bool, built, counted int) {
	out, cut, tl := budget(doc)
	root, err := nethtml.Parse(strings.NewReader(out))
	if err != nil || cut {
		return false, 0, 0
	}
	var walk func(*nethtml.Node)
	walk = func(x *nethtml.Node) {
		if x.Type == nethtml.ElementNode && !implied[x.Data] {
			built += 1 + len(x.Attr)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	counted = tl.elements + tl.attrs + tl.copies
	return built > counted, built, counted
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
	"<script>", "</script>", "<!--<script>", "<a title='<!--<script '>", "<b title='</script>'>", "-->",
	"<g>", "</g>", "<title>", "<desc>", "</desc>", "<mglyph>", "<malignmark>", "<image>", "<frameset>",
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
		out, cut, tl := budget(doc)
		if real := parsedFormatting(out); !cut && real > tl.formatting+tl.copies {
			t.Fatalf("budget counted %d formatting elements and %d copies, the parser built %d:\n%q",
				tl.formatting, tl.copies, real, doc)
		}
		if over, built, counted := overCounts(doc); over {
			t.Fatalf("the parser built %d elements and attributes, budget counted %d:\n%q", built, counted, doc)
		}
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
	mem := allocated(func() { text, cut, _ = VisibleText(doc, "") })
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
		if _, html := bodies(raw); html != "" {
			docs[filepath.Base(f)] = html
		}
	}
	if len(docs) < 10 {
		t.Fatalf("only %d documents", len(docs))
	}
	for name, doc := range docs {
		_, cut, tl := budget(doc)
		if cut || tl.elements > maxElements/2 || tl.attrs > maxAttributes/2 || tl.style > maxStyleBytes/2 ||
			tl.copies > maxCopies/2 || tl.work > maxListWork/2 || tl.stack > maxStackWork/2 {
			t.Errorf("%s (%d bytes): cut %v, %+v", name, len(doc), cut, tl)
		}
		if name == "newsletter" {
			t.Logf("newsletter, %d bytes: %+v", len(doc), tl)
		}
	}
}

// desyncs are documents where the parser might read raw text, a comment or CDATA differently
// from budget, and so read tags budget did not count: script escape states in attributes and
// comments, raw-text names in SVG and MathML and their HTML islands, CDATA, void elements in
// SVG. The first was a working bypass of budget's earlier guesses.
var desyncs = []string{
	`<svg><g></svg><script><a title="<!--<script "></script><b title="</script><i>x</i><i>y</i>">`,
	`<script><!--<script></script><i>x</i></script><i>y</i>`,
	`<script><!--<script>--></script><i>x</i>`,
	`<script><a title="<!--"></script><i>x</i>`,
	`<!--<script>--><i>x</i></script>`,
	`<svg><script><!--<script></script><i>x</i></script></svg>`,
	`<svg><style><i>x</i></style></svg><style><i>y</i></style>`,
	`<svg><title><style><i>x</i></style></title></svg>`,
	`<svg><desc><style><i>x</i></style></desc><style><i>y</i></style></svg>`,
	`<svg><foreignObject><script><i>x</i></script></foreignObject><script><i>y</i></script></svg>`,
	`<math><annotation-xml encoding="text/html"><style><i>x</i></style></annotation-xml></math>`,
	`<math><mi><xmp><i>x</i></xmp></mi><mtext><noscript><i>y</i></noscript></mtext></math>`,
	`<svg><![CDATA[<i>x</i>]]><i>y</i></svg>`,
	`<math><![CDATA[</math><i>x</i>]]></math>`,
	`<![CDATA[<i>x</i>]]>`,
	`<svg><img><style><i>x</i></style><br><title><i>y</i></title></svg>`,
	`<svg><g/><p><style><i>x</i></style></svg>`,
	`<noscript><i>x</i></noscript><iframe><i>y</i></iframe><noembed><i>z</i></noembed>`,
	`<plaintext><i>x</i></plaintext><i>y</i>`,
	`<xmp></xmp ><i>x</i></xmp>`,
	`<title><!--</title><i>x</i>--></title>`,
	`<textarea><![CDATA[</textarea><i>x</i>]]></textarea>`,
	`<style/><i>x</i></style>`,
	`<frameset><noframes><i>x</i></noframes></frameset>`,
}

// FuzzBudget looks for a document whose formatting elements and copies budget counts too few
// of, or that makes converting it panic.
func FuzzBudget(f *testing.F) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 50 {
		f.Add(generate(r, 1+r.IntN(60)))
	}
	f.Add(fonts(20, 20))
	for _, seed := range desyncs {
		f.Add(seed)
	}
	for _, wrap := range []string{"table", "select", "td", "object"} {
		f.Add(outOfScope(wrap, 20))
	}
	f.Add(merged("html", 20, 20))
	f.Add(merged("body", 20, 20))
	f.Fuzz(func(t *testing.T, doc string) {
		if len(doc) > 64<<10 {
			return
		}
		out, cut, tl := budget(doc)
		if real := parsedFormatting(out); !cut && real > tl.formatting+tl.copies {
			t.Fatalf("budget counted %d formatting elements and %d copies, the parser built %d", tl.formatting, tl.copies, real)
		}
		if over, built, counted := overCounts(doc); over {
			t.Fatalf("the parser built %d elements and attributes, budget counted %d", built, counted)
		}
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
		got, html := bodies(raw)
		if got == "" {
			got = HTMLToText(html)
		}
		if got != string(want) {
			t.Errorf("%s:\n got %q\nwant %q", filepath.Base(f), got, want)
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
		mem := allocated(func() { text, cut, _ = VisibleText(doc, ".c{display:none}") })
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
	text, cut, _ := VisibleText(doc, "")
	if len(text) > 9*len(doc)+(64<<10) {
		t.Errorf("%d bytes of text from %d", len(text), len(doc))
	}
	t.Logf("%d bytes from %d, cut %v", len(text), len(doc), cut)
}

// Within the budgets and outside SVG and MathML, the tree read through budget's copy gives the
// text the document's own tree gives, raw text included; and nothing in the desync documents,
// nor a bomb hidden in raw text in SVG or MathML, makes the parser build more than budget
// counted.
func TestBudgetReadsLikeParser(t *testing.T) {
	raws := []string{
		"<style>", "</style>", "<title>", "</title>", "<textarea>", "</textarea>", "<xmp>", "</xmp>",
		"<noscript>", "</noscript>", "<iframe>", "</iframe>", "<noembed>", "</noembed>", "<noframes>",
		"</noframes>", "<script>", "</script>", "<![CDATA[", "]]>", "<table>", "<td>", "<select>", "<p>",
		"<b>", "&amp;", "&lt;", "<", "&", "x", " ", "<!--", "-->", "<!--<script>", "<plaintext>",
	}
	r := rand.New(rand.NewPCG(5, 6))
	for range 20_000 {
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
		read, _, _ := parseBudgeted(doc)
		if got, _ := treeToText(read, textLimit(doc)); got != want {
			t.Fatalf("%q:\n got %q\nwant %q", doc, got, want)
		}
	}
	for _, doc := range desyncs {
		if over, built, counted := overCounts(doc); over {
			t.Errorf("%q: the parser built %d, budget counted %d", doc, built, counted)
		}
	}
	smuggled := `<svg><g></svg><script><a title="<!--<script "></script><b title="</script>` + fonts(400, 12_000) + `">`
	for name, doc := range map[string]string{
		"svg style": "<svg><style>" + fonts(400, 20_000),
		"svg title": "<svg><title>" + fonts(400, 20_000),
		"math":      "<math><mi><svg><style>" + fonts(400, 20_000),
		"smuggled":  smuggled,
	} {
		// In SVG or MathML the raw text is text to the parser too; the smuggled tags are tags
		// to both, and cut.
		var text string
		mem := allocated(func() { text = HTMLToText(doc) })
		if name == "smuggled" && !strings.HasSuffix(text, TooComplex) || mem > 150<<20 {
			t.Errorf("%s: %d MB, …%q", name, mem>>20, text[max(0, len(text)-60):])
		}
	}
}

// Each end tag makes the parser search its stack of open elements, and </p> and </br> make an
// element: under 500 open elements, 512 KiB of them is cut well within a second, and the tree
// holds no more elements than the budget's.
func TestBudgetStackWork(t *testing.T) {
	for _, end := range []string{"</p>", "</p >", "</br>", "</h1>", "</li>", "</dd>", "</ul>", "</x>"} {
		doc := strings.Repeat("<div>", 500) + strings.Repeat(end, (512<<10-2500)/len(end))
		start := time.Now()
		root, cut, err := parseBudgeted(doc)
		if err != nil {
			t.Fatal(err)
		}
		HTMLToText(doc)
		d := time.Since(start)
		n := 0
		var walk func(*nethtml.Node)
		walk = func(x *nethtml.Node) {
			if x.Type == nethtml.ElementNode {
				n++
			}
			for c := x.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
		walk(root)
		t.Logf("%s: %v, cut %v, %d elements", end, d, cut, n)
		if n > maxElements+3 || d > slow*3*time.Second {
			t.Errorf("%s: %d elements in %v", end, n, d)
		}
		if over, built, counted := overCounts(doc); over {
			t.Errorf("%s: built %d, counted %d", end, built, counted)
		}
	}
}

// outOfScope opens 400 distinct fonts, ends them inside wrap, where the parser ignores an end
// tag whose element is out of scope and so keeps them active, then opens n paragraphs, into
// each of which the parser copies them.
func outOfScope(wrap string, n int) string {
	var b strings.Builder
	b.WriteString("<p>")
	for i := range 400 {
		fmt.Fprintf(&b, "<font color='#%06x'>", i)
	}
	b.WriteString("<" + wrap + ">" + strings.Repeat("</font>", 400) + "</" + wrap + ">")
	b.WriteString(strings.Repeat("<p>x", n))
	return b.String()
}

// Shapes found to make the parser costly in ways the budget's count missed are cut.
func TestBudgetFoundShapes(t *testing.T) {
	for name, doc := range map[string]string{
		"fonts ended in a table":      outOfScope("table", 8000),
		"fonts ended in a select":     outOfScope("select", 8000),
		"attributes merged into html": merged("html", 140_000, 2000),
		"attributes merged into body": merged("body", 140_000, 2000),
	} {
		var text string
		mem := allocated(func() { text = HTMLToText(doc) })
		if !strings.HasSuffix(text, TooComplex) || mem > 150<<20 {
			t.Errorf("%s: %d MB, …%q", name, mem>>20, text[max(0, len(text)-60):])
		}
	}
}

// merged gives one tag n attributes, then repeats it m times with one: the parser merges each
// repeat's attributes into the html or body element, looking through those it has each time.
func merged(tag string, n, m int) string {
	var b strings.Builder
	b.WriteString("<" + tag)
	for i := range n {
		fmt.Fprintf(&b, " a%d", i)
	}
	b.WriteString(">" + strings.Repeat("<"+tag+" a0>", m) + "hello")
	return b.String()
}
