package mail

import (
	"bytes"
	"cmp"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
)

// Original is a message as a reply, a forward or an opened draft needs it. The server takes it
// apart, here as when a file is fetched by its part number, so a name and its content cannot come
// from different parts.
type Original struct {
	Header []byte
	Text   string // of the plain part that is the message, or a version of it
	HTML   string // the same of the HTML part
	Files  []OriginalFile
}

// OriginalFile is a part to carry along.
type OriginalFile struct {
	Part, Name, Type string
	Size             int64 // of the file itself, a few bytes off at most when it is base64
	Inline           bool  // an image, or another part, that the body may show by its ContentID
	ContentID        string
}

// maxOriginalText is the most of the text and of the HTML part an Original holds.
const maxOriginalText = 8 << 20

// FetchedOriginal is a message as fetched, to be read once the connection is free.
type FetchedOriginal struct {
	structure  imap.BodyStructure
	header     []byte
	text, html []byte // of the parts originalParts picks, as encoded, up to maxOriginalText each
	message    []byte // all of it, or nil when only a reply needs it
	unclear    bool   // it was to be fetched whole, but has no structure to check it against
}

// FetchOriginal fetches message uid in folder. With whole, for a copy that must hold every file,
// Read checks the message against the server's structure; without one it is not fetched.
func (c *Conn) FetchOriginal(folder string, uid imap.UID, whole bool) (*FetchedOriginal, error) {
	bs, err := c.structure(folder, uid)
	if err != nil {
		return nil, err
	}
	if whole && bs == nil {
		return &FetchedOriginal{unclear: true}, nil // not an error here, where one costs the connection
	}
	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true, Partial: &imap.SectionPartial{Size: maxFilteredHeader}}
	message := &imap.FetchItemBodySection{Peek: true}
	sections := []*imap.FetchItemBodySection{header}
	_, text, html := originalParts(bs)
	for _, p := range []*partAt{text, html} {
		if p != nil {
			sections = append(sections, section(p.path, maxOriginalText))
		}
	}
	if whole {
		sections = append(sections, message)
	}
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: sections}).Collect()
	if err != nil {
		return nil, err
	}
	if len(bufs) == 0 {
		return nil, ErrNotFound
	}
	raw := func(p *partAt) []byte {
		if p == nil {
			return nil
		}
		return bufs[0].FindBodySection(section(p.path, maxOriginalText))
	}
	f := &FetchedOriginal{structure: bs, header: bufs[0].FindBodySection(header), text: raw(text), html: raw(html)}
	if whole {
		if f.message = bufs[0].FindBodySection(message); f.message == nil {
			return nil, ErrNotFound
		}
	}
	return f, nil
}

// Read takes the message apart as the server's structure says. Of one fetched whole it reports
// ErrUnclear when the structure does not account for all of it. Of a header over 1 MiB, a reply
// gets the start. A draft that is saved again replaces the message, so of a draft all text has to
// be readable, too; otherwise it is shown up to a fault in its encoding.
func (f *FetchedOriginal) Read(draft bool) (*Original, error) {
	if f.unclear {
		return nil, ErrUnclear
	}
	whole := f.message != nil
	o := &Original{Header: f.header}
	if len(o.Header) == maxFilteredHeader {
		if whole {
			return nil, ErrUnclear // the recipients of a draft may be in what is cut off
		}
		o.Header = o.Header[:bytes.LastIndexByte(o.Header, '\n')+1]
	}

	if f.structure == nil {
		o.Text = UnreadableText
	}
	parts, text, html := originalParts(f.structure)
	var shown []*imap.BodyStructureSinglePart // the texts that are no files
	for _, t := range []struct {
		part *partAt
		raw  []byte
		to   *string
	}{{text, f.text, &o.Text}, {html, f.html, &o.HTML}} {
		if t.part == nil {
			continue
		}
		if whole && len(t.raw) != min(int(t.part.part.Size), maxOriginalText) {
			return nil, ErrUnclear
		}
		s, fault := decodeText(t.raw, t.part.part)
		if fault && whole && holdsContentField(t.raw) {
			return nil, ErrUnclear // what the text leaves out from the fault on may be a file
		}
		s, cut := cutText(s, maxOriginalText)
		if !cut && int64(t.part.part.Size) <= maxOriginalText && hasName(t.part) == 0 {
			if draft && (fault || !readable(t.raw, t.part.part)) {
				return nil, ErrUnclear
			}
			shown = append(shown, t.part.part)
		}
		*t.to = strings.ReplaceAll(s, "\r\n", "\n")
	}

	// A plain version that names more fields of a part than the HTML beside it may hold a file's
	// source. A draft that is saved again gets a new plain version, so this one is only a file. HTML
	// that names as many defeats this; no mail reader lists such a source as a file, either.
	if whole && html != nil && text != nil && len(partField.FindAllString(o.Text, -1)) > len(partField.FindAllString(o.HTML, -1)) {
		shown = slices.DeleteFunc(shown, func(p *imap.BodyStructureSinglePart) bool { return p == text.part })
		o.Text = ""
	}

	var names map[*imap.BodyStructureSinglePart]string
	if whole {
		// A text is shown up to a fault in its encoding, so only a file has to be free of them.
		var err error
		if names, err = fits(f.message, f.structure, shown...); err != nil {
			return nil, err
		}
	}
	for _, p := range parts {
		// A text longer than is shown is a file, too, and so is one with a file name: as a text it
		// keeps neither its name nor its bytes.
		if slices.Contains(shown, p.part) {
			continue
		}
		a := attachmentOf(*p, "attachment")
		file := OriginalFile{Part: a.Part, Name: a.Name, Type: a.Type, Size: decodedSize(p.part)}
		// The server cuts some names short, and reads some that Go does not: the longer is whole.
		if name := names[p.part]; name != "" && utf8.RuneCountInString(name) >= utf8.RuneCountInString(p.part.Filename()) {
			file.Name = name
		}
		if id := strings.Trim(p.part.ID, "<> "); id != "" && !isAttachment(p.part) {
			file.Inline, file.ContentID = true, id
		}
		o.Files = append(o.Files, file)
	}
	return o, nil
}

