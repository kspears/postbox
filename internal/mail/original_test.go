package mail

import (
	"bytes"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
)

func named(typ, subtype, name string, size uint32) *imap.BodyStructureSinglePart {
	return single(typ, subtype, disposition("attachment", name), sized(size))
}

func sized(n uint32) func(*imap.BodyStructureSinglePart) {
	return func(p *imap.BodyStructureSinglePart) { p.Size = n }
}

func TestOriginalParts(t *testing.T) {
	text, html := single("text", "plain", sized(10)), single("text", "html", sized(20))
	rfc822 := single("message", "rfc822", sized(9))
	rfc822.MessageRFC822 = &imap.BodyStructureMessageRFC822{BodyStructure: multi("mixed", single("text", "html", sized(5)), named("application", "pdf", "inner.pdf", 5))}
	namedText := single("text", "plain", sized(4))
	namedText.Params["name"] = "note.txt"
	namedHTML := single("text", "html", sized(4), disposition("inline", "page.html"))
	emptyNamed := single("text", "plain", disposition("inline", "empty.txt"))
	csv := single("text", "csv", sized(4))
	csv.Params["name"] = "t.csv"
	for name, tt := range map[string]struct {
		bs         imap.BodyStructure
		text, html string // part numbers
		files      string // number, name and type of each; "~" and the Content-ID when the body may show it
	}{
		"one text part":              {text, "1", "", ""},
		"text and html":              {multi("alternative", text, html), "1", "2", ""},
		"files":                      {multi("mixed", text, named("application", "pdf", "a.pdf", 1), named("text", "plain", "b.txt", 1)), "1", "", "2 a.pdf application/pdf, 3 b.txt text/plain"},
		"an attached message":        {multi("mixed", text, rfc822, named("application", "pdf", "a.pdf", 1)), "1", "", "2 attachment message/rfc822, 3 a.pdf application/pdf"},
		"an image of the body":       {multi("related", html, single("image", "png", withID("x"), sized(3))), "", "1", "2 attachment image/png ~x"},
		"an attached image":          {multi("mixed", html, single("image", "png", withID("x"), disposition("attachment", "x.png"))), "", "1", "2 x.png image/png"},
		"a second text":              {multi("mixed", text, single("text", "plain", sized(3))), "1", "", "2 attachment text/plain"},
		"an empty text comes first":  {multi("mixed", single("text", "plain"), text), "2", "", ""},
		"a named text is the body":   {multi("mixed", namedText, csv), "1", "", "1 note.txt text/plain, 2 t.csv text/csv"},
		"a named text beside HTML":   {multi("mixed", html, namedText), "", "1", "2 note.txt text/plain"},
		"a named text before HTML":   {multi("mixed", namedText, html), "", "2", "1 note.txt text/plain"},
		"named HTML beside text":     {multi("mixed", text, namedHTML), "1", "", "2 page.html text/html"},
		"HTML with a text footer":    {multi("mixed", html, text), "", "1", "2 attachment text/plain"},
		"text, then HTML":            {multi("mixed", text, html), "1", "", "2 attachment text/html"},
		"versions with an image":     {multi("alternative", text, multi("related", html, single("image", "png", withID("x"), sized(3)))), "1", "2.1", "2.2 attachment image/png ~x"},
		"versions with named texts":  {multi("mixed", multi("alternative", text, multi("mixed", namedHTML, html)), namedText), "1.1", "1.2.2", "1.2.1 page.html text/html, 2 note.txt text/plain"},
		"a version with a footer":    {multi("alternative", namedText, multi("mixed", html, text)), "", "2.1", "1 note.txt text/plain, 2.2 attachment text/plain"},
		"named versions":             {multi("alternative", namedText, namedHTML), "1", "2", "1 note.txt text/plain, 2 page.html text/html"},
		"versions apart":             {multi("mixed", multi("alternative", text), multi("alternative", html)), "1.1", "", "2.1 attachment text/html"},
		"an empty named text":        {multi("mixed", text, emptyNamed), "1", "", "2 empty.txt text/plain"},
		"a calendar":                 {multi("alternative", text, single("text", "calendar", sized(3))), "1", "", "2 attachment text/calendar"},
		"one file is all":            {named("application", "pdf", "a.pdf", 1), "", "", "1 a.pdf application/pdf"},
		"a text longer than is read": {multi("mixed", single("text", "plain", sized(maxOriginalText+1))), "1", "", "1 attachment text/plain"},
		"nested":                     {multi("mixed", multi("alternative", text, html), multi("mixed", named("image", "gif", "g.gif", 1))), "1.1", "1.2", "2.1 g.gif image/gif"},
		"no structure":               {nil, "", "", ""},
	} {
		_, gotText, gotHTML := originalParts(tt.bs)
		o, err := (&FetchedOriginal{structure: tt.bs}).Read(false)
		if err != nil {
			t.Fatal(name, err)
		}
		number := func(p *partAt) string {
			if p == nil {
				return ""
			}
			return partName(p.path)
		}
		var files []string
		for _, f := range o.Files {
			s := f.Part + " " + f.Name + " " + f.Type
			if f.Inline {
				s += " ~" + f.ContentID
			}
			files = append(files, s)
		}
		if number(gotText) != tt.text || number(gotHTML) != tt.html || strings.Join(files, ", ") != tt.files {
			t.Errorf("%s: text %q, html %q, files %q", name, number(gotText), number(gotHTML), strings.Join(files, ", "))
		}
	}
}

