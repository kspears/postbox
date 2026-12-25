package mail

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/quotedprintable"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"

	"github.com/kspears/postbox/internal/render"
)

// ErrNotFound means the message or conversation asked for is not in the folder (any more).
var ErrNotFound = errors.New("not found")

// Limits on what one message view reads from the server.
const (
	maxBodyBytes   = 4 << 20  // the HTML or text part shown
	maxInlineBytes = 10 << 20 // all embedded images together
)

// UnreadableText stands for the text of a message whose structure could not be read.
const UnreadableText = "[This message could not be read.]"

// Attachment is a part offered for download.
type Attachment struct {
	Part string `json:"part"` // IMAP part number, such as "2" or "1.3"
	Name string `json:"name"`
	Type string `json:"type"`
	Size uint32 `json:"size"` // encoded size, a little larger than the file
}

// Message is one message of an open conversation, without its body.
type Message struct {
	Folder      string       `json:"folder"`
	UID         imap.UID     `json:"uid"`
	From        []Person     `json:"from"`
	To          []Person     `json:"to"`
	Cc          []Person     `json:"cc"`
	Date        time.Time    `json:"date"`
	Subject     string       `json:"subject"`
	Unread      bool         `json:"unread"`
	Flagged     bool         `json:"flagged"`
	HasBody     bool         `json:"hasBody"`
	Attachments []Attachment `json:"attachments"`
	// Flags holds the message's flags and keywords, for the mail MCP server.
	Flags []imap.Flag `json:"-"`
	// FromLeft, ToLeft and CcLeft count the people the pool's PeopleLimit left out of From, To
	// and Cc, for the mail MCP server.
	FromLeft, ToLeft, CcLeft int `json:"-"`
	// Unreadable marks a message whose structure the server refused to give, or gave in a form
	// that could not be parsed: it is shown without a body or attachments.
	Unreadable bool `json:"unreadable,omitempty"`
	// SubjectCut says the header limit cut Subject, for the mail MCP server.
	SubjectCut bool `json:"-"`
	messageID  string
}

// layout is what a message's structure says to show.
type layout struct {
	unreadable  bool  // there is no structure
	body        []int // path of the part to display; nil with bodyPart set means BODY[TEXT]
	bodyPart    *imap.BodyStructureSinglePart
	inline      map[string]partAt // embedded images by Content-ID
	attachments []Attachment
}

type partAt struct {
	path []int
	part *imap.BodyStructureSinglePart
}

var bitmap = map[string]bool{"image/png": true, "image/gif": true, "image/jpeg": true, "image/jpg": true, "image/webp": true, "image/bmp": true}

func plan(bs imap.BodyStructure) layout {
	l := layout{inline: map[string]partAt{}, attachments: []Attachment{}}
	if bs == nil {
		l.unreadable = true
		return l
	}
	_, multi := bs.(*imap.BodyStructureMultiPart)
	var text, html *partAt
	var texts []partAt // every text part not marked as an attachment
	images := map[string]partAt{}
	bs.Walk(func(path []int, s imap.BodyStructure) bool {
		single, ok := s.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		p := partAt{path: slices.Clone(path), part: single}
		mediaType := strings.ToLower(single.MediaType())
		id := strings.Trim(single.ID, "<> ")
		switch {
		case single.MessageRFC822 != nil:
			l.attachments = append(l.attachments, attachmentOf(p, "message.eml"))
			return false // its own parts belong to it, not to this message
		case isAttachment(single):
			l.attachments = append(l.attachments, attachmentOf(p, "attachment"))
		case id != "" && bitmap[mediaType]:
			images[id] = p
		case mediaType == "text/html" || mediaType == "text/plain":
			texts = append(texts, p)
			if mediaType == "text/html" && html == nil {
				html = &texts[len(texts)-1]
			}
			if mediaType == "text/plain" && text == nil {
				text = &texts[len(texts)-1]
			}
		default:
			// Calendars, CSV files and anything else not meant as the message itself.
			l.attachments = append(l.attachments, attachmentOf(p, "attachment"))
		}
		return true
	})
	chosen := cmp.Or(html, text)
	if chosen != nil {
		l.body, l.bodyPart = chosen.path, chosen.part
		if !multi {
			l.body = nil
		}
	}
	// Nothing in the message may be neither shown nor offered: the other text parts (beyond
	// the plain version of the HTML one) and, when the body is plain text and cannot show them,
	// the embedded images are listed as attachments.
	for _, t := range texts {
		alternative := html != nil && text != nil && t.part == text.part
		if (chosen == nil || t.part != chosen.part) && !alternative {
			l.attachments = append(l.attachments, attachmentOf(t, "text.txt"))
		}
	}
	for id, p := range images {
		if html != nil {
			l.inline[id] = p
		} else {
			l.attachments = append(l.attachments, attachmentOf(p, "image"))
		}
	}
	slices.SortFunc(l.attachments, func(a, b Attachment) int { return strings.Compare(a.Part, b.Part) })
	return l
}

