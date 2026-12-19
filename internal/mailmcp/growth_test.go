package mailmcp

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// repeatTo repeats unit to about size bytes.
func repeatTo(unit string, size int) string {
	return strings.Repeat(unit, max(1, size/len(unit)))
}

// pair is n of a, then n of b, about size bytes in all.
func pair(a, b string, size int) string {
	n := max(1, size/(len(a)+len(b)))
	return strings.Repeat(a, n) + strings.Repeat(b, n)
}

// nest is n of open, mid, then n of close, about size bytes in all.
func nest(open, mid, close string, size int) string {
	n := max(1, (size-len(mid))/(len(open)+len(close)))
	return strings.Repeat(open, n) + mid + strings.Repeat(close, n)
}

func numbered(format string, size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, format, i)
	}
	return b.String()
}

// outOfScope is 400 distinct fonts ended inside wrap, then paragraphs to size bytes.
func outOfScope(wrap string, size int) string {
	head := "<p>" + numbered("<font color=%d>", 400*len("<font color=000>")) + "<" + wrap + ">" +
		strings.Repeat("</font>", 400) + "</" + wrap + ">"
	return head + repeatTo("<p>x", size-len(head))
}

// deepThen is 500 nested elements, then end tags to size bytes.
func deepThen(end string, size int) string {
	return strings.Repeat("<div>", 500) + repeatTo(end, size-2500)
}