// A text that grows past the limit when its charset is decoded is cut, and is a file as well.
func TestReadBoundsDecodedText(t *testing.T) {
	p := single("text", "plain", sized(maxOriginalText))
	p.Params = map[string]string{"charset": "iso-8859-1"}
	o, err := (&FetchedOriginal{structure: p, text: bytes.Repeat([]byte{0xe9}, maxOriginalText)}).Read(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Text) != maxOriginalText || !utf8.ValidString(o.Text) || len(o.Files) != 1 {
		t.Errorf("%d bytes of text, files %v", len(o.Text), o.Files)
	}
}

func TestDecodedSize(t *testing.T) {
	for n := range 400 {
		encoded := (n + 2) / 3 * 4
		if encoded > 0 {
			encoded += (encoded - 1) / 76 * 2
		}
		got := decodedSize(&imap.BodyStructureSinglePart{Encoding: "BASE64", Size: uint32(encoded)})
		if got < int64(n) || got > int64(n)+2 {
			t.Fatalf("%d bytes: %d", n, got)
		}
	}
	if got := decodedSize(&imap.BodyStructureSinglePart{Encoding: "7bit", Size: 80}); got != 80 {
		t.Errorf("7bit: %d", got)
	}
}

// boundary is a multipart's structure with its boundary.
func boundary(b string, children ...imap.BodyStructure) *imap.BodyStructureMultiPart {
	m := multi("mixed", children...)
	m.Extended = &imap.BodyStructureMultiPartExt{Params: map[string]string{"boundary": b}}
	return m
}

const (
	top   = "Subject: x\r\nMIME-Version: 1.0\r\n"
	mixed = "Content-Type: multipart/mixed; boundary=b\r\n\r\n"
	pdf   = "Content-Type: application/pdf; name=a.pdf\r\n\r\nPDF\r\n"
)

func bytesLong(n uint32) *imap.BodyStructureSinglePart { return single("text", "plain", sized(n)) }
func pdfLong(n uint32) *imap.BodyStructureSinglePart   { return single("application", "pdf", sized(n)) }

func withEncoding(e string) func(*imap.BodyStructureSinglePart) {
	return func(p *imap.BodyStructureSinglePart) { p.Encoding = e }
}

