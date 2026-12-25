package mail

import (
	"bytes"
	"errors"
	"maps"
	"mime"
	netmail "net/mail"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"golang.org/x/sync/semaphore"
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
// the next is read, and, in a pool that limits header reading, at most maxHeaderReading bytes
// of batches are read at once across the process: at 270 bytes of memory each, about 100 MB.
//
// The structure (BODYSTRUCTURE) read with them holds the envelope of every attached message,
// which the gate on the header does not see: dovecot 2.4.5 gives up to about 13 MB of it for
// one message, which takes 45 MB of memory to read, and about 75 bytes for each byte of a
// small message. So a message also counts for its size, up to maxStructureCost, in a batch.
// A batch the server refuses is read again one message at a time, and a message it still
// refuses is read without its header fields or structure, and marked.
const (
	maxEnvelopeBytes  = 32 << 10
	maxFilteredHeader = 1 << 20
	envelopeBudget    = 128 << 10
	maxBatch          = 32
	maxHeaderReading  = 3 * envelopeBudget
	maxStructureCost  = 192 << 10
)

// headerReading holds the bytes of the batches being read by pools that limit header reading
// (see Pool.LimitHeaderReading).
var headerReading = semaphore.NewWeighted(maxHeaderReading)

// The IMAP library parses the Message-ID and In-Reply-To of an ENVELOPE with go-message's
// parser, whose time grows with the square of a comment's length: 100 messages whose
// Message-ID carries a 30 KiB comment took 8.1 s to read. So a message whose two fields pass
// maxIDFields bytes, which the stamp asks the server for (it answers from its cache, about
// 0.003 ms a message), is read through HEADER.FIELDS, which parses in linear time, instead.
const maxIDFields = 1 << 10

var idFields = []string{"Message-ID", "In-Reply-To"}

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
	size    int64 // RFC822.SIZE
	longIDs bool  // the Message-ID and In-Reply-To fields pass maxIDFields: not read as ENVELOPE
}

// envelope reports whether the message's header fields are read from ENVELOPE.
func (s stamp) envelope() bool { return s.header <= maxEnvelopeBytes && !s.longIDs }

// cost is how many bytes of header reading the message counts for in a batch, its structure
// included.
func (s stamp) cost() int64 {
	structure := min(s.size, maxStructureCost)
	switch {
	case s.envelope():
		return s.header + structure
	case s.header <= maxFilteredHeader:
		return 4*maxEnvelopeBytes + structure // four sections
	}
	return maxEnvelopeBytes + structure
}

// headline is what the list and a conversation take from one message's header and structure.
type headline struct {
	uid                   imap.UID
	subject, messageID    string
	subjectCut            bool // the header limit cut the subject, which ends in CutMark
	date                  time.Time
	from, to, cc          []imap.Address
	fromCut, toCut, ccCut bool // the header was cut inside the list
	unreadable            bool // it has no structure: the server refused to give it, or it could not be parsed
	// fromLeft, toLeft and ccLeft count the people the pool's PeopleLimit left out.
	fromLeft, toLeft, ccLeft int
	structure                imap.BodyStructure
}

// limit keeps at most n people of each list, 0 keeping all, and counts the rest. What is kept
// is copied, so the rest can be freed.
func (h *headline) limit(n int) {
	if n == 0 {
		return
	}
	keep := func(addrs []imap.Address) (out []imap.Address, left int) {
		for _, a := range addrs {
			switch {
			case a.IsGroupStart() || a.IsGroupEnd():
			case len(out) < n:
				out = append(out, a)
			default:
				left++
			}
		}
		return out, left
	}
	h.from, h.fromLeft = keep(h.from)
	h.to, h.toLeft = keep(h.to)
	h.cc, h.ccLeft = keep(h.cc)
}

func headerPart(offset, size int64, names ...string) *imap.FetchItemBodySection {
	return &imap.FetchItemBodySection{
		Specifier: imap.PartSpecifierHeader, HeaderFields: names, Peek: true,
		Partial: &imap.SectionPartial{Offset: offset, Size: size},
	}
}

