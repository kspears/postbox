package compose

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"
	nethtml "golang.org/x/net/html"
)

var when = time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)

func draft() *Draft {
	return &Draft{
		From:       Person{Name: "Alice", Email: "alice@example.test"},
		To:         []Person{{Name: "Bob", Email: "bob@example.test"}},
		Cc:         []Person{{Email: "carol@example.test"}},
		Bcc:        []Person{{Email: "dave@example.test"}},
		Subject:    "Café plans",
		Text:       "Hi Bob,\n\nSee https://example.org/plan.\n\n> earlier words\n",
		InReplyTo:  "orig@example.test",
		References: []string{"root@example.test", "orig@example.test"},
		Attachments: []Attachment{
			{Name: "notes.txt", Type: "text/plain", Data: []byte("bring the ladder")},
		},
	}
}

func TestBuildAndReadBack(t *testing.T) {
	raw, err := Build(draft(), when, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FromDraft(raw, "Drafts", 7)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "Café plans" || got.From.Email != "alice@example.test" || len(got.To) != 1 || len(got.Cc) != 1 || len(got.Bcc) != 1 {
		t.Errorf("headers: %+v", got)
	}
	if strings.TrimRight(got.Text, "\r\n") != strings.TrimRight(draft().Text, "\n") {
		t.Errorf("text %q", got.Text)
	}
	if got.HTML != "" {
		t.Errorf("a plain draft came back with HTML of its own: %q", got.HTML)
	}
	if got.InReplyTo != "orig@example.test" || len(got.References) != 2 || got.MessageID == "" {
		t.Errorf("threading: %+v", got)
	}
	// Part 1 is the text and HTML; the attachment is IMAP part 2, where Saved says it is.
	if len(got.Attachments) != 1 || got.Attachments[0].Name != "notes.txt" || got.Attachments[0].Folder != "Drafts" || got.Attachments[0].UID != 7 || got.Attachments[0].Part != "2" {
		t.Errorf("attachments: %+v", got.Attachments)
	}
	if saved := Saved(draft(), "Drafts", 7); saved[0].Part != got.Attachments[0].Part || saved[0].Data != nil || saved[0].Size != 16 {
		t.Errorf("saved %+v, read back %+v", saved[0], got.Attachments[0])
	}
}

func TestRecipientsIncludeBcc(t *testing.T) {
	if got := draft().Recipients(); len(got) != 3 || got[2] != "dave@example.test" {
		t.Errorf("recipients %v", got)
	}
}

func TestBuildHasTextAndHTML(t *testing.T) {
	raw, _ := Build(draft(), when, nil)
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	entity.Walk(func(_ []int, p *message.Entity, _ error) error {
		mt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		types = append(types, mt)
		return nil
	})
	want := "multipart/mixed multipart/alternative text/plain text/html text/plain"
	if strings.Join(types, " ") != want {
		t.Errorf("structure %q, want %q", strings.Join(types, " "), want)
	}
	o, err := Parse(raw, "Drafts", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(o.HTML, "<blockquote") || !strings.Contains(o.HTML, `<a href="https://example.org/plan">`) {
		t.Errorf("the HTML part does not quote or link: %s", o.HTML)
	}
}

// The text part of a rich-text message is made under the same budget as any HTML read as
// text: a forward carries a stranger's HTML. Past the budget it ends in TooComplex, and the
// HTML part is sent whole.
func TestBuildTextKeepsBudget(t *testing.T) {
	d := draft()
	d.Text, d.HTML = "", "<p>start</p>"+strings.Repeat("<p>x</p>", maxElements+10)+"<p>end</p>"
	raw, err := Build(d, when, nil)
	if err != nil {
		t.Fatal(err)
	}
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var text, html string
	entity.Walk(func(_ []int, p *message.Entity, _ error) error {
		mt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		if strings.HasPrefix(mt, "multipart/") {
			return nil
		}
		b, _ := io.ReadAll(p.Body)
		switch {
		case mt == "text/plain" && text == "":
			text = string(b)
		case mt == "text/html":
			html = string(b)
		}
		return nil
	})
	if !strings.HasPrefix(text, "start") || !strings.HasSuffix(strings.TrimSpace(text), TooComplex) {
		t.Errorf("text part: %.40q ... %q", text, text[max(0, len(text)-80):])
	}
	if !strings.Contains(html, "<p>end</p>") {
		t.Error("the HTML part was cut")
	}
}

func TestBuildFetchesServerParts(t *testing.T) {
	d := draft()
	d.Attachments = []Attachment{{Folder: "INBOX", UID: 3, Part: "2", Name: "a.pdf", Type: "application/pdf"}}
	var asked Attachment
	_, err := Build(d, when, func(a Attachment) ([]byte, error) {
		asked = a
		return []byte("%PDF"), nil
	})
	if err != nil || asked.Part != "2" || asked.UID != 3 {
		t.Errorf("asked for %+v, %v", asked, err)
	}
	_, err = Build(d, when, func(Attachment) ([]byte, error) { return nil, errors.New("gone") })
	if err == nil {
		t.Error("a missing part was not reported")
	}
}

func TestParseOriginal(t *testing.T) {
	raw := []byte("From: Bob <bob@example.test>\r\nReply-To: lists@example.test\r\nTo: alice@example.test\r\nSubject: Re: Plans\r\nMessage-ID: <m2@example.test>\r\nReferences: <m1@example.test>\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello <b>there</b></p><p>Second</p>")
	o, err := Parse(raw, "INBOX", 9)
	if err != nil {
		t.Fatal(err)
	}
	if o.Text != "Hello there\nSecond" || o.ReplyTo[0].Email != "lists@example.test" || o.MessageID != "m2@example.test" || o.References[0] != "m1@example.test" {
		t.Errorf("got %+v", o)
	}
}

// nested is a message of depth multiparts, each the only part of the one around it, with a PDF
// in the innermost. No boundary starts with another: Dovecot would take the longer for both.
func nested(depth int) string {
	var b strings.Builder
	b.WriteString("From: a@example.test\r\nTo: b@example.test\r\nSubject: Deep\r\nMIME-Version: 1.0\r\n")
	for i := range depth {
		fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=b%05d\r\n\r\n--b%05d\r\n", i, i)
	}
	b.WriteString("Content-Type: application/pdf\r\nContent-Disposition: attachment; filename=x.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n")
	for i := depth - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "--b%05d--\r\n", i)
	}
	return b.String()
}