// readPathShapes are bodies built from one construct, or one construct followed by another,
// flat and nested: tags, attributes, CSS selectors, declarations and at-rules, entities, links,
// quotes, and the plain-text patterns redact and stripQuoted look for. Each takes a size in
// bytes. html says whether the body is HTML.
var readPathShapes = map[string]struct {
	html bool
	make func(int) string
}{
	"div nested":             {true, func(n int) string { return nest("<div>", "x", "</div>", n) }},
	"div flat":               {true, func(n int) string { return repeatTo("<div>x</div>", n) }},
	"p unclosed":             {true, func(n int) string { return repeatTo("<p>x", n) }},
	"li unclosed":            {true, func(n int) string { return "<ul>" + repeatTo("<li>x", n) }},
	"nested lists":           {true, func(n int) string { return nest("<ol><li>", "x", "</li></ol>", n) }},
	"table nested":           {true, func(n int) string { return nest("<table><tr><td>", "x", "</td></tr></table>", n) }},
	"cells flat":             {true, func(n int) string { return "<table><tr>" + repeatTo("<td>x", n) }},
	"open b then p":          {true, func(n int) string { return pair("<b>", "<p>x</p>", n) }},
	"open fonts then p":      {true, func(n int) string { return pair(`<font color=1>`, "<p>x</p>", n) }},
	"distinct fonts then p":  {true, func(n int) string { return numbered(`<font color=%d>`, n/2) + repeatTo("<p>x</p>", n/2) }},
	"misnested b div":        {true, func(n int) string { return repeatTo("<b><div>x", n) }},
	"misnested a div":        {true, func(n int) string { return pair("<a href=x><div>", "</a>x", n) }},
	"a nested":               {true, func(n int) string { return nest("<a href=https://x.test/>", "x", "</a>", n) }},
	"links flat":             {true, func(n int) string { return numbered(`<a href="https://x.test/%d">https://x.test/%[1]d</a> `, n) }},
	"blockquote nested":      {true, func(n int) string { return nest("<blockquote>", "x", "</blockquote>", n) }},
	"blockquote then lines":  {true, func(n int) string { return pair("<blockquote>", "x<br>", n) }},
	"many attributes":        {true, func(n int) string { return "<p " + numbered("a%d=1 ", n) + ">x" }},
	"many classes":           {true, func(n int) string { return `<p class="` + numbered("c%d ", n) + `">x` }},
	"classes times elements": {true, func(n int) string { return pair(`<p class="a b c d e f g h">x</p>`, "", n) }},
	"long style attribute":   {true, func(n int) string { return `<p style="font-size:` + repeatTo("1 ", n) + `">x` }},
	"style attrs then p":     {true, func(n int) string { return pair(`<p style="display:none;opacity:.5;font:12px a">x`, "<p>y", n) }},
	// One element left open carrying something large, then blocks, each of which the parser
	// gives a copy of the element.
	"open style then p": {true, func(n int) string {
		return `<p><b style="color:red;` + repeatTo("x", n/2) + `">x` + repeatTo("<p>y", n/2)
	}},
	"open class then p": {true, func(n int) string { return `<p><b class="` + repeatTo("c ", n/2) + `">x` + repeatTo("<p>y", n/2) }},
	"open href then p": {true, func(n int) string {
		return `<p><a href="https://x.test/` + repeatTo("x", n/2) + `">x` + repeatTo("<p>y", n/2)
	}},
	"open attrs then p": {true, func(n int) string { return "<p><b " + numbered("a%d ", n/2) + ">x" + repeatTo("<p>y", n/2) }},
	"open names then p": {true, func(n int) string {
		return "<p><b " + numbered(strings.Repeat("n", 200)+"%d ", n/2) + ">x" + repeatTo("<p>y", n/2)
	}},
	// Elements nested deep, then end tags each of which makes the parser search its stack of
	// open elements, and for </p> and </br> make an element.
	"deep then </p>":  {true, func(n int) string { return deepThen("</p>", n) }},
	"deep then </p >": {true, func(n int) string { return deepThen("</p >", n) }},
	"deep then </br>": {true, func(n int) string { return deepThen("</br>", n) }},
	"deep then </h1>": {true, func(n int) string { return deepThen("</h1>", n) }},
	"deep then </li>": {true, func(n int) string { return deepThen("</li>", n) }},
	"deep then </dd>": {true, func(n int) string { return deepThen("</dd>", n) }},
	"deep then </ul>": {true, func(n int) string { return deepThen("</ul>", n) }},
	"spans then </x>": {true, func(n int) string { return strings.Repeat("<span>", 500) + repeatTo("</x>", n-3000) }},
	// Formatting elements ended where the parser does not find them in scope, so it keeps
	// copying them into every later paragraph; and attributes merged into html and body.
	"fonts ended in a table":  {true, func(n int) string { return outOfScope("table", n) }},
	"fonts ended in a select": {true, func(n int) string { return outOfScope("select", n) }},
	"attributes merged into html": {true, func(n int) string {
		return "<html " + numbered("a%d ", n/2) + ">" + repeatTo("<html a0>", n/2) + "x"
	}},
	"attributes merged into body": {true, func(n int) string {
		return "<body " + numbered("a%d ", n/2) + ">" + repeatTo("<body a0>", n/2) + "x"
	}},
	"rules then elements": {true, func(n int) string {
		return "<style>" + numbered(".c%d{display:block}", n/2) + "</style>" + numbered(`<p class="c%d">x`, n/2)
	}},
	"selectors in one rule": {true, func(n int) string {
		return "<style>" + repeatTo("p,", n/2) + "p{display:none}</style>" + repeatTo("<p>x", n/2)
	}},
	"declarations": {true, func(n int) string {
		return "<style>p{" + repeatTo("color:red;", n/2) + "}</style>" + repeatTo("<p>x", n/2)
	}},
	"long value then p": {true, func(n int) string {
		return "<style>p{font-size:" + repeatTo("1 ", n/2) + "}</style>" + repeatTo("<p>x", n/2)
	}},
	"media nested": {true, func(n int) string {
		return "<style>" + nest("@media screen{", "p{display:none}", "}", n/2) + "</style>" + repeatTo("<p>x", n/2)
	}},
	"media flat": {true, func(n int) string {
		return "<style>" + repeatTo("@media screen{p{opacity:0}}", n/2) + "</style>" + repeatTo("<p>x", n/2)
	}},
	"entities":          {true, func(n int) string { return repeatTo("&amp;&#x1F600;&lt;", n) }},
	"long entity":       {true, func(n int) string { return "&#" + repeatTo("0", n) + "65;" }},
	"hidden attributes": {true, func(n int) string { return repeatTo("<p hidden>x</p><span hidden>y</span>", n) }},
	"svg nested":        {true, func(n int) string { return "<svg>" + nest("<g>", "x", "</g>", n) }},
	"comments":          {true, func(n int) string { return repeatTo("<!--x--><p>", n) }},
	"select options":    {true, func(n int) string { return "<select>" + repeatTo("<option>x", n) }},
	"text quotes":       {false, func(n int) string { return repeatTo("> x\n", n) }},
	"text deep quotes":  {false, func(n int) string { return repeatTo(strings.Repeat(">", 50)+" x\n", n) }},
	"wrote lines":       {false, func(n int) string { return pair("On Monday, A <a@b.test> wrote:\n", "> x\n", n) }},
	"header blocks":     {false, func(n int) string { return repeatTo("text\nFrom: A\nSent: B\nSubject: C\n", n) }},
	"original message":  {false, func(n int) string { return repeatTo("text\n-----Original Message-----\n", n) }},
	"digits":            {false, func(n int) string { return repeatTo("1234 5678 9012 3456 ", n) }},
	"codes near words":  {false, func(n int) string { return repeatTo("code 123456 ", n) }},
	"long digit run":    {false, func(n int) string { return repeatTo("1", n) }},
	"urls":              {false, func(n int) string { return numbered("https://x.test/a%d?t=1 ", n) }},
	"url query":         {false, func(n int) string { return "https://x.test/a?" + repeatTo("a=1&", n) }},
	"url parentheses":   {false, func(n int) string { return "https://x.test/" + repeatTo("(", n/2) + repeatTo(")", n/2) }},
	"url path segments": {false, func(n int) string { return "https://x.test/" + repeatTo("aB3dE5fG7hI9jK1lM3nO/", n) }},
	"dates":             {false, func(n int) string { return repeatTo("2026-12-11 07:15 ", n) }},
	"emails":            {false, func(n int) string { return repeatTo("first.last@example.test ", n) }},
	"unicode spaces":    {false, func(n int) string { return repeatTo("1\u00a02\u20023 ", n) }},
}

