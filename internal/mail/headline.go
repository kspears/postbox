package mail

import (
	"bytes"
	"mime"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
)

// CutMark ends a value that a limit cut short; a list cut short ends in a person of that name.
const CutMark = "[…]"

// Limits on reading the header fields the message list and a conversation show.
//
// They come from the mail server's ENVELOPE, so that Postbox shows the server's own reading of
// them. But ENVELOPE costs up to some 270 bytes of memory for each byte of the fields it is
// made from (a From of bare commas, which the server also copies into Sender and Reply-To), and
// dovecot 2.4.5's imap process aborts when the fields it picks out of a header, for ENVELOPE or
// HEADER.FIELDS, pass about 10 MB, which drops the connection whenever that message is asked
// for. So ENVELOPE is asked for only when the whole header is at most maxEnvelopeBytes long. A
// longer header up to maxFilteredHeader is read as HEADER.FIELDS, one section per list so a long
// list cannot push the others out, each cut at maxEnvelopeBytes by the server; a longer one
// still is read as its first maxEnvelopeBytes. Messages are read in batches of at most
// envelopeBudget bytes and maxBatch messages, each turned into what the caller keeps before
// the next is read.
const (
	maxEnvelopeBytes  = 32 << 10
	maxFilteredHeader = 1 << 20
	envelopeBudget    = 128 << 10
	maxBatch          = 32
)

// headerSteps are the lengths a header is placed between, by asking for the byte after each.
var headerSteps = []int64{4 << 10, 8 << 10, 16 << 10, maxEnvelopeBytes, maxFilteredHeader}

// The sections of a header between maxEnvelopeBytes and maxFilteredHeader long.
var (
	shortFields = []string{"Subject", "Message-ID", "Date"}
	fromField   = []string{"From"}
	toField     = []string{"To"}
	ccField     = []string{"Cc"}
)

var wordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

// stamp is what the first, small FETCH learns of a message.
type stamp struct {
	flags   []imap.Flag
	arrived time.Time
	header  int64 // the first of headerSteps the header is no longer than, or more than the last
}

// cost is how many bytes of header reading the message counts for in a batch.
func (s stamp) cost() int64 {
	switch {
	case s.header <= maxEnvelopeBytes:
		return s.header
	case s.header <= maxFilteredHeader:
		return 4 * maxEnvelopeBytes // four sections
	}
	return maxEnvelopeBytes
}

// headline is what the list and a conversation take from one message's header and structure.
type headline struct {
	uid                   imap.UID
	subject, messageID    string
	date                  time.Time
	from, to, cc          []imap.Address
	fromCut, toCut, ccCut bool
	structure             imap.BodyStructure
}

func headerPart(offset, size int64, names ...string) *imap.FetchItemBodySection {
	return &imap.FetchItemBodySection{
		Specifier: imap.PartSpecifierHeader, HeaderFields: names, Peek: true,
		Partial: &imap.SectionPartial{Offset: offset, Size: size},
	}
}

// stamps fetches the flags, arrival and header length of uids in the open folder. A UID that is
// gone is left out.
func (c *Conn) stamps(uids []imap.UID) (map[imap.UID]stamp, error) {
	probes := make([]*imap.FetchItemBodySection, len(headerSteps))
	for i, n := range headerSteps {
		probes[i] = headerPart(n, 1)
	}
	bufs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID: true, Flags: true, InternalDate: true, BodySection: probes,
	}).Collect()
	if err != nil {
		return nil, err
	}
	out := make(map[imap.UID]stamp, len(bufs))
	for _, b := range bufs {
		s := stamp{flags: b.Flags, arrived: b.InternalDate, header: maxFilteredHeader + 1}
		for i, p := range probes {
			if len(b.FindBodySection(p)) == 0 {
				s.header = headerSteps[i]
				break
			}
		}
		out[b.UID] = s
	}
	return out, nil
}

// headlines reads the header fields and structure of uids, each of which stamps found, in
// batches, and calls each for every message still there, in the order of uids. recipients
// asks for To and Cc as well.
func (c *Conn) headlines(uids []imap.UID, stamps map[imap.UID]stamp, recipients bool, each func(headline)) error {
	var batch []imap.UID
	var cost int64
	for i, uid := range uids {
		batch = append(batch, uid)
		cost += stamps[uid].cost()
		if i+1 < len(uids) && len(batch) < maxBatch && cost+stamps[uids[i+1]].cost() <= envelopeBudget {
			continue
		}
		got, err := c.headlineBatch(batch, stamps, recipients)
		if err != nil {
			return err
		}
		for _, uid := range batch {
			if h, ok := got[uid]; ok {
				each(h)
			}
		}
		batch, cost = batch[:0], 0
	}
	return nil
}