// Parse reads nested multiparts as Dovecot 2.4 does: 100 levels, the message's own included,
// and the multipart at the last of them one attachment holding all that is inside it. That is
// the part the reading pane lists and a forward fetches. 16,000 levels took 42 s.
func TestParseReadsNestingAsDovecot(t *testing.T) {
	deepest := strings.TrimSuffix(strings.Repeat("1.", maxNesting-1), ".")
	for _, depth := range []int{maxNesting - 1, maxNesting, 16_000} {
		raw := nested(depth)
		want := Attachment{Folder: "INBOX", UID: 9, Part: deepest, Name: "x.pdf", Type: "application/pdf", Size: 5}
		if depth >= maxNesting {
			// From the last level's first delimiter to its closing one.
			_, inside, _ := strings.Cut(raw, "boundary=b00099\r\n\r\n")
			inside, _, _ = strings.Cut(inside, "\r\n--b00098--")
			want.Name, want.Type, want.Size = "attachment", "application/octet-stream", int64(len(inside))
		}
		start := time.Now()
		o, err := Parse([]byte(raw), "INBOX", 9)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("%d levels: %v", depth, err)
		}
		if len(o.Attachments) != 1 || !reflect.DeepEqual(o.Attachments[0], want) {
			t.Errorf("%d levels: attachments %+v, want %+v", depth, o.Attachments, want)
		}
		if took > 5*time.Second {
			t.Errorf("%d levels took %v", depth, took)
		}
	}
}

