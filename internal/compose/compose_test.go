package compose

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"slices"
	"strconv"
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

// readBack reads a message Build wrote as the mail server and Read do together: its text, its
// HTML and the parts beside them, by part number.
func readBack(t *testing.T, raw []byte, folder string, uid uint32) *Original {
	t.Helper()
	header, _, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var text, html string
	var files []Attachment
	err = entity.Walk(func(path []int, p *message.Entity, err error) error {
		if err != nil || p.MultipartReader() != nil {
			return err
		}
		var number []string
		for _, n := range path {
			number = append(number, strconv.Itoa(n+1))
		}
		mediaType, _, _ := p.Header.ContentType()
		disposition, params, _ := p.Header.ContentDisposition()
		body, err := io.ReadAll(p.Body)
		switch {
		case err != nil:
			return err
		case disposition == "" && mediaType == "text/plain":
			text = strings.ReplaceAll(string(body), "\r\n", "\n")
		case disposition == "" && mediaType == "text/html":
			html = string(body)
		default:
			a := Attachment{Folder: folder, UID: uid, Part: strings.Join(number, "."), Name: params["filename"], Type: mediaType, Size: int64(len(body))}
			if disposition == "inline" {
				a.Inline, a.ContentID = true, strings.Trim(p.Header.Get("Content-Id"), "<>")
			}
			files = append(files, a)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	o, err := Read(append(header, "\r\n\r\n"...), text, html, files)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestBuildAndReadBack(t *testing.T) {
	raw, err := Build(draft(), when, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := FromDraft(readBack(t, raw, "Drafts", 7), 7)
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
	o := readBack(t, raw, "Drafts", 1)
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

// A draft with more parts than Dovecot tells apart is refused, before any file is fetched for it.
func TestBuildRefusesTooManyFiles(t *testing.T) {
	for _, tt := range []struct {
		mediaType string
		inline    bool
		most      int
	}{{"application/pdf", false, 9_995}, {"image/png", true, 9_994}, {"Message/RFC822", false, 4_997}, {" message/rfc822 ; x=y", false, 4_997}} {
		draft := func(n int) *Draft {
			d := NewDraft(Person{Email: "a@example.test"})
			d.Attachments = make([]Attachment, n)
			for i := range d.Attachments {
				d.Attachments[i] = Attachment{Folder: "INBOX", UID: 7, Part: "2", Name: "a", Type: tt.mediaType, Inline: tt.inline, ContentID: "a@x"}
			}
			return d
		}
		fetched := 0
		data := func(Attachment) ([]byte, error) { fetched++; return []byte("x"), nil }
		if _, err := Build(draft(tt.most), time.Now(), data); err != nil || fetched != tt.most {
			t.Errorf("%d of %s: %v, %d fetched", tt.most, tt.mediaType, err, fetched)
		}
		fetched = 0
		if _, err := Build(draft(tt.most+1), time.Now(), data); !errors.Is(err, ErrTooManyFiles) || fetched != 0 {
			t.Errorf("%d of %s: %v, %d fetched", tt.most+1, tt.mediaType, err, fetched)
		}
	}
}

func TestRead(t *testing.T) {
	header := []byte("From: Bob <bob@example.test>\r\nReply-To: lists@example.test\r\nTo: alice@example.test\r\nSubject: Re: Plans\r\nMessage-ID: <m2@example.test>\r\nReferences: <m1@example.test>\r\n\r\n")
	o, err := Read(header, "", "<p>Hello <b>there</b></p><p>Second</p>", nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.Text != "Hello there\nSecond" || o.ReplyTo[0].Email != "lists@example.test" || o.MessageID != "m2@example.test" || o.References[0] != "m1@example.test" {
		t.Errorf("got %+v", o)
	}
}

// A line that is no field, and what continues it, does not keep a message from being answered.
func TestReadLeavesOutBrokenHeaderLines(t *testing.T) {
	header := "From bob@example.test Mon Nov 16\r\nFrom: bob@example.test\r\nno field\r\n continued\r\nSubject: Plans\r\n for lunch\r\n\r\n"
	o, err := Read([]byte(header), "Hi", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.From) != 1 || o.From[0].Email != "bob@example.test" || o.Subject != "Plans for lunch" || o.Text != "Hi" {
		t.Errorf("got %+v", o)
	}
}

// A browser gives a saved web page a multipart type. Written with it, the file would be lost.
func TestBuildKeepsMultipartTypedFile(t *testing.T) {
	for _, mediaType := range []string{"multipart/related", "Multipart/Mixed; boundary=x"} {
		d := draft()
		content := "--x\r\nContent-Type: text/html\r\n\r\n<p>Saved</p>\r\n--x--\r\n"
		d.Attachments = []Attachment{{Name: "page.mhtml", Type: mediaType, Data: []byte(content)}}
		raw, err := Build(d, when, nil)
		if err != nil {
			t.Fatal(err)
		}
		o := readBack(t, raw, "Drafts", 1)
		if len(o.Attachments) != 1 || o.Attachments[0].Name != "page.mhtml" || o.Attachments[0].Type != "application/octet-stream" || o.Attachments[0].Size != int64(len(content)) {
			t.Errorf("%s: %+v", mediaType, o.Attachments)
		}
	}
}

// ParseHeader keeps the Message-ID whole, however long.
func TestParseHeader(t *testing.T) {
	id := strings.Repeat("x", 300) + "@example.test"
	header := "From: Bob <bob@example.test>\r\nTo: alice@example.test\r\nSubject: =?utf-8?q?Caf=C3=A9?=\r\n" +
		"Message-ID: <" + id + ">\r\nIn-Reply-To: <m1@example.test>\r\n\r\n"
	o, err := ParseHeader([]byte(header))
	if err != nil {
		t.Fatal(err)
	}
	if o.Subject != "Café" || o.MessageID != id || o.References[0] != "m1@example.test" || o.From[0].Email != "bob@example.test" || o.Text != "" {
		t.Errorf("got %+v", o)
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
	if o := readBack(t, raw, "Drafts", 1); len(o.Attachments) != 1 || o.Attachments[0].Name != "a b.txt" {
		t.Errorf("got %+v", o)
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
	got := FromDraft(readBack(t, raw, "Drafts", 3), 3)
	if got.HTML != `<p>Hi <b>Bob</b></p><div data-signature=""><p>Alice</p></div>` {
		t.Errorf("html %q", got.HTML)
	}
	if strings.TrimSpace(got.Text) != "Hi Bob\nAlice" {
		t.Errorf("text %q", got.Text)
	}
}

func TestReadKeepsBccAfterAnMboxLine(t *testing.T) {
	o, err := Read([]byte("From alice Mon Jan  1 00:00:00 2026\r\nBcc : carol@example.test\r\nSubject: x\r\n\r\n"), "", "", nil)
	if err != nil || len(o.Bcc) != 1 {
		t.Errorf("%+v, %v", o, err)
	}
}

// The composer hides an image the body shows, and drops it once the body does not: every other
// file with a Content-ID is listed.
func TestDraftListsFilesTheBodyDoesNotShow(t *testing.T) {
	file := func(part, id string) Attachment { return Attachment{Part: part, Inline: true, ContentID: id} }
	o, err := Read([]byte("From: alice@example.test\r\n\r\n"), "",
		`<p>cid:text</p><img src="cid:shown"><img src="cid:a&amp;b"><img src="cid:c%40d">`,
		[]Attachment{file("2", "shown"), file("3", "show"), file("4", "text"), file("5", "shown"), file("6", "a&b"), file("7", "c@d")})
	if err != nil {
		t.Fatal(err)
	}
	var inline []string
	for _, a := range FromDraft(o, 1).Attachments {
		if a.Inline {
			inline = append(inline, a.Part)
		}
	}
	if !slices.Equal(inline, []string{"2", "6", "7"}) {
		t.Errorf("inline parts %v", inline)
	}
}

// A draft is whatever sits in the Drafts folder, so its HTML is cleaned before the editor loads it.
func TestDraftHTMLIsSanitised(t *testing.T) {
	o, err := Read([]byte("From: alice@example.test\r\n\r\n"), "",
		"<html><body><p>Hi</p><img src=x onerror=alert(1)><script>alert(1)</script></body></html>", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := FromDraft(o, 1)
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
	o := readBack(t, raw, "Drafts", 1)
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
