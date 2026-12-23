package mail

import (
	"bytes"
	"cmp"
	"io"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Original is a message as a reply, a forward or an opened draft needs it. The server takes it
// apart, here as when a file is fetched by its part number, so a name and its content cannot come
// from different parts.
type Original struct {
	Header []byte
	Text   string // the first text/plain part that is not a file, or ""
	HTML   string // the first text/html part that is not a file, or ""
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

// Original reads message uid in folder. With whole, for a copy that must hold every file, it
// reports ErrUnclear when the server's structure does not account for all of the message. Of a
// header over 1 MiB, a reply gets the start.
func (c *Conn) Original(folder string, uid imap.UID, whole bool) (*Original, error) {
	bs, err := c.structure(folder, uid)
	if err != nil {
		return nil, err
	}
	o, text, html := originalParts(bs)

	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true, Partial: &imap.SectionPartial{Size: maxFilteredHeader}}
	sections := []*imap.FetchItemBodySection{header}
	for _, p := range []*partAt{text, html} {
		if p != nil {
			sections = append(sections, section(p.path, maxOriginalText))
		}
	}
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: sections}).Collect()
	if err != nil {
		return nil, err
	}
	if len(bufs) == 0 {
		return nil, ErrNotFound
	}
	o.Header = bufs[0].FindBodySection(header)
	if len(o.Header) == maxFilteredHeader {
		if whole {
			return nil, ErrUnclear // the recipients of a draft may be in what is cut off
		}
		o.Header = o.Header[:bytes.LastIndexByte(o.Header, '\n')+1]
	}
	read := func(p *partAt) string {
		if p == nil {
			return ""
		}
		raw := bufs[0].FindBodySection(section(p.path, maxOriginalText))
		s, fault := decodeText(raw, p.part)
		if fault && whole && holdsContentField(raw) {
			err = ErrUnclear // what the text leaves out from the fault on may be a file
		}
		return strings.ReplaceAll(s, "\r\n", "\n")
	}
	o.Text, o.HTML = read(text), read(html)
	if err != nil {
		return nil, err
	}

	if whole {
		err := c.stream(uid, &imap.FetchItemBodySection{Peek: true}, func(r io.Reader) error { return fits(r, bs) })
		if err != nil {
			return nil, err
		}
	}
	return o, nil
}

// originalParts lists the files of a message and picks its text and HTML parts.
func originalParts(bs imap.BodyStructure) (o *Original, text, html *partAt) {
	o = &Original{}
	if bs == nil {
		return o, nil, nil
	}
	bs.Walk(func(path []int, s imap.BodyStructure) bool {
		single, ok := s.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		p := &partAt{path: slices.Clone(path), part: single}
		a := attachmentOf(*p, "attachment")
		var body **partAt
		switch {
		case isAttachment(single):
		case a.Type == "text/plain":
			body = &text
		case a.Type == "text/html":
			body = &html
		}
		if body != nil && *body == nil {
			if single.Size == 0 {
				return true // a later one may hold the text
			}
			*body = p
			if int64(single.Size) <= maxOriginalText {
				return true
			}
			// Longer than is read, so it is a file, too: nothing of it is lost.
		}
		f := OriginalFile{Part: a.Part, Name: a.Name, Type: a.Type, Size: decodedSize(single)}
		if id := strings.Trim(single.ID, "<> "); id != "" && !isAttachment(single) {
			f.Inline, f.ContentID = true, id
		}
		o.Files = append(o.Files, f)
		return false // the parts of an attached message belong to it
	})
	return o, text, html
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

// stream hands one section of uid, in the open folder, to read as it arrives.
func (c *Conn) stream(uid imap.UID, section *imap.FetchItemBodySection, read func(io.Reader) error) error {
	cmd := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	defer cmd.Close()
	msg := cmd.Next()
	if msg == nil {
		return cmp.Or(cmd.Close(), ErrNotFound)
	}
	for item := msg.Next(); item != nil; item = msg.Next() {
		if data, ok := item.(imapclient.FetchItemDataBodySection); ok {
			var r io.Reader = bytes.NewReader(nil)
			if data.Literal != nil {
				r = data.Literal
			}
			if err := read(r); err != nil {
				return err
			}
			return cmd.Close()
		}
	}
	return ErrNotFound
}