// A message with a part at the last level gives its attachments part numbers only when Dovecot is
// certain to split it at the same lines. Mail not that deep keeps them, however it is written.
func TestParseLastLevelBoundaries(t *testing.T) {
	const last, inside = "b00098", "b00100" // the boundary around the part at the last level, and one in it
	header := "Content-Type: multipart/mixed; boundary="
	rename := func(from, to string) func(string) string {
		return func(raw string) string { return strings.ReplaceAll(raw, from, to) }
	}
	head := func(b, with string) func(string) string {
		return func(raw string) string { return strings.Replace(raw, header+b, with, 1) }
	}
	for _, c := range []struct {
		name   string
		change func(string) string
		plain  bool
	}{
		{"as written", func(raw string) string { return raw }, true},
		{"a signature and a line of dashes", rename("SGVsbG8=", "-- \r\nme\r\n-----Original Message-----"), true},
		{"one inside starts with one outside", rename(inside, last+"x"), false},
		{"one outside starts with one further out", rename(last, "b00097x"), false},
		{"a line of text starts with one", rename("SGVsbG8=", "--"+last+" and more"), false},
		{"one is another's end", rename(inside, last+"--"), false},
		{"one used twice", rename(last, "b00097"), false},
		{"in pieces", head(last, "Content-Type: multipart/mixed; boundary*0=b000; boundary*1=98"), false},
		{"an odd character", rename(last, `"b 98"`), false},
		{"too long", rename(last, strings.Repeat("b", maxBoundary+1)), false},
		{"an encoded multipart", head("b00099", "Content-Transfer-Encoding: base64\r\n"+header+"b00099"), false},
		{"a second type", head("b00099", header+"b00099\r\nContent-Type: text/plain"), false},
		{"an attached message starts one", rename("--b00000--", "--b00000\r\nContent-Type: message/rfc822\r\n\r\n"+header+"b0009\r\n\r\n--b00000--"), false},
	} {
		for _, depth := range []int{maxNesting - 2, maxNesting + 5} {
			o, err := Parse([]byte(c.change(nested(depth))), "INBOX", 9)
			if err != nil {
				t.Logf("%s, %d levels: not read: %v", c.name, depth, err)
				continue
			}
			numbered := !slices.ContainsFunc(o.Attachments, func(a Attachment) bool { return a.Part == "" })
			if want := c.plain || depth < maxNesting; numbered != want {
				t.Errorf("%s, %d levels: numbered %v, want %v: %+v", c.name, depth, numbered, want, o.Attachments)
			}
		}
	}
}

// The part at the last level is a file and never an image of the body, which the composer drops
// when the body does not show it.
func TestParseLastLevelPartIsAFile(t *testing.T) {
	raw := strings.Replace(nested(maxNesting), "boundary=b00099\r\n", "boundary=b00099\r\nContent-ID: <x@example.test>\r\n", 1)
	o, err := Parse([]byte(raw), "INBOX", 9)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Attachments) != 1 || o.Attachments[0].Inline || o.Attachments[0].ContentID != "" {
		t.Errorf("%+v", o.Attachments)
	}
}

// ParseHeader gives what Parse gives from the header, the Message-ID whole however long.
func TestParseHeader(t *testing.T) {
	id := strings.Repeat("x", 300) + "@example.test"
	header := "From: Bob <bob@example.test>\r\nTo: alice@example.test\r\nSubject: =?utf-8?q?Caf=C3=A9?=\r\n" +
		"Message-ID: <" + id + ">\r\nIn-Reply-To: <m1@example.test>\r\n\r\n"
	o, err := ParseHeader([]byte(header))
	if err != nil {
		t.Fatal(err)
	}
	whole, err := Parse([]byte(header+"body"), "INBOX", 9)
	if err != nil {
		t.Fatal(err)
	}
	if o.Subject != "Café" || o.MessageID != id || o.References[0] != "m1@example.test" || o.From[0] != whole.From[0] ||
		o.Subject != whole.Subject || o.MessageID != whole.MessageID || o.Text != "" {
		t.Errorf("got %+v, Parse gives %+v", o, whole)
	}
	d := Respond(o, ModeReply, []Person{{Email: "alice@example.test"}})
	if d.InReplyTo != id || d.References[len(d.References)-1] != id {
		t.Errorf("threading: %q %q", d.InReplyTo, d.References)
	}
}