func (c *Conn) headlineBatch(uids []imap.UID, stamps map[imap.UID]stamp, recipients bool) (map[imap.UID]headline, error) {
	var short, filtered, long []imap.UID
	for _, uid := range uids {
		switch n := stamps[uid].header; {
		case n <= maxEnvelopeBytes:
			short = append(short, uid)
		case n <= maxFilteredHeader:
			filtered = append(filtered, uid)
		default:
			long = append(long, uid)
		}
	}
	out := make(map[imap.UID]headline, len(uids))
	structure := &imap.FetchItemBodyStructure{Extended: true}
	if len(short) > 0 {
		bufs, err := c.Fetch(imap.UIDSetNum(short...), &imap.FetchOptions{UID: true, Envelope: true, BodyStructure: structure}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			h := headline{uid: b.UID, structure: b.BodyStructure}
			if e := b.Envelope; e != nil {
				h.subject, h.messageID, h.date = e.Subject, e.MessageID, e.Date
				h.from, h.to, h.cc = e.From, e.To, e.Cc
			}
			out[b.UID] = h
		}
	}
	if len(filtered) > 0 {
		sShort, sFrom := headerPart(0, maxEnvelopeBytes, shortFields...), headerPart(0, maxEnvelopeBytes, fromField...)
		sTo, sCc := headerPart(0, maxEnvelopeBytes, toField...), headerPart(0, maxEnvelopeBytes, ccField...)
		sections := []*imap.FetchItemBodySection{sShort, sFrom}
		if recipients {
			sections = append(sections, sTo, sCc)
		}
		bufs, err := c.Fetch(imap.UIDSetNum(filtered...), &imap.FetchOptions{UID: true, BodyStructure: structure, BodySection: sections}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			out[b.UID] = readHeadline(b.UID, b.BodyStructure, recipients,
				b.FindBodySection(sShort), b.FindBodySection(sFrom), b.FindBodySection(sTo), b.FindBodySection(sCc))
		}
	}
	if len(long) > 0 {
		start := headerPart(0, maxEnvelopeBytes)
		bufs, err := c.Fetch(imap.UIDSetNum(long...), &imap.FetchOptions{UID: true, BodyStructure: structure, BodySection: []*imap.FetchItemBodySection{start}}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			raw := b.FindBodySection(start)
			out[b.UID] = readHeadline(b.UID, b.BodyStructure, recipients, raw, raw, raw, raw)
		}
	}
	return out, nil
}

// readHeadline reads a headline from raw header fields: the subject, Message-ID and date from
// short, and each address list from its own. To and Cc are read only for recipients.
func readHeadline(uid imap.UID, structure imap.BodyStructure, recipients bool, short, from, to, cc []byte) headline {
	h := headline{uid: uid, structure: structure}
	h.subject, h.messageID, h.date = shortHeadline(short)
	h.from, h.fromCut = addressField(from, "From")
	if recipients {
		h.to, h.toCut = addressField(to, "To")
		h.cc, h.ccCut = addressField(cc, "Cc")
	}
	return h
}

// field is one header field, unfolded as the mail server does for ENVELOPE: line breaks
// dropped, tabs made spaces, and the ends trimmed.
type field struct{ name, value string }

// splitFields splits header fields as the server returns them, up to maxEnvelopeBytes. When
// raw is that long, the server cut it, and the last field, which the cut fell in, is returned
// as cut instead.
func splitFields(raw []byte) (fields []field, cut *field) {
	truncated := len(raw) >= maxEnvelopeBytes
	for len(raw) > 0 {
		end := 0
		for {
			i := bytes.Index(raw[end:], []byte("\r\n"))
			if i < 0 {
				end = len(raw)
				break
			}
			end += i + 2
			if end == len(raw) || raw[end] != ' ' && raw[end] != '\t' {
				break
			}
		}
		line := raw[:end]
		raw = raw[end:]
		name, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue // the blank line that ends the header, or a stray line
		}
		v := strings.ReplaceAll(strings.ReplaceAll(string(value), "\r\n", ""), "\t", " ")
		f := field{strings.TrimSpace(string(name)), strings.TrimSpace(v)}
		if truncated && len(raw) == 0 {
			return fields, &f
		}
		fields = append(fields, f)
	}
	return fields, nil
}