// Each structure is what Dovecot 2.4.5 answers for the message.
func TestFits(t *testing.T) {
	two := boundary("b", bytesLong(2), pdfLong(3))
	for name, tt := range map[string]struct {
		raw string
		bs  imap.BodyStructure
	}{
		"one part":                       {top + "\r\nHello\r\n", bytesLong(7)},
		"a header alone":                 {top, bytesLong(0)},
		"two parts":                      {top + mixed + "--b\r\n\r\nHi\r\n--b\r\n" + pdf + "--b--\r\n", two},
		"text before and after":          {top + mixed + "This is a multi-part message.\r\n----\r\n--b\r\n\r\nHi\r\n--b\r\n" + pdf + "--b--\r\n-- \r\nThe list\r\n______\r\n", two},
		"white space after the lines":    {top + mixed + "--b \r\n\r\nHi\r\n--b\t\r\n" + pdf + "--b-- \r\n", two},
		"no last line":                   {top + mixed + "--b\r\n\r\nHi\r\n--b\r\n" + pdf[:len(pdf)-2], two},
		"the last line twice":            {top + mixed + "--b\r\n\r\nHi\r\n--b\r\n" + pdf + "--b--\r\n--b--\r\n", two},
		"an empty part":                  {top + mixed + "--b\r\n\r\n--b\r\n" + pdf + "--b--", boundary("b", bytesLong(0), pdfLong(3))},
		"dashes in a part":               {top + mixed + "--b\r\n\r\n--c\r\nContent-Type: a/b\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(22), pdfLong(3))},
		"a boundary that starts another": {top + mixed + "--b\r\nContent-Type: multipart/mixed; boundary=bb\r\n\r\n--bb\r\n\r\nHi\r\n--bb--\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", boundary("bb", bytesLong(2)), pdfLong(3))},
		"another that starts with it":    {top + "Content-Type: multipart/mixed; boundary=bb\r\n\r\n--bb\r\n" + mixed + "--b\r\n\r\nHi\r\n--b--\r\n\r\n--bb\r\n" + pdf + "--bb--\r\n", boundary("bb", boundary("b", bytesLong(2)), pdfLong(3))},
		"a comment in the type":          {top + "Content-Type: Multipart/Mixed (note);\r\n boundary=b\r\n\r\n--b\r\n\r\nHi\r\n--b\r\n" + pdf + "--b--\r\n", two},
		"the word boundary in one":       {top + "Content-Type: multipart/mixed; boundary=\"_boundary_1\"\r\n\r\n--_boundary_1\r\n\r\nHi\r\n--_boundary_1--\r\n", boundary("_boundary_1", bytesLong(2))},
		"an mbox line":                   {"From a@example.test Mon\r\n" + top + "\r\nHi", bytesLong(2)},
		"a folded empty line":            {"Subject: a\r\n \r\n b\r\n" + mixed + "--b\r\n\r\nHi\r\n--b--", boundary("b", bytesLong(2))},
		"a disposition":                  {top + "Content-Type: text/html\r\nContent-Disposition: attachment; filename=a.html\r\n\r\nHi", single("text", "html", sized(2), disposition("attachment", "a.html"))},
		"an encoding":                    {top + "Content-Type: application/pdf\r\nContent-Transfer-Encoding: Base64\r\n\r\nSGVs\r\nbG8=\r\n", single("application", "pdf", sized(12), withEncoding("base64"))},
		"a type that is none":            {top + "Content-Type: text\r\n\r\nHi", single("text", "", sized(2))},
		"the last level's multipart":     {top + mixed + "--b\r\nContent-Type: multipart/mixed; boundary=q\r\n\r\n--q--\r\n--b--\r\n", boundary("b", single("application", "octet-stream", sized(5)))},
		"a boundary in sections":         {top + "Content-Type: multipart/mixed; boundary*0=b; boundary*1=cd\r\n\r\n--bcd\r\n\r\nHi\r\n--bcd--\r\n", boundary("bcd", bytesLong(2))},
		"a type the server cannot read":  {top + "Content-Type: application/pdf name=a.pdf\r\n\r\nHi", single("", "", sized(2))},
		"a header below an empty line":   {top + mixed + "--b\r\n\r\n" + pdf + "--b--\r\n", boundary("b", single("text", "plain", sized(uint32(len(pdf)-2))))},
		"a digest":                       {top + mixed + "--b\r\n\r\nContent-Type: text/plain\r\n\r\nHi\r\n--b--\r\n", boundary("b", single("message", "rfc822", sized(30)))},
		"a type twice, the same":         {top + "Content-Type: text/plain\r\nContent-Type: text/plain\r\n\r\nHi", single("text", "plain", sized(2))},
		"a comment before the boundary":  {top + "Content-Type: multipart/mixed;(c)boundary=b\r\n\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"another parameter's boundary":   {top + "Content-Type: multipart/mixed; xboundary=c; boundary=b\r\n\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"a description twice":            {top + "Content-Description: a\r\nContent-Description: b\r\n\r\nHi", bytesLong(2)},
		"boundary= in the boundary":      {top + "Content-Type: multipart/mixed; boundary=\"boundary=1\"\r\n\r\n--boundary=1\r\n\r\nHi\r\n--boundary=1--\r\n", boundary("boundary=1", bytesLong(2))},
		"a long line":                    {top + mixed + "--b\r\n\r\n" + strings.Repeat("x", 100_000) + "\r\n--b--", boundary("b", bytesLong(100_000))},
	} {
		if _, err := fits([]byte(tt.raw), tt.bs); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, tt := range map[string]struct {
		raw string
		bs  imap.BodyStructure
	}{
		"parts in a type it cannot":                  {top + "Content-Type: multipart/mixed boundary=b\r\n\r\nHi", single("", "", sized(2))},
		"a type twice":                               {top + "Content-Type: text/plain\r\nContent-Type: text/html\r\n\r\nHi", single("text", "plain", sized(2))},
		"a boundary twice":                           {top + "Content-Type: multipart/mixed; boundary=b; boundary=c\r\n\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"a section of one twice":                     {top + "Content-Type: multipart/mixed; boundary*0=b; boundary*0=c\r\n\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"an encoding no one undoes":                  {top + "Content-Transfer-Encoding: x-uuencode\r\n\r\nHi", single("application", "octet-stream", sized(2), withEncoding("x-uuencode"))},
		"a line that starts as the boundary":         {top + mixed + "--b\r\n\r\nHi\r\n--bee\r\nx\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(2), bytesLong(0), pdfLong(3))},
		"more after the boundary":                    {top + mixed + "--b\r\n\r\nHi\r\n--b x\r\n" + pdf + "--b--\r\n", two},
		"a file after the last line":                 {top + mixed + "--b\r\n\r\nHi\r\n--b--\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(2))},
		"a file after it, by another":                {top + mixed + "--b\r\n\r\nHi\r\n--b--\r\n--x\r\n" + pdf, boundary("b", bytesLong(2))},
		"a file before the first":                    {top + mixed + "--x\r\n" + pdf + "--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"a file after a carriage return":             {top + mixed + "x\r--b\r" + strings.ReplaceAll(pdf, "\r\n", "\r") + "\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"the same inside a part":                     {top + mixed + "--b\r\n\r\nHi\r--b\r\r\n--b--\r\n", boundary("b", bytesLong(7))},
		"no empty line after a part's header":        {top + mixed + "--b\r\nContent-Type: application/pdf\r\nUERG\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", pdfLong(0), pdfLong(3))},
		"a space on it":                              {top + mixed + "--b\r\nContent-Type: application/pdf\r\n \r\nUERG\r\n--b--\r\n", boundary("b", pdfLong(0))},
		"a line in the header that is no field":      {top + mixed + "--b\r\njunk\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"two types":                                  {top + mixed + "--b\r\nContent-Type: text/plain\r\nContent-Type: multipart/mixed; boundary=q\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"two types of the message":                   {top + "Content-Type: text/plain\r\n" + mixed + "--b\r\n" + pdf + "--b--", bytesLong(56)},
		"a space before the colon":                   {top + mixed + "--b\r\nContent-Type : text/plain\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"two boundaries":                             {top + "Content-Type: multipart/mixed; boundary=b; boundary=x\r\n\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"no boundary":                                {top + "Content-Type: multipart/mixed\r\n\r\n--b\r\n" + pdf + "--b--\r\n", multi("mixed", bytesLong(0))},
		"another boundary":                           {top + mixed + "--c\r\n" + pdf + "--c--\r\n", boundary("b", bytesLong(0))},
		"a part hidden after no parts":               {top + mixed + "--b--\r\n--b\r\n" + pdf, boundary("b", bytesLong(0))},
		"the last level's part emptied":              {top + mixed + "--b\r\n" + mixed + "--b\r\n" + pdf + "--b--\r\n--b--\r\n", boundary("b", bytesLong(0))},
		"an attached message with the same boundary": {top + mixed + "--b\r\nContent-Type: message/rfc822\r\n\r\n" + mixed + "--b\r\n\r\nx\r\n--b--", boundary("b", bytesLong(56))},
		"a size too large":                           {top + "\r\nHi", bytesLong(3)},
		"a size too small":                           {top + "\r\nHi", bytesLong(1)},
		"a part too few":                             {top + mixed + "--b\r\n\r\nHi\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(2))},
		"a part too many":                            {top + mixed + "--b\r\n\r\nHi\r\n--b--\r\n", two},
		"a carriage return after the boundary":       {top + mixed + "--b\rContent-Type: multipart/mixed; boundary=q\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"one after the last":                         {top + mixed + "--b\r\n\r\nHi\r\n--b--\rContent-Type: application/pdf\r\n\r\nPDF", boundary("b", bytesLong(2))},
		"a type the server left out":                 {top + mixed + "--b\r\nContent-Type: multipart/mixed; boundary=q\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"a disposition it left out":                  {top + "Content-Type: text/html\r\nContent-Disposition: attachment\r\n\r\nHi", single("text", "html", sized(2))},
		"an encoding it left out":                    {top + "Content-Transfer-Encoding: base64\r\n\r\nSGk=", bytesLong(4)},
		"an encoding it does not know":               {top + "Content-Transfer-Encoding: base64;\r\n\r\nSGk=", single("text", "plain", sized(4), withEncoding("base64;"))},
		"a long header":                              {top + mixed + "--b\r\n" + strings.Repeat("X-A: b\r\n", 200_000) + "\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"a long line in a header":                    {top + mixed + "--b\r\nX-A: " + strings.Repeat("b", 2<<20) + "\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"base64 cut short":                           {top + "Content-Transfer-Encoding: base64\r\n\r\nSGk", single("text", "plain", sized(3), withEncoding("base64"))},
		"base64 with other text in it":               {top + "Content-Transfer-Encoding: base64\r\n\r\nSGk=\r\n-- \r\n", single("text", "plain", sized(11), withEncoding("base64"))},
		"base64 that goes on":                        {top + "Content-Transfer-Encoding: base64\r\n\r\nSGk=\r\nSGk=", single("text", "plain", sized(10), withEncoding("base64"))},
		"no structure":                               {top + "\r\nHi", nil},
	} {
		if _, err := fits([]byte(tt.raw), tt.bs); !errors.Is(err, ErrUnclear) {
			t.Errorf("%s: %v, want ErrUnclear", name, err)
		}
	}
}

// Text is shown up to a fault, so its encoding may have one: a mailing list's footer, say.
func TestFitsAllowsFaultsInText(t *testing.T) {
	text := single("text", "plain", sized(11), withEncoding("base64"))
	if _, err := fits([]byte(top+"Content-Transfer-Encoding: base64\r\n\r\nSGk=\r\n-- \r\n"), text, text); err != nil {
		t.Error(err)
	}
}

// The names of files are read from their own headers, as mail in the wild needs it.
func TestReadNamesFiles(t *testing.T) {
	header := func(fields string) string { return "--b\r\n" + fields + "\r\n\r\nHi\r\n" }
	raw := top + mixed +
		header("Content-Type: application/pdf; name=\"my file.pdf\"\r\nContent-Disposition: attachment; filename=my file.pdf") +
		header("Content-Type: pdf; name=a.pdf") +
		header("Content-Type: application/pdf\r\nContent-Disposition: attachment;\r\n filename=\"resume.pdf\"; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf") +
		header("Content-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"=?utf-8?B?w6kucGRm?=\"") +
		header("Content-Type: application/pdf\r\nContent-Disposition: attachment; filename*0*=iso-8859-1''r%E9; filename*1=\"sume.pdf\"") +
		header("Content-Type: text/plain; charset=iso-8859-1; name=n.txt\r\nContent-Disposition: attachment") + "--b--\r\n"
	note := single("text", "plain", sized(2), disposition("attachment", ""))
	note.Params = map[string]string{"charset": "iso-8859-1", "name": "n.txt"}
	bs := boundary("b", single("application", "pdf", sized(2), disposition("attachment", "my")), single("", "", sized(2)),
		single("application", "pdf", sized(2), disposition("attachment", "resume.pdf")),
		single("application", "pdf", sized(2), disposition("attachment", "é.pdf")),
		single("application", "pdf", sized(2), disposition("attachment", "résume.pdf")), note)
	o, err := (&FetchedOriginal{structure: bs, message: []byte(raw)}).Read(true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range o.Files {
		got = append(got, f.Name+" "+f.Type)
	}
	want := []string{"my file.pdf application/pdf", "a.pdf", "résumé.pdf application/pdf",
		"é.pdf application/pdf", "résume.pdf application/pdf", "n.txt text/plain"}
	if got[1] = got[1][:min(len(got[1]), 5)]; !slices.Equal(got, want) {
		t.Errorf("files %q", got)
	}
}

// A text cut at a fault in its encoding is no loss in a reply or a forward, whose original stays.
// A draft would lose the rest when saved, and so would a named text, which is a file.
func TestReadTextWithAFault(t *testing.T) {
	const text = "First\r\n\x0c\r\nsecond"
	raw := []byte(top + "Content-Transfer-Encoding: quoted-printable\r\n\r\n" + text)
	plain := single("text", "plain", sized(uint32(len(text))), withEncoding("quoted-printable"))
	named := single("text", "plain", sized(uint32(len(text))), withEncoding("quoted-printable"))
	named.Params["name"] = "n.txt"
	latin, latinRaw := single("text", "plain", sized(4)), []byte(top+"\r\ncaf\xe9")
	namedLatin, namedRaw := single("text", "plain", sized(4)), []byte(top+"Content-Type: text/plain; name=n.txt\r\n\r\ncaf\xe9")
	namedLatin.Params["name"] = "n.txt"
	plainUTF8, utf8Raw := single("text", "plain", sized(5)), []byte(top+"\r\na\uFFFDb")
	for name, tt := range map[string]struct {
		part    *imap.BodyStructureSinglePart
		text    string
		message []byte
		draft   bool
		want    error
	}{
		"a reply":             {plain, text, nil, false, nil},
		"a forward":           {plain, text, raw, false, nil},
		"a draft":             {plain, text, raw, true, ErrUnclear},
		"a named text":        {named, text, raw, false, ErrUnclear},
		"a text cut short":    {plain, text[:5], raw, false, ErrUnclear},
		"a text not received": {plain, "", raw, false, ErrUnclear},
		"another charset":     {latin, "caf\xe9", latinRaw, true, ErrUnclear},
		"its own U+FFFD":      {plainUTF8, "a\uFFFDb", utf8Raw, true, nil},
		"a named one":         {namedLatin, "caf\xe9", namedRaw, true, nil},
		"it in a forward":     {latin, "caf\xe9", latinRaw, false, nil},
	} {
		if _, err := (&FetchedOriginal{structure: tt.part, text: []byte(tt.text), message: tt.message}).Read(tt.draft); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// However many its lines, a message is checked in a moment and without a copy of it.
// The plain version beside HTML is not shown, so it may not hold what the HTML does not say.
func TestReadCarriesASourceBesideHTML(t *testing.T) {
	source := "Content-Type: application/pdf; name=a.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nUERG"
	for name, tt := range map[string]struct {
		plain, html string
		files       int
	}{
		"another version":     {"Hi", "<p>Hi</p>", 0},
		"a file's source":     {source, "<p>Hi</p>", 1},
		"after another field": {"MIME-Version: 1.0\r\n" + source, "<p>Hi</p>", 1},
		"a quoted one":        {"> " + source, "<p>Hi</p>", 1},
		"both quote it":       {source, "<pre>" + source + "</pre>", 0},
	} {
		for _, htmlFirst := range []bool{false, true} {
			plain, html := single("text", "plain", sized(uint32(len(tt.plain)))), single("text", "html", sized(uint32(len(tt.html))))
			children, raws := []imap.BodyStructure{plain, html}, []string{"\r\n" + tt.plain, "Content-Type: text/html\r\n\r\n" + tt.html}
			if htmlFirst {
				slices.Reverse(children)
				slices.Reverse(raws)
			}
			bs := boundary("b", children...)
			bs.Subtype = "alternative"
			raw := top + "Content-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\n" + raws[0] + "\r\n--b\r\n" + raws[1] + "\r\n--b--\r\n"
			o, err := (&FetchedOriginal{structure: bs, text: []byte(tt.plain), html: []byte(tt.html), message: []byte(raw)}).Read(true)
			if err != nil {
				t.Errorf("%s, HTML first %v: %v", name, htmlFirst, err)
				continue
			}
			if len(o.Files) != tt.files || o.HTML == "" || (o.Text == "") != (tt.files == 1) {
				t.Errorf("%s, HTML first %v: %+v", name, htmlFirst, o)
			}
		}
	}
}

func TestFitsCost(t *testing.T) {
	const size = 30_000_000
	for name, line := range map[string]string{"one line": "x", "empty lines": "\n", "dashes": "-", "starts of a line": "--\n"} {
		raw := []byte(top + mixed + "--b\r\n\r\n" + strings.Repeat(line, size/len(line)) + "\r\n--b--\r\n")
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		started := time.Now()
		if _, err := fits(raw, boundary("b", bytesLong(uint32(size/len(line)*len(line))))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		t.Log(name, time.Since(started))
		runtime.ReadMemStats(&after)
		if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
			t.Errorf("%s: %d bytes allocated", name, got)
		}
	}
}