func TestRespond(t *testing.T) {
	me := Person{Email: "alice@example.test"}
	o := &Original{
		From:        []Person{{Name: "Bob", Email: "bob@example.test"}},
		To:          []Person{{Email: "Alice@example.test"}, {Email: "carol@example.test"}},
		Cc:          []Person{{Email: "dave@example.test"}, {Email: "carol@example.test"}},
		Subject:     "Plans",
		Date:        "Mon, 16 Nov 2026 09:00:00 +0000",
		MessageID:   "m2@example.test",
		References:  []string{"m1@example.test"},
		Text:        "Shall we?\n> earlier",
		Attachments: []Attachment{{Folder: "INBOX", UID: 4, Part: "2", Name: "map.pdf"}},
	}
	r := Respond(o, ModeReply, []Person{me})
	if r.Subject != "Re: Plans" || len(r.To) != 1 || r.To[0].Email != "bob@example.test" || len(r.Cc) != 0 || len(r.Attachments) != 0 {
		t.Errorf("reply %+v", r)
	}
	if r.InReplyTo != "m2@example.test" || strings.Join(r.References, " ") != "m1@example.test m2@example.test" {
		t.Errorf("threading %+v", r)
	}
	if !strings.Contains(r.Text, "> Shall we?\n>> earlier\n") || !strings.Contains(r.Text, "Bob <bob@example.test> wrote:") {
		t.Errorf("quote %q", r.Text)
	}

	all := Respond(o, ModeReplyAll, []Person{me})
	var to, cc []string
	for _, p := range all.To {
		to = append(to, p.Email)
	}
	for _, p := range all.Cc {
		cc = append(cc, p.Email)
	}
	if strings.Join(to, " ") != "bob@example.test carol@example.test" || strings.Join(cc, " ") != "dave@example.test" {
		t.Errorf("reply all to %v cc %v", to, cc)
	}

	f := Respond(o, ModeForward, []Person{me})
	if f.Subject != "Fwd: Plans" || len(f.To) != 0 || len(f.Attachments) != 1 || !strings.Contains(f.Text, "---------- Forwarded message ----------") {
		t.Errorf("forward %+v", f)
	}
	if Respond(&Original{Subject: "re: x", From: []Person{me}, To: []Person{{Email: "b@example.test"}}}, ModeReply, []Person{me}).To[0].Email != "b@example.test" {
		t.Error("a reply to one's own message did not go to its recipients")
	}
}

func TestBuildKeepsHeaderValuesOnOneLine(t *testing.T) {
	d := draft()
	d.Attachments[0].Name = "a\nb.txt"
	raw, err := Build(d, when, nil)
	if err != nil {
		t.Fatal(err)
	}
	o, err := Parse(raw, "Drafts", 1)
	if err != nil || len(o.Attachments) != 1 || o.Attachments[0].Name != "a b.txt" {
		t.Errorf("got %+v, %v", o, err)
	}
}

func TestHTMLToText(t *testing.T) {
	for in, want := range map[string]string{
		`<p>Hello <b>there</b></p><p></p><p>Second</p>`:                                                      "Hello there\n\nSecond",
		`<p>On Mon, Bob wrote:</p><blockquote>Shall we?<br>Yes<blockquote>earlier</blockquote></blockquote>`: "On Mon, Bob wrote:\n> Shall we?\n> Yes\n> > earlier",
		`<ul><li><p>one</p></li><li><p>two</p></li></ul><ol><li>a</li><li>b</li></ol>`:                       "- one\n- two\n1. a\n2. b",
		`<p>see <a href="https://x.org">site</a>, <a href="https://y.org">https://y.org</a></p>`:             "see site <https://x.org>, https://y.org",
		`<p>Hello there <a href="https://x.test">foo<br>b</a></p>`:                                           "Hello there foo\nb <https://x.test>",
	} {
		if got := HTMLToText(in); got != want {
			t.Errorf("HTMLToText(%s)\n got  %q\n want %q", in, got, want)
		}
	}
}

