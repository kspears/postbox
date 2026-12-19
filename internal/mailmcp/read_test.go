package mailmcp

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

func TestWrap(t *testing.T) {
	got := wrap("hello")
	lines := strings.Split(got, "\n")
	if len(lines) != 4 || lines[1] != lines[3] || len(lines[1]) != 16 || lines[2] != "hello" ||
		lines[0] != strings.Replace(wrapSentence, "<token>", lines[1], 1) {
		t.Fatalf("wrap: %q", got)
	}
}

func TestBodyTextDropsHiddenText(t *testing.T) {
	html := `<html><head><style>.x{display:none}</style></head><body>
<p>Visible words</p><p hidden>attribute hidden</p><p class="x">sheet hidden</p>
<p style="display:none">inline hidden</p><script>alert(1)</script></body></html>`
	got, _ := bodyText(html, true)
	if !strings.Contains(got, "Visible words") {
		t.Errorf("visible text missing: %q", got)
	}
	for _, s := range []string{"attribute hidden", "sheet hidden", "inline hidden", "alert", "<p>"} {
		if strings.Contains(got, s) {
			t.Errorf("%q left in %q", s, got)
		}
	}
}

// The hidden attribute becomes display:none in one pass over the tags, building no tree, so it
// costs the same whatever the document's shape; the rest of the document is left as it was.
func TestUnhideAttribute(t *testing.T) {
	for in, want := range map[string]string{
		`<p hidden>a</p>`:                       `<p style="display:none">a</p>`,
		`<P HIDDEN style="color:red">b</P>`:     `<p style="display:none;color:red">b</P>`,
		`<style>a>b{}</style><div hidden="">c`:  `<style>a>b{}</style><div style="display:none">c`,
		`<p class=hidden>not hidden &amp; kept`: `<p class=hidden>not hidden &amp; kept`,
		// A self-closed script or style, its raw text and end tag become an empty comment;
		// other self-closed tags stay as written.
		`a<script/>x</script>b`:             `a<!---->b`,
		`<STYLE/>.x{}</Style ><p>c`:         `<!----><p>c`,
		`<style/><p>d`:                      `<!---->`,
		`<title/>T</title><template/>u`:     `<title/>T</title><template/>u`,
		`<script/></script><p hidden>e</p>`: `<!----><p style="display:none">e</p>`,
		// Bytes that are not UTF-8 become U+FFFD, so the halves of a character cannot join.
		"\xc4<stYle/>0</stYle>\x9d": "\uFFFD<!---->\uFFFD",
	} {
		if got := prepareHTML(in); got != want {
			t.Errorf("prepareHTML(%q)\n got  %q\n want %q", in, got, want)
		}
	}
	var b strings.Builder
	b.WriteString("<p hidden>")
	for i := range 400 {
		fmt.Fprintf(&b, "<font color=%d>", i)
	}
	b.WriteString(strings.Repeat("</p><p>x", 20_000))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	prepareHTML(b.String())
	runtime.ReadMemStats(&after)
	if mem := after.TotalAlloc - before.TotalAlloc; mem > 50<<20 {
		t.Errorf("allocated %d MB for %d KB", mem>>20, b.Len()>>10)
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

// Whether the sanitiser keeps a hidden tag is asked once per distinct tag as written, so a body
// of 512 KiB of distinct hidden tags costs about a tenth of a second, and identical ones cost
// one question.
func TestHiddenTagQuestionsCost(t *testing.T) {
	for _, shape := range []string{`<p hidden class=c%d>`, `<a hidden title=%d>`, `<a hidden title=x>%d`} {
		var b strings.Builder
		for i := 0; b.Len() < 512<<10; i++ {
			fmt.Fprintf(&b, shape, i)
		}
		start := time.Now()
		prepareHTML(b.String())
		if took := time.Since(start); took > slow*time.Second {
			t.Errorf("%s: %v", shape, took)
		}
	}
}