func attachmentOf(p partAt, fallback string) Attachment {
	name := p.part.Filename()
	if name == "" {
		name = fallback
	}
	return Attachment{Part: partName(p.path), Name: name, Type: strings.ToLower(p.part.MediaType()), Size: p.part.Size}
}

func partName(path []int) string {
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ".")
}

// section returns the BODY[] section for a part path; nil means the single-part message's text.
func section(path []int, size int64) *imap.FetchItemBodySection {
	s := &imap.FetchItemBodySection{Part: path, Peek: true, Partial: &imap.SectionPartial{Size: size}}
	if len(path) == 0 {
		s.Specifier = imap.PartSpecifierText
	}
	return s
}

// maxConversationReplies bounds the account's own replies a limited Conversation reads from
// Sent: as many as the folder's messages it keeps, so each kept message could have one.
const maxConversationReplies = 100

// Conversation returns the messages of the conversation in folder that contains id, oldest
// first, joined by the account's own replies from sent (the Sent folder's name, or ""). With a
// limit, it keeps the folder's newest limit messages by arrival and says how many older ones
// it left out: one fetch reads the arrival of every message of the thread, and only the kept
// ones have their headers and structure read. Replies from sent are searched for every kept
// message and come in addition, the maxConversationReplies with the highest UIDs (the last put
// in Sent), picked from the confirmed hits (see answering) before any is read; any others are
// left out uncounted. A reply with the Message-ID of a folder's message is kept beside it.
func (c *Conn) Conversation(folder string, id imap.UID, sent string, limit int) (msgs []Message, left int, err error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, 0, err
	}
	threads, err := c.threads()
	if err != nil {
		return nil, 0, err
	}
	i := slices.IndexFunc(threads, func(t []imap.UID) bool { return slices.Contains(t, id) })
	if i < 0 {
		return nil, 0, ErrNotFound
	}
	uids := threads[i]
	if limit > 0 && len(uids) > limit {
		if uids, left, err = c.newest(uids, limit); err != nil {
			return nil, 0, err
		}
	}
	msgs, err = c.messages(folder, uids)
	if err != nil {
		return nil, 0, err
	}

	if sent != "" && sent != folder && len(msgs) > 0 {
		most := 0
		if limit > 0 {
			most = maxConversationReplies
		}
		replies, err := c.repliesIn(sent, msgs, most)
		if err != nil {
			return nil, 0, err
		}
		// Webmail drops a reply whose Message-ID a message of the folder already has, a copy of
		// it filed there. A limited read keeps both: a sender who received the reply knows its
		// Message-ID and could otherwise put a forgery in its place.
		for _, r := range replies {
			if limit > 0 || !slices.ContainsFunc(msgs, func(m Message) bool { return m.messageID != "" && m.messageID == r.messageID }) {
				msgs = append(msgs, r)
			}
		}
	}
	slices.SortStableFunc(msgs, func(a, b Message) int { return a.Date.Compare(b.Date) })
	return msgs, left, nil
}