// wholeFields returns the header fields in raw that a cut at maxEnvelopeBytes left whole, ended
// by the blank line that ends a header.
func wholeFields(raw []byte) []byte {
	if len(raw) < maxEnvelopeBytes {
		return raw
	}
	end := 0
	for i := 0; ; {
		j := bytes.Index(raw[i:], []byte("\r\n"))
		if j < 0 || i+j+2 >= len(raw) {
			break
		}
		i += j + 2
		if raw[i] != ' ' && raw[i] != '\t' {
			end = i
		}
	}
	return append(raw[:end:end], "\r\n"...)
}

// shortHeadline reads the subject, Message-ID and date. As in ENVELOPE, a field given more than
// once counts the last time; a cut subject keeps its whole words and ends in CutMark, and a cut
// Message-ID or date is left out.
func shortHeadline(raw []byte) (subject, messageID string, date time.Time) {
	fields, cut := splitFields(raw)
	var subj, id, d string
	for _, f := range fields {
		switch {
		case strings.EqualFold(f.name, "Subject"):
			subj = f.value
		case strings.EqualFold(f.name, "Message-ID"):
			id = f.value
		case strings.EqualFold(f.name, "Date"):
			d = f.value
		}
	}
	subjCut := cut != nil && strings.EqualFold(cut.name, "Subject")
	if subjCut {
		v := cut.value
		if i := strings.LastIndexByte(v, ' '); i >= 0 {
			v = v[:i]
		}
		subj = strings.TrimSpace(v)
	}
	subject = strings.TrimSpace(decodeWords(subj))
	if subjCut {
		subject += CutMark
	}
	if id != "" {
		var h gomail.Header
		h.Set("Message-Id", id)
		messageID, _ = h.MessageID()
	}
	date, _ = netmail.ParseDate(d)
	return subject, messageID, date
}

// decodeWords decodes encoded words as the IMAP library does for ENVELOPE, leaving the text as
// it is when that fails.
func decodeWords(s string) string {
	out, err := wordDecoder.DecodeHeader(s)
	if err != nil {
		return s
	}
	return out
}

// addressField reads the address list name. As in ENVELOPE, a list given more than once is read
// as one. A cut list keeps the addresses before the last comma, and reports that it was cut.
func addressField(raw []byte, name string) (addrs []imap.Address, cut bool) {
	fields, last := splitFields(raw)
	for _, f := range fields {
		if strings.EqualFold(f.name, name) {
			addrs = append(addrs, parseAddresses(f.value)...)
		}
	}
	if last == nil || !strings.EqualFold(last.name, name) {
		return addrs, false
	}
	if i := strings.LastIndexByte(last.value, ','); i >= 0 {
		addrs = append(addrs, parseAddresses(last.value[:i])...)
	}
	return addrs, true
}

// parseAddresses parses an address list. When the list as a whole does not parse, it keeps
// each address in it that does.
func parseAddresses(v string) []imap.Address {
	list, err := gomail.ParseAddressList(v)
	if err != nil {
		list = nil
		for _, part := range splitList(v) {
			if a, err := gomail.ParseAddress(part); err == nil {
				list = append(list, a)
			}
		}
	}
	out := make([]imap.Address, 0, len(list))
	for _, a := range list {
		box, host := a.Address, ""
		if i := strings.LastIndexByte(box, '@'); i >= 0 {
			box, host = box[:i], box[i+1:]
		}
		// The server gives the domain in lower case, and the mailbox as written.
		out = append(out, imap.Address{Name: a.Name, Mailbox: box, Host: strings.ToLower(host)})
	}
	return out
}

// splitList splits an address list at the commas outside quotes, comments and angle brackets.
func splitList(v string) []string {
	var parts []string
	quoted, escaped, depth, start := false, false, 0, 0
	for i := 0; i < len(v); i++ {
		switch ch := v[i]; {
		case escaped:
			escaped = false
		case ch == '\\':
			escaped = true
		case ch == '"':
			quoted = !quoted
		case quoted:
		case ch == '(' || ch == '<':
			depth++
		case (ch == ')' || ch == '>') && depth > 0:
			depth--
		case ch == ',' && depth == 0:
			parts = append(parts, v[start:i])
			start = i + 1
		}
	}
	return append(parts, v[start:])
}