// stampChunk is how many UIDs one command names at most where a call can name any number:
// sorted, a thousand UIDs fit the server's 64 KiB line, and what a fetch of them holds is
// bounded.
const stampChunk = 1000

// stamps fetches the flags, arrival and size of uids in the open folder, and with probe the
// header's length and, for a header of at most maxEnvelopeBytes, whether its Message-ID and
// In-Reply-To pass maxIDFields, stampChunk at a time, keeping only the stamps. A UID that is
// gone is left out. The server answers the flags, arrival and size from its index, but reads
// the message to find its header's length, at about 2 ms each, so only a message larger than
// maxEnvelopeBytes is probed: a smaller one's header is no longer than the message, which
// places it at the first of headerSteps at least as long, an upper bound that is exact up to
// 4 KiB. The two fields are asked of a short header alone, since dovecot aborts when the
// fields it picks out of a header pass about 10 MB; it answers from its cache.
func (c *Conn) stamps(uids []imap.UID, probe bool) (map[imap.UID]stamp, error) {
	out := make(map[imap.UID]stamp, len(uids))
	var large, short []imap.UID
	for chunk := range slices.Chunk(slices.Compact(slices.Sorted(slices.Values(uids))), stampChunk) {
		bufs, err := c.Fetch(imap.UIDSetNum(chunk...), &imap.FetchOptions{
			UID: true, Flags: true, InternalDate: true, RFC822Size: true,
		}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			s := stamp{flags: b.Flags, arrived: b.InternalDate, header: maxFilteredHeader + 1, size: b.RFC822Size}
			if probe {
				if i := slices.IndexFunc(headerSteps, func(n int64) bool { return s.size <= n }); i >= 0 && s.size <= maxEnvelopeBytes {
					s.header = headerSteps[i]
					short = append(short, b.UID)
				} else {
					large = append(large, b.UID)
				}
			}
			out[b.UID] = s
		}
	}
	probes := make([]*imap.FetchItemBodySection, len(headerSteps))
	for i, n := range headerSteps {
		probes[i] = headerPart(n, 1)
	}
	for chunk := range slices.Chunk(large, stampChunk) {
		bufs, err := c.Fetch(imap.UIDSetNum(chunk...), &imap.FetchOptions{UID: true, BodySection: probes}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			s, ok := out[b.UID]
			if !ok {
				continue
			}
			for i, p := range probes {
				if len(b.FindBodySection(p)) == 0 {
					s.header = headerSteps[i]
					break
				}
			}
			out[b.UID] = s
			if s.header <= maxEnvelopeBytes {
				short = append(short, b.UID)
			}
		}
	}
	ids := headerPart(maxIDFields, 1, idFields...)
	for chunk := range slices.Chunk(slices.Sorted(slices.Values(short)), stampChunk) {
		bufs, err := c.Fetch(imap.UIDSetNum(chunk...), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{ids}}).Collect()
		if err != nil {
			return nil, err
		}
		for _, b := range bufs {
			if s, ok := out[b.UID]; ok {
				s.longIDs = len(b.FindBodySection(ids)) > 0
				out[b.UID] = s
			}
		}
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
		if err := c.headlineWeighed(batch, cost, stamps, recipients, each); err != nil {
			return err
		}
		batch, cost = batch[:0], 0
	}
	return nil
}