// newest returns the limit of uids, in the open folder, that arrived last, and how many of
// the rest are still there.
func (c *Conn) newest(uids []imap.UID, limit int) ([]imap.UID, int, error) {
	type arrival struct {
		uid     imap.UID
		arrived time.Time
	}
	var all []arrival
	for chunk := range slices.Chunk(slices.Compact(slices.Sorted(slices.Values(uids))), stampChunk) {
		bufs, err := c.Fetch(imap.UIDSetNum(chunk...), &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
		if err != nil {
			return nil, 0, err
		}
		for _, b := range bufs {
			all = append(all, arrival{b.UID, b.InternalDate})
		}
	}
	slices.SortFunc(all, func(a, b arrival) int {
		return cmp.Or(a.arrived.Compare(b.arrived), cmp.Compare(a.uid, b.uid))
	})
	left := max(0, len(all)-limit)
	out := make([]imap.UID, 0, limit)
	for _, a := range all[left:] {
		out = append(out, a.uid)
	}
	return out, left, nil
}

// messages fetches the headers and structure of uids in the open folder, in batches (see
// headlines), in the order of their UIDs.
func (c *Conn) messages(folder string, uids []imap.UID) ([]Message, error) {
	stamps, err := c.stamps(uids, true)
	if err != nil {
		return nil, err
	}
	order := make([]imap.UID, 0, len(stamps))
	for uid := range stamps {
		order = append(order, uid)
	}
	slices.Sort(order)
	msgs := make([]Message, 0, len(order))
	err = c.headlines(order, stamps, true, func(h headline) {
		s := stamps[h.uid]
		l := plan(h.structure)
		m := Message{
			Folder: folder, UID: h.uid, Date: s.arrived,
			Unread:      !slices.Contains(s.flags, imap.FlagSeen),
			Flagged:     slices.Contains(s.flags, imap.FlagFlagged),
			HasBody:     l.bodyPart != nil,
			Attachments: l.attachments,
			Flags:       s.flags,
			From:        cutList(people(h.from), h.fromCut),
			To:          cutList(people(h.to), h.toCut),
			Cc:          cutList(people(h.cc), h.ccCut),
			FromLeft:    h.fromLeft, ToLeft: h.toLeft, CcLeft: h.ccLeft,
			Unreadable: h.unreadable,
			Subject:    h.subject,
			SubjectCut: h.subjectCut,
			messageID:  h.messageID,
		}
		if !h.date.IsZero() {
			m.Date = h.date
		}
		msgs = append(msgs, m)
	})
	if err != nil {
		return nil, err
	}
	return msgs, nil
}

// cutList ends a list that a limit cut short in a person named CutMark.
func cutList(ps []Person, cut bool) []Person {
	if cut {
		return append(ps, Person{Name: CutMark})
	}
	return ps
}

func people(addrs []imap.Address) []Person {
	out := make([]Person, 0, len(addrs))
	for _, a := range addrs {
		if a.IsGroupStart() || a.IsGroupEnd() {
			continue
		}
		out = append(out, Person{Name: a.Name, Email: strings.ToLower(a.Addr())})
	}
	return out
}

// anyHeader matches a message with any of values in any of fields.
func anyHeader(fields, values []string) *imap.SearchCriteria {
	var criteria *imap.SearchCriteria
	for _, v := range values {
		for _, field := range fields {
			one := imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: field, Value: v}}}
			if criteria == nil {
				criteria = &one
				continue
			}
			criteria = &imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{*criteria, one}}}
		}
	}
	return criteria
}

// repliesIn finds, in the Sent folder, messages whose In-Reply-To or References name a message
// of the conversation exactly (see answering). With most above 0, for a limited read, it looks
// for replies to every message given and reads only the most of them put in Sent last, by UID.
// With most 0, as webmail reads, it looks for replies to the newest twenty.
func (c *Conn) repliesIn(sent string, msgs []Message, most int) ([]Message, error) {
	var ids []string
	for _, m := range msgs {
		if m.messageID != "" && len(m.messageID) <= maxMessageIDLen {
			ids = append(ids, m.messageID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// A reply names its parent in In-Reply-To and its ancestors in References. For webmail the
	// newest twenty are enough to catch every reply in practice and keep the search small.
	if most == 0 && len(ids) > 20 {
		ids = ids[len(ids)-20:]
	}

	found, err := c.answering(sent, ids, most, "In-Reply-To", "References")
	if err != nil || len(found) == 0 {
		return nil, err
	}
	uids := slices.Sorted(maps.Keys(found))
	if most > 0 && len(uids) > most {
		uids = uids[len(uids)-most:]
	}
	return c.messages(sent, uids)
}

// Unrendered is one message's body as fetched, to be rendered once the connection is free.
type Unrendered struct {
	text string
	html bool
	opts render.Options
}

// Render renders the body; nil, a message without one, is the empty result.
func (u *Unrendered) Render() render.Result {
	switch {
	case u == nil:
		return render.Result{}
	case u.html:
		return render.HTML(u.text, u.opts)
	}
	return render.Text(u.text)
}

// FetchBody fetches one message's body to render, or nil when it has none. It reports
// ErrNotFound when the message is gone.
func (c *Conn) FetchBody(folder string, uid imap.UID, remoteImages bool) (*Unrendered, error) {
	l, err := c.bodyLayout(folder, uid)
	if err != nil || l.bodyPart == nil {
		return nil, err
	}

	body := section(l.body, maxBodyBytes)
	sections := []*imap.FetchItemBodySection{body}
	inline := map[string]*imap.FetchItemBodySection{}
	budget := int64(maxInlineBytes)
	for id, p := range l.inline {
		if int64(p.part.Size) > budget {
			continue
		}
		budget -= int64(p.part.Size)
		inline[id] = section(p.path, int64(p.part.Size)+1)
		sections = append(sections, inline[id])
	}
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: sections}).Collect()
	if err != nil {
		return nil, err
	}
	if len(bufs) == 0 {
		return nil, ErrNotFound
	}

	opts := render.Options{RemoteImages: remoteImages, Inline: map[string]string{}}
	for id, s := range inline {
		p := l.inline[id].part
		data, err := io.ReadAll(decoder(bytes.NewReader(bufs[0].FindBodySection(s)), p.Encoding))
		if err == nil {
			opts.Inline[id] = "data:" + strings.ToLower(p.MediaType()) + ";base64," + base64.StdEncoding.EncodeToString(data)
		}
	}
	text := decodeBody(bufs[0].FindBodySection(body), l.bodyPart)
	return &Unrendered{text: text, html: isHTML(l.bodyPart, text), opts: opts}, nil
}

// bodyLayout selects folder and plans what uid's structure says to show. It reports
// ErrNotFound when the message is gone.
func (c *Conn) bodyLayout(folder string, uid imap.UID) (layout, error) {
	bs, err := c.structure(folder, uid)
	if err != nil {
		return layout{}, err
	}
	return plan(bs), nil
}

// decodeBody decodes a fetched body part to valid UTF-8.
func decodeBody(raw []byte, part *imap.BodyStructureSinglePart) string {
	text, _ := decodeText(raw, part)
	return text
}

// decodeText is decodeBody reporting whether decoding stopped at a fault, so the text is what
// came before it.
func decodeText(raw []byte, part *imap.BodyStructureSinglePart) (string, bool) {
	text, err := io.ReadAll(textDecoder(bytes.NewReader(raw), part))
	return strings.ToValidUTF8(string(text), "�"), err != nil
}

// cutText is the start of s, limit bytes at most and ending with a whole character, and whether
// anything was cut.
func cutText(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit], true
}