func TestRichDraft(t *testing.T) {
	d := draft()
	d.Text = "ignored"
	d.HTML = `<p>Hi <b>Bob</b></p><div data-signature=""><p>Alice</p></div><script>x()</script><img src="https://tracker.example/p.gif">`
	raw, err := Build(d, when, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FromDraft(raw, "Drafts", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got.HTML != `<p>Hi <b>Bob</b></p><div data-signature=""><p>Alice</p></div>` {
		t.Errorf("html %q", got.HTML)
	}
	if strings.TrimSpace(got.Text) != "Hi Bob\nAlice" {
		t.Errorf("text %q", got.Text)
	}
}

// A draft is whatever sits in the Drafts folder, so its HTML is cleaned before the editor loads it.
func TestDraftHTMLIsSanitised(t *testing.T) {
	raw := []byte("From: alice@example.test\r\nTo: bob@example.test\r\nSubject: x\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<html><body><p>Hi</p><img src=x onerror=alert(1)><script>alert(1)</script></body></html>")
	got, err := FromDraft(raw, "Drafts", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.HTML, "<p>Hi</p>") || strings.Contains(got.HTML, "onerror") || strings.Contains(got.HTML, "script") || strings.Contains(got.HTML, "alert") {
		t.Errorf("html %q", got.HTML)
	}
}

func TestRespondFromTheIdentityAddressed(t *testing.T) {
	ids := []Person{{Email: "alice@example.test"}, {Name: "Sales", Email: "sales@example.test"}}
	o := &Original{
		From: []Person{{Email: "bob@example.test"}}, To: []Person{{Email: "Sales@example.test"}},
		Cc: []Person{{Email: "alice@example.test"}, {Email: "carol@example.test"}}, Subject: "Order", Text: "Line one\nLine two",
	}
	r := Respond(o, ModeReplyAll, ids)
	if r.From.Email != "sales@example.test" || len(r.To) != 1 || len(r.Cc) != 1 || r.Cc[0].Email != "carol@example.test" {
		t.Errorf("reply all %+v", r)
	}
	if !strings.Contains(r.HTML, "<blockquote>Line one<br>Line two<br></blockquote>") {
		t.Errorf("quote html %q", r.HTML)
	}
	if Respond(&Original{From: []Person{{Email: "bob@example.test"}}}, ModeReply, ids).From.Email != "alice@example.test" {
		t.Error("a reply to mail sent to no identity is not from the login address")
	}
}

func TestInlineImageIsAnInlinePart(t *testing.T) {
	d := draft()
	d.HTML = `<p>Look</p><img src="cid:dot@postbox">`
	d.Attachments = append(d.Attachments, Attachment{Name: "dot.png", Type: "image/png", Data: []byte("png"), Inline: true, ContentID: "dot@postbox"})
	raw, err := Build(d, when, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("Content-Id: <dot@postbox>")) {
		t.Errorf("no Content-ID:\n%s", raw)
	}
	o, err := Parse(raw, "Drafts", 1)
	if err != nil {
		t.Fatal(err)
	}
	// The image sits with the HTML in a related part; the file follows it.
	if len(o.Attachments) != 2 || !o.Attachments[0].Inline || o.Attachments[0].ContentID != "dot@postbox" || o.Attachments[0].Name != "dot.png" || o.Attachments[0].Part != "1.2" || o.Attachments[1].Part != "2" {
		t.Errorf("attachments %+v", o.Attachments)
	}
	if !bytes.Contains(raw, []byte("multipart/related")) {
		t.Errorf("no related part:\n%s", raw)
	}
	saved := Saved(d, "Drafts", 1)
	if saved[0].Part != "2" || saved[1].Part != "1.2" {
		t.Errorf("Saved gives parts %q and %q, the message has 2 and 1.2", saved[0].Part, saved[1].Part)
	}
	if bytes.Contains(raw, []byte("attachment; filename=dot.png")) {
		t.Error("the image is an attachment")
	}
}

// A link's address follows its text unless the text, spaces collapsed and trimmed, is the
// address itself.
func TestHTMLToTextLinkText(t *testing.T) {
	for in, want := range map[string]string{
		`<a href="https://x.test"> https://x.test </a>`:                           "https://x.test",
		`<a href="https://x.test">&nbsp;https://x.test&#x2003;</a>`:               "https://x.test",
		`<a href="https://x.test">https://<b>x</b>.test</a>`:                      "https://x.test",
		`<a href="a b">a<br>` + "\n\t" + `<i> b</i></a>`:                          "a\nb",
		`<a href="a b">a&nbsp; b</a>`:                                             "a\u00a0 b <a b>",
		`<a href="https://x.test">https://x.test/more</a>`:                        "https://x.test/more <https://x.test>",
		`<a href="ab">a</a>`:                                                      "a <ab>",
		`<a href="https://x.test"><table><td><a href="y">y</a>https://x.test</a>`: "yhttps://x.test\n<https://x.test>",
	} {
		if got := HTMLToText(in); got != want {
			t.Errorf("HTMLToText(%s)\n got  %q\n want %q", in, got, want)
		}
	}
}

// Each list item's number was found by counting the items before it, so a long list took
// quadratic time: 40,000 items took about 10 seconds.
func TestHTMLToTextLongList(t *testing.T) {
	const n = maxElements - 2 // within the work budget
	start := time.Now()
	got := HTMLToText("<ol>" + strings.Repeat("<li>a", n) + "</ol>")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if !strings.HasPrefix(got, "1. a\n2. a\n") || !strings.HasSuffix(got, fmt.Sprintf("\n%d. a", n)) {
		t.Errorf("numbering: %q … %q", got[:20], got[len(got)-20:])
	}
	nested := `<ol><li>a<ol><li>x</li><li>y</li></ol></li><p>gap</p><li>b</li><li>c</li></ol><ol><li>d</li></ol>`
	if got, want := HTMLToText(nested), "1. a\n1. x\n2. y\ngap\n2. b\n3. c\n1. d"; got != want {
		t.Errorf("nested lists\n got  %q\n want %q", got, want)
	}
}

// Every line of text inside deeply nested quotes was written with one marker per level, so
// 100 KB of HTML became 15 MB of text.
func TestHTMLToTextQuoteDepth(t *testing.T) {
	in := strings.Repeat("<blockquote>", 400) + strings.Repeat("a<br>", 20000)
	got := HTMLToText(in)
	if len(got) > 5*len(in) {
		t.Errorf("%d bytes of HTML became %d of text", len(in), len(got))
	}
	first, _, _ := strings.Cut(got, "\n")
	if want := strings.Repeat("> ", maxQuoteDepth) + "a"; first != want {
		t.Errorf("first line %q, want %q", first, want)
	}
}

// Each link's text was gathered from all that is inside it, so links nested through tables
// and objects (up to the parser's depth limit) made the work grow with depth times length:
// 1 MB took 9 seconds.
func TestHTMLToTextNestedLinks(t *testing.T) {
	// Each unit opens two or five elements; the parser refuses more than 512 open at once.
	for unit, n := range map[string]int{`<a href="https://x.test">x<object>`: 250, `<a href="https://x.test">x<table><td>`: 100} {
		in := strings.Repeat(unit, n) + strings.Repeat("word ", 200000)
		start := time.Now()
		got := HTMLToText(in)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%s: took %v", unit, d)
		}
		if !strings.Contains(got, "word word") {
			t.Errorf("%s: text lost", unit)
		}
	}
}

// White space after a link's text, in many text nodes, is gathered in time linear in its
// length, however long the address it is weighed against. The tree is parsed without the
// budget, which would cut so many nodes under so long a link before this is reached.
func TestLinksShowingAddressPendingSpace(t *testing.T) {
	cost := func(n int) time.Duration {
		in := `<a href="https://x.test/` + strings.Repeat("p", 4*n) + `">x` + strings.Repeat("<span>\u2003</span>", n) + `</a>`
		root, err := nethtml.Parse(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		linksShowingAddress(root)
		return time.Since(start)
	}
	cost(1 << 12)
	small, large := cost(1<<13), cost(1<<16)
	if large > 30*small+50*time.Millisecond {
		t.Errorf("8 times the nodes took %v, against %v", large, small)
	}
}
