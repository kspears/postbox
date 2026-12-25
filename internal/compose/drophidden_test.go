package compose

import (
	"regexp"
	"strings"
	"testing"

	"github.com/kspears/postbox/internal/render"
)

// dropHidden reads doc as the MCP server does, but for its rewrite of the hidden attribute.
func dropHidden(doc string) (string, bool) {
	res := render.HTML(doc, render.Options{})
	visible, cut := DropHidden(doc, res.CSS)
	text, full, _ := VisibleText(render.HTML(visible, render.Options{}).HTML, res.CSS)
	text = strings.TrimSpace(strings.ReplaceAll(text, Dropped, ""))
	return blankRuns.ReplaceAllString(text, "\n\n"), cut || full
}

func TestDropHidden(t *testing.T) {
	const none = ` style="display:none"`
	for doc, want := range map[string]string{
		// By a rule for the tag, an id, inherited visibility and size, and opacity.
		`<style>label{display:none}</style>A<label>X</label>B`:                                                    "AB",
		`<style>a{display:none}</style>A<a>X</a>B`:                                                                "AB",
		`<style>#i{opacity:0}</style>A<x-y id=i>X</x-y>B`:                                                         "AB",
		`<style>.h{display:none}</style>A<label class=h style="display:inline">shown</label>B`:                    "AshownB",
		`A<label style="visibility:hidden">X<span style="visibility:visible">shown</span></label>B`:               "AshownB",
		`<body style="font-size:0">X<p style="font-size:12px">shown</p></body>`:                                   "shown",
		`A<label style="display:none;display:url(x)">X</label>B`:                                                  "AB",
		`A<label style="display&#58;none">X</label>B`:                                                             "AB",
		`A<LABEL STYLE="DISPLAY:NONE">X</LABEL>B`:                                                                 "AB",
		`A<label` + none + `/>X</label>B`:                                                                         "AB",
		`A<label` + none + `><p>X</p><table><tr><td>X</td></tr></table><a href="https://x.test/X">X</a></label>B`: "A\n\nB",
		// A form closes the paragraph, so the </p> inside it does not end the hiding, which it
		// would if the form were read as an inline element.
		`<p>A<form` + none + `>X</p>X</form>B`: "A\nB",
		// Left open, it hides what a browser hides: up to the end of the block around it.
		`<div>A<label` + none + `>X</div>B`: "A\nB",
		// What the sanitiser leaves out stays out, though the tree closes the head.
		`<head><label` + none + `>X</label><p>X</p>`: "",
		// What only Postbox's reading hides stays hidden: a form ends the paragraph in a
		// browser, not once the sanitiser removes it.
		`<p` + none + `>X<form>X<label` + none + `>X</label></form></p>B`: "B",
		// Taking a text out does not change where the parser reopens an element left open.
		`<p><b` + none + `></p><dialog` + none + `>x</dialog><table><td>X</table>`:      "",
		`<p><b` + none + `></p><label` + none + `>&#32;</label><table><td>note</table>`: "",
		// A link no part of which is seen; an image in a link of size zero is.
		`A<label style="visibility:hidden"><a href="https://x.test/X">X</a></label>B`:                                   "AB",
		`A<label style="font-size:0"><a href="https://x.test/X">X</a></label>B`:                                         "AB",
		`A<label style="font-size:0"><a href="https://x.test/">X<img alt=i src="https://x.test/i"></a></label>B`:        "A <https://x.test/>B",
		`<label style="display:none">X</label><a style="font-size:0" href="https://x.test/">X</a>`:                      "<https://x.test/>",
		`<style>a{font-size:0}</style>A<label hidden>X</label><a href="https://x.test/">X</a>`:                          "A <https://x.test/>",
		`<style>a{visibility:hidden}</style>A<label hidden>X</label><a href="https://x.test/">X</a>`:                    "A <https://x.test/>",
		`<style>a{font-size:0}</style>A<a href="javascript:1"><marquee><a href="https://x.test/X">X</a></marquee></a>B`: "AB",
		`<style>x-y{display:none}</style>A<x-y>X</x-y>B`:                                                                "AB",
		// No mark can be written by the sender, and raw text keeps its style sheet.
		`A<label` + none + `>X</label>m00000000-1;B`:                                                      "Am00000000-1;B",
		`<body style="font-size:0"><style>.h{display:none}</style><p class=h style="font-size:9px">X</p>`: "",
	} {
		if got, cut := dropHidden(doc); got != want || cut {
			t.Errorf("%s:\n got  %q, cut %v\n want %q", doc, got, cut, want)
		}
	}
}

