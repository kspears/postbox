package compose

import (
	"strings"
	"testing"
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
	got := VisibleText(html, css)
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

func TestHidingSelectorsInMedia(t *testing.T) {
	if got := hidingSelectors(`@media all{.other{display:none}}`); !got[".other"] {
		t.Errorf("got %v", got)
	}
}