// originalParts lists the parts of a message, but for empty text, and picks its text and HTML. The
// first text of either kind is the message itself, one without a name before one with, and a text
// of the other kind is another version of it only within one multipart/alternative, and not when it
// alone has a name. Any other text is a file: it says something the message does not.
func originalParts(bs imap.BodyStructure) (parts []*partAt, text, html *partAt) {
	if bs == nil {
		return nil, nil, nil
	}
	var texts []*partAt
	bs.Walk(func(path []int, s imap.BodyStructure) bool {
		single, ok := s.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		p := &partAt{path: slices.Clone(path), part: single}
		if isText(p.part) && !isAttachment(single) && single.Size == 0 && single.Filename() == "" {
			return true // nothing to show or to carry
		}
		parts = append(parts, p)
		if isText(p.part) && !isAttachment(single) && single.Size > 0 {
			texts = append(texts, p)
		}
		return false // the parts of an attached message belong to it
	})
	slices.SortStableFunc(texts, func(a, b *partAt) int { return cmp.Compare(hasName(a), hasName(b)) })
	var body, other *partAt
	for _, p := range texts {
		switch {
		case body == nil:
			body = p
		case other == nil && hasName(p) == hasName(body) && !strings.EqualFold(p.part.Subtype, body.part.Subtype) && inAlternative(bs, body.path, p.path):
			other = p
		}
	}
	text, html = body, other
	if body != nil && strings.EqualFold(body.part.Subtype, "html") {
		text, html = other, body
	}
	return parts, text, html
}

// readable reports whether every character of a text can be told in its charset.
func readable(raw []byte, part *imap.BodyStructureSinglePart) bool {
	switch strings.ToLower(part.Params["charset"]) {
	case "", "us-ascii", "utf-8":
		decoded, _ := io.ReadAll(decoder(bytes.NewReader(raw), part.Encoding))
		return utf8.Valid(decoded)
	}
	s, _ := decodeText(raw, part)
	return !strings.Contains(s, "\uFFFD")
}

func isText(p *imap.BodyStructureSinglePart) bool {
	return strings.EqualFold(p.MediaType(), "text/plain") || strings.EqualFold(p.MediaType(), "text/html")
}

// hasName is 1 for a part with a file name, else 0.
func hasName(p *partAt) int { return min(1, len(p.part.Filename())) }

// inAlternative reports whether the parts at two paths are, or are within, different versions of
// one multipart/alternative.
func inAlternative(bs imap.BodyStructure, a, b []int) bool {
	for i := range min(len(a), len(b)) {
		m, ok := bs.(*imap.BodyStructureMultiPart)
		if !ok {
			return false
		}
		if a[i] != b[i] {
			return strings.EqualFold(m.Subtype, "alternative")
		}
		bs = m.Children[a[i]-1]
	}
	return false
}

// decodedSize is how large a part is once decoded, as far as its encoded size tells: exact to two
// bytes for base64 in lines of 76 characters, which is how mail is written.
func decodedSize(p *imap.BodyStructureSinglePart) int64 {
	size := int64(p.Size)
	if !strings.EqualFold(p.Encoding, "base64") {
		return size
	}
	return (size - size/78*2) / 4 * 3
}

// structure selects folder and reads the server's structure of uid. It reports ErrNotFound when
// the message is gone.
func (c *Conn) structure(folder string, uid imap.UID) (imap.BodyStructure, error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	// A structure holds the envelope of every attached message, as much as a batch of
	// headlines may cost, so it is read under the same weight (see headerReading).
	release, err := c.weigh(maxStructureCost)
	if err != nil {
		return nil, err
	}
	defer release()
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
	if err != nil {
		return nil, err
	}
	if len(bufs) == 0 {
		return nil, ErrNotFound
	}
	return bufs[0].BodyStructure, nil
}
