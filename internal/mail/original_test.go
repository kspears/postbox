package mail

import (
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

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
		"a named text is the body":   {multi("mixed", namedText, csv), "1", "", "2 t.csv text/csv"},
		"a calendar":                 {multi("alternative", text, single("text", "calendar", sized(3))), "1", "", "2 attachment text/calendar"},
		"one file is all":            {named("application", "pdf", "a.pdf", 1), "", "", "1 a.pdf application/pdf"},
		"a text longer than is read": {multi("mixed", single("text", "plain", sized(maxOriginalText+1))), "1", "", "1 attachment text/plain"},
		"nested":                     {multi("mixed", multi("alternative", text, html), multi("mixed", named("image", "gif", "g.gif", 1))), "1.1", "1.2", "2.1 g.gif image/gif"},
		"no structure":               {nil, "", "", ""},
	} {
		o, gotText, gotHTML := originalParts(tt.bs)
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

// Each structure is what Dovecot 2.4.5 answers for the message.
func TestFits(t *testing.T) {
	two := boundary("b", bytesLong(2), bytesLong(3))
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
		"an empty part":                  {top + mixed + "--b\r\n\r\n--b\r\n" + pdf + "--b--", boundary("b", bytesLong(0), bytesLong(3))},
		"dashes in a part":               {top + mixed + "--b\r\n\r\n--c\r\nContent-Type: a/b\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(22), bytesLong(3))},
		"a boundary that starts another": {top + mixed + "--b\r\nContent-Type: multipart/mixed; boundary=bb\r\n\r\n--bb\r\n\r\nHi\r\n--bb--\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", boundary("bb", bytesLong(2)), bytesLong(3))},
		"another that starts with it":    {top + "Content-Type: multipart/mixed; boundary=bb\r\n\r\n--bb\r\n" + mixed + "--b\r\n\r\nHi\r\n--b--\r\n\r\n--bb\r\n" + pdf + "--bb--\r\n", boundary("bb", boundary("b", bytesLong(2)), bytesLong(3))},
		"a comment in the type":          {top + "Content-Type: Multipart/Mixed (note);\r\n boundary=b\r\n\r\n--b\r\n\r\nHi\r\n--b\r\n" + pdf + "--b--\r\n", two},
		"the word boundary in one":       {top + "Content-Type: multipart/mixed; boundary=\"_boundary_1\"\r\n\r\n--_boundary_1\r\n\r\nHi\r\n--_boundary_1--\r\n", boundary("_boundary_1", bytesLong(2))},
		"an mbox line":                   {"From a@example.test Mon\r\n" + top + "\r\nHi", bytesLong(2)},
		"a folded empty line":            {"Subject: a\r\n \r\n b\r\n" + mixed + "--b\r\n\r\nHi\r\n--b--", boundary("b", bytesLong(2))},
		"a long line":                    {top + mixed + "--b\r\n\r\n" + strings.Repeat("x", 100_000) + "\r\n--b--", boundary("b", bytesLong(100_000))},
	} {
		if err := fits(strings.NewReader(tt.raw), tt.bs); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, tt := range map[string]struct {
		raw string
		bs  imap.BodyStructure
	}{
		"a line that starts as the boundary":         {top + mixed + "--b\r\n\r\nHi\r\n--bee\r\nx\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(2), bytesLong(0), bytesLong(3))},
		"more after the boundary":                    {top + mixed + "--b\r\n\r\nHi\r\n--b x\r\n" + pdf + "--b--\r\n", two},
		"a file after the last line":                 {top + mixed + "--b\r\n\r\nHi\r\n--b--\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(2))},
		"a file after it, by another":                {top + mixed + "--b\r\n\r\nHi\r\n--b--\r\n--x\r\n" + pdf, boundary("b", bytesLong(2))},
		"a file before the first":                    {top + mixed + "--x\r\n" + pdf + "--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"a file after a carriage return":             {top + mixed + "x\r--b\r" + strings.ReplaceAll(pdf, "\r\n", "\r") + "\r\n--b\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"the same inside a part":                     {top + mixed + "--b\r\n\r\nHi\r--b\r\r\n--b--\r\n", boundary("b", bytesLong(7))},
		"no empty line after a part's header":        {top + mixed + "--b\r\nContent-Type: application/pdf\r\nUERG\r\n--b\r\n" + pdf + "--b--\r\n", boundary("b", bytesLong(0), bytesLong(3))},
		"a space on it":                              {top + mixed + "--b\r\nContent-Type: application/pdf\r\n \r\nUERG\r\n--b--\r\n", boundary("b", bytesLong(0))},
		"a line in the header that is no field":      {top + mixed + "--b\r\njunk\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"two types":                                  {top + mixed + "--b\r\nContent-Type: text/html\r\nContent-Type: multipart/mixed; boundary=q\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
		"two types of the message":                   {top + "Content-Type: text/html\r\n" + mixed + "--b\r\n" + pdf + "--b--", bytesLong(56)},
		"a space before the colon":                   {top + mixed + "--b\r\nContent-Type : text/html\r\n\r\nHi\r\n--b--\r\n", boundary("b", bytesLong(2))},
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
		"no structure":                               {top + "\r\nHi", nil},
	} {
		if err := fits(strings.NewReader(tt.raw), tt.bs); !errors.Is(err, ErrUnclear) {
			t.Errorf("%s: %v, want ErrUnclear", name, err)
		}
	}
}

// A connection that fails is not a message that does not fit.
func TestFitsReportsReadErrors(t *testing.T) {
	broken := errors.New("broken")
	raw := top + mixed + "--b\r\n\r\nHi\r\n--b--\r\n"
	for n := range len(raw) {
		r := io.MultiReader(strings.NewReader(raw[:n]), failing{broken})
		if err := fits(r, boundary("b", bytesLong(2))); !errors.Is(err, broken) {
			t.Fatalf("cut after %q: %v", raw[:n], err)
		}
	}
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// A message is not held in memory, however large, long its lines or many its parts.
func TestFitsMemory(t *testing.T) {
	const size = 30_000_000
	for name, line := range map[string]string{"one line": "x", "empty lines": "\n", "starts of a line": "--\n"} {
		r := io.MultiReader(strings.NewReader(top+mixed+"--b\r\n\r\n"), io.LimitReader(repeat(line), size), strings.NewReader("\r\n--b--\r\n"))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := fits(r, boundary("b", bytesLong(size))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		runtime.ReadMemStats(&after)
		if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
			t.Errorf("%s: %d bytes allocated", name, got)
		}
	}
}

type repeat string

func (s repeat) Read(p []byte) (int, error) {
	n := 0
	for n+len(s) <= len(p) {
		n += copy(p[n:], s)
	}
	return n, nil
}
