package mailmcp

import (
	"strings"
	"testing"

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
	got, _, _ := bodyText(html, true)
	if !strings.Contains(got, "Visible words") {
		t.Errorf("visible text missing: %q", got)
	}
	for _, s := range []string{"attribute hidden", "sheet hidden", "inline hidden", "alert", "<p>"} {
		if strings.Contains(got, s) {
			t.Errorf("%q left in %q", s, got)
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

// Elements a browser's own style sheet hides: rp is let through by the sanitiser and dropped;
// dialog and datalist are not let through, so their text is shown in Postbox's reader as plain
// text, and is read as shown.
func TestBrowserHiddenElements(t *testing.T) {
	for doc, want := range map[string]string{
		`<p>Hello<ruby><rp>RP TEXT</rp></ruby></p>`: "Hello",
		`<p>Hello</p><dialog>Shown</dialog>`:        "Hello\nShown",
		`<p>Hello</p><datalist>Shown</datalist>`:    "Hello\nShown",
	} {
		if got, _, _ := bodyText(doc, true); got != want {
			t.Errorf("%s: %q, want %q", doc, got, want)
		}
	}
}