// readPath is everything read_conversation does to one body, the production conversion with
// quotes taken out and the body taken as cut, so redactCut's cut handling and the stripped
// reply's second redaction both run; and the length of the text.
func readPath(body string, html bool) int {
	return len(job{Source: body, HTML: html, Strip: true, Redact: true, Cut: true}.run().Text)
}

type cost struct {
	d     time.Duration
	peak  uint64 // the heap's growth while it ran, sampled
	alloc uint64 // all it allocated
	out   int    // the text's length
}

func measure(body string, html bool) cost {
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	stop, done := make(chan struct{}), make(chan struct{})
	var top uint64
	go func() {
		defer close(done)
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			top = max(top, ms.HeapAlloc)
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	start := time.Now()
	out := readPath(body, html)
	d := time.Since(start)
	close(stop)
	<-done
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	return cost{d, top - min(top, base.HeapAlloc), after.TotalAlloc - base.TotalAlloc, out}
}

// The read path grows about linearly, in time and memory, with each shape: four times the
// body costs at most about eight times as much. Its text and what it allocates stay in
// proportion to the body: text at most textGrowth times as long, allocation at most
// allocGrowth times. Slow, and timing-sensitive, so it runs only with POSTBOX_GROWTH=1; it
// prints each shape's cost at the 512 KiB the server reads.
// textGrowth is compose's bound on text, 8 times the body and 64 KiB. allocGrowth bounds the
// bytes a read allocates in total, not its live heap, as a multiple of the body's bytes: at
// 512 KiB, "open href then p" allocates 205 MB in total with a peak heap of about 32 MB, and
// 600 times 512 KiB (300 MB) is about half again that total.
const (
	textGrowth  = 9
	allocGrowth = 600
)

func TestReadPathGrowth(t *testing.T) {
	if os.Getenv("POSTBOX_GROWTH") == "" {
		t.Skip("set POSTBOX_GROWTH=1 to run")
	}
	names := make([]string, 0, len(readPathShapes))
	for name := range readPathShapes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		shape := readPathShapes[name]
		small, large := shape.make(maxSourceBytes/4), shape.make(maxSourceBytes)
		measure(small, shape.html) // warm up
		a, b := measure(small, shape.html), measure(large, shape.html)
		ratio := float64(b.d) / float64(max(a.d, time.Millisecond))
		mem := float64(b.peak) / float64(max(a.peak, 1<<20))
		t.Logf("%-24s %4d KB: %8v %4d MB, %4d MB allocated, %4d KB text  (x%.1f time, x%.1f memory)",
			name, len(large)>>10, b.d.Round(time.Millisecond), b.peak>>20, b.alloc>>20, b.out>>10, ratio, mem)
		if ratio > 8 || mem > 8 {
			t.Errorf("%s grows faster than linearly: x%.1f time, x%.1f memory for x4 the size", name, ratio, mem)
		}
		if b.out > textGrowth*len(large) || b.alloc > allocGrowth*uint64(len(large)) {
			t.Errorf("%s: %d KB of text and %d MB allocated for %d KB", name, b.out>>10, b.alloc>>20, len(large)>>10)
		}
	}
}

// FuzzReadPath looks for a body that makes the read path panic. Seeded with every shape above,
// small.
func FuzzReadPath(f *testing.F) {
	for _, shape := range readPathShapes {
		f.Add(shape.make(200), shape.html)
	}
	f.Fuzz(func(t *testing.T, body string, html bool) {
		if len(body) > maxSourceBytes {
			return
		}
		readPath(body, html)
	})
}