// decoder undoes a part's Content-Transfer-Encoding.
func decoder(r io.Reader, encoding string) io.Reader {
	switch strings.ToLower(encoding) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &stripSpace{r: r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// textDecoder undoes the transfer encoding, then converts the charset to UTF-8.
func textDecoder(r io.Reader, part *imap.BodyStructureSinglePart) io.Reader {
	r = decoder(r, part.Encoding)
	if cs := part.Params["charset"]; cs != "" && !strings.EqualFold(cs, "utf-8") && !strings.EqualFold(cs, "us-ascii") {
		if converted, err := charset.Reader(cs, r); err == nil {
			return converted
		}
	}
	return r
}

// encoded reports whether decoder undoes an encoding, and so may find a fault.
func encoded(encoding string) bool {
	return strings.EqualFold(encoding, "base64") || strings.EqualFold(encoding, "quoted-printable")
}

// stripSpace drops the line breaks and spaces base64 bodies are wrapped with. It fails on what
// follows the padding, which base64.NewDecoder reads or refuses by how the data was cut up.
type stripSpace struct {
	r      io.Reader
	padded bool
}

var errAfterPadding = errors.New("base64 goes on after its end")

func (s *stripSpace) Read(p []byte) (int, error) {
	for {
		n, err := s.r.Read(p)
		kept := p[:0]
		for _, c := range p[:n] {
			if c == '\r' || c == '\n' || c == ' ' || c == '\t' {
				continue
			}
			if s.padded && c != '=' {
				return len(kept), errAfterPadding
			}
			s.padded = c == '='
			kept = append(kept, c)
		}
		if len(kept) > 0 || err != nil {
			return len(kept), err
		}
	}
}

// Attachment streams one decoded part of a message to w, after calling start with the part's
// details so the caller can send headers first.
func (c *Conn) Attachment(folder string, uid imap.UID, part string, start func(Attachment), w io.Writer) error {
	bs, err := c.structure(folder, uid)
	if err != nil {
		return err
	}
	if bs == nil {
		return ErrNotFound
	}
	var found *partAt
	var att Attachment
	bs.Walk(func(path []int, s imap.BodyStructure) bool {
		single, ok := s.(*imap.BodyStructureSinglePart)
		if ok && partName(path) == part {
			found = &partAt{path: slices.Clone(path), part: single}
			att = attachmentOf(*found, "attachment")
		}
		return found == nil
	})
	if found == nil {
		return ErrNotFound
	}

	section := &imap.FetchItemBodySection{Part: found.path, Peek: true}
	cmd := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	defer cmd.Close()
	msg := cmd.Next()
	if msg == nil {
		return cmp.Or(cmd.Close(), ErrNotFound)
	}
	for item := msg.Next(); item != nil; item = msg.Next() {
		// Without content the server has no such part, which is not an empty file.
		if data, ok := item.(imapclient.FetchItemDataBodySection); ok && data.Literal != nil {
			start(att)
			if _, err := io.Copy(w, decoder(data.Literal, found.part.Encoding)); err != nil {
				return err
			}
			return cmd.Close()
		}
	}
	return ErrNotFound
}

// MarkRead sets \Seen on uids in folder.
func (c *Conn) MarkRead(folder string, uids []imap.UID) error {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return err
	}
	return c.Store(imap.UIDSetNum(uids...), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close()
}