// headlineWeighed reads one batch of headlines, cost bytes of header reading, under that much
// of headerReading's weight, and calls each for each. The weight is given back however it
// ends, a panic included, and waiting for it ends with the call's context.
func (c *Conn) headlineWeighed(batch []imap.UID, cost int64, stamps map[imap.UID]stamp, recipients bool, each func(headline)) error {
	release, err := c.weigh(cost)
	if err != nil {
		return err
	}
	defer release()
	got, err := c.headlineBatch(batch, stamps, recipients)
	if refused(err) {
		got, err = map[imap.UID]headline{}, nil
		for _, uid := range batch {
			one, oneErr := c.headlineBatch([]imap.UID{uid}, stamps, recipients)
			if refused(oneErr) {
				one, oneErr = map[imap.UID]headline{uid: {uid: uid, unreadable: true}}, nil
			}
			if oneErr != nil {
				return oneErr
			}
			maps.Copy(got, one)
		}
	}
	if err != nil {
		return err
	}
	for _, uid := range batch {
		if h, ok := got[uid]; ok {
			each(h)
		}
	}
	return nil
}

// refused reports an error that is the server's answer to a command, NO or BAD, after which
// the connection goes on working.
func refused(err error) bool {
	var ie *imap.Error
	return errors.As(err, &ie)
}

func (c *Conn) headlineBatch(uids []imap.UID, stamps map[imap.UID]stamp, recipients bool) (map[imap.UID]headline, error) {
	var short, filtered, long []imap.UID
	for _, uid := range uids {
		switch s := stamps[uid]; {
		case s.envelope():
			short = append(short, uid)
		case s.header <= maxFilteredHeader:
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
			e := b.Envelope
			if e == nil { // it could not be parsed
				filtered = append(filtered, b.UID)
				continue
			}
			h := headline{uid: b.UID, structure: b.BodyStructure, unreadable: b.BodyStructure == nil,
				subject: e.Subject, messageID: e.MessageID, date: e.Date, from: e.From, to: e.To, cc: e.Cc}
			h.limit(c.peopleLimit())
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
			h := readHeadline(b.UID, b.BodyStructure, recipients,
				b.FindBodySection(sShort), b.FindBodySection(sFrom), b.FindBodySection(sTo), b.FindBodySection(sCc))
			h.limit(c.peopleLimit())
			out[b.UID] = h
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
			h := readHeadline(b.UID, b.BodyStructure, recipients, raw, raw, raw, raw)
			h.limit(c.peopleLimit())
			out[b.UID] = h
		}
	}
	return out, nil
}

// readHeadline reads a headline from raw header fields: the subject, Message-ID and date from
// short, and each address list from its own. To and Cc are read only for recipients.
func readHeadline(uid imap.UID, structure imap.BodyStructure, recipients bool, short, from, to, cc []byte) headline {
	h := headline{uid: uid, structure: structure, unreadable: structure == nil}
	h.subject, h.subjectCut, h.messageID, h.date = shortHeadline(short)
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
// as cut instead. A cut that fell in the field's name leaves a line with no colon: that field
// is returned as cut with no name, since it may be any field.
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
			if truncated && len(raw) == 0 && len(bytes.TrimSpace(line)) > 0 {
				return fields, &field{}
			}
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

// shortHeadline reads the subject, Message-ID and date. As in ENVELOPE, a field given more than
// once counts the last time; a cut subject keeps its whole words, ends in CutMark and is
// reported cut, and a cut Message-ID or date is left out.
func shortHeadline(raw []byte) (subject string, subjCut bool, messageID string, date time.Time) {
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
	// The cut field is the last given, so it is the one that counts: a cut Message-ID or date
	// leaves none, whatever came before. A cut field with no name may be any of the three, so
	// none before it counts, and the subject is only the cut mark.
	switch {
	case cut == nil:
	case cut.name == "":
		subj, id, d = "", "", ""
	case strings.EqualFold(cut.name, "Message-ID"):
		id = ""
	case strings.EqualFold(cut.name, "Date"):
		d = ""
	}
	subjCut = cut != nil && (cut.name == "" || strings.EqualFold(cut.name, "Subject"))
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
		messageID = readMessageID(id)
	}
	date, _ = netmail.ParseDate(d)
	return subject, subjCut, messageID, date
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
	if last == nil {
		return addrs, false
	}
	// A cut in a field's name may have fallen in another copy of this list.
	if last.name == "" {
		return addrs, true
	}
	if !strings.EqualFold(last.name, name) {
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