// A body with no removed tag that hides is not touched.
func TestDropHiddenLeavesOthers(t *testing.T) {
	for _, doc := range []string{
		`<p style="display:none">x</p><label>y</label>`,
		`<style>.h{display:none}</style><p class=h>x</p><form class=k>y</form>`,
		`<svg style="display:none"><title>x</title></svg><title style="display:none">t</title>y`,
		`<input type=checkbox style="display:none">x`,
		`<body style="margin:0"><center style="font-size:12px">x</center><unclosed`,
	} {
		if got, cut := DropHidden(doc, render.HTML(doc, render.Options{}).CSS); got != doc || cut {
			t.Errorf("%s: became %s, cut %v", doc, got, cut)
		}
	}
}

// Past the work budget, or refused by the parser, the text not looked at is dropped and marked.
func TestDropHiddenFailsClosed(t *testing.T) {
	hide := `<p>A</p><label style="display:none">X</label>`
	if got, cut := dropHidden(hide + strings.Repeat("<x>", maxElements+1) + `<label style="display:none">X`); strings.Contains(got, "X") || !cut {
		t.Errorf("past the budget: %q, cut %v", got, cut)
	}
	// After an <svg>, a parser can read tags in what is raw text or a comment to a tokenizer.
	for _, foreign := range []string{`<noembed><b></noembed>`, `<![CDATA[x>y]]>`} {
		if got, cut := dropHidden(`<svg></svg><label style="display:none">` + foreign + "</label>B"); got != "" || !cut {
			t.Errorf("%s: %q, cut %v", foreign, got, cut)
		}
		if got, cut := dropHidden("<svg></svg>" + hide + foreign + "B"); !strings.HasPrefix(got, "A") || !strings.HasSuffix(got, "B") || cut {
			t.Errorf("%s, not hidden: %q, cut %v", foreign, got, cut)
		}
	}
	if got, cut := dropHidden(hide + strings.Repeat("<x>", 600) + "tail"); got != "" || !cut {
		t.Errorf("too deep: %q, cut %v", got, cut)
	}
}

// address is a link's address as treeToText writes it.
var address = regexp.MustCompile(` <https?://[^>]*>`)

// Taking hidden text out never shows what the body did not show before, whatever its tags: the
// text read is the old text with characters left out. Link addresses are compared apart: one
// that was the link's own text is written after it once part of that text is gone.
func FuzzDropHidden(f *testing.F) {
	for _, s := range []string{
		`<head><label style="display:none">a</label><p>b</p>`,
		`<p style="display:none">a<form>b<label style="display:none">c</label></form></p>d`,
		`<style>.h{display:none}</style><table><form class=h><tr><td>a</form>b</table>c`,
		`<a style="display:none">a<label style="visibility:hidden">b</a>c<bdo>d</label>e`,
		`<select style="display:none"><option>a</select>b<button style="font-size:0">c<button>d`,
		`<noframes style="display:none"><p>a</p></noframes><plaintext style="opacity:0">b</p>`,
		`<style/>.h{display:none}</style><label style="display:none">a</label><script/>b</script>c`,
		`<template/><label style="display:none">a</label>b<svg/>c<math><x-y style="display:none">d`,
		`<p><b style="display:none"></p><dialog style="display:none">x</dialog><table><td>note</table>`,
		`<a href="https://example.org">https://<label style="display:none">example</label>.org</a>`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, doc string) {
		res := render.HTML(doc, render.Options{})
		before, cut, _ := VisibleText(res.HTML, res.CSS)
		after, _ := dropHidden(doc)
		if cut {
			return
		}
		for _, l := range address.FindAllString(after, -1) {
			if !strings.Contains(before, strings.Trim(l, " <>")) {
				t.Fatalf("shows a link:\n doc    %q\n before %q\n after  %q", doc, before, after)
			}
		}
		squeeze := func(s string) string { return strings.Join(strings.Fields(address.ReplaceAllString(s, "")), "") }
		rest := []rune(squeeze(before))
		for _, r := range squeeze(after) {
			i := 0
			for i < len(rest) && rest[i] != r {
				i++
			}
			if i == len(rest) {
				t.Fatalf("shows more:\n doc    %q\n before %q\n after  %q", doc, before, after)
			}
			rest = rest[i+1:]
		}
	})
}
