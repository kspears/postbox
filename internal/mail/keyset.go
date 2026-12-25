package mail

import (
	"bufio"
	"bytes"
	"cmp"
	"iter"
	"log"
	"net/textproto"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
)

// Cursor places a conversation in a folder's newest-first order: the arrival time and UID of
// its latest message. Unlike Postbox's cursor it needs no position, so moving mail off an
// earlier page cannot make a later page skip a conversation.
type Cursor struct {
	Date time.Time
	UID  imap.UID
}

// before reports whether a comes after b in newest-first order.
func (a Cursor) before(b Cursor) bool {
	if c := a.Date.Compare(b.Date); c != 0 {
		return c < 0
	}
	return a.UID < b.UID
}

// ConversationsBefore returns up to PageSize of folder's conversations, newest first: the first
// page when before is nil, otherwise the conversations whose latest message comes after before
// in that order. next places the following page, or is nil at the end. Moving mail between
// pages never skips a conversation; moving part of one already shown can make its newest
// remaining message older than the cursor, so it can be shown again on a later page.
func (c *Conn) ConversationsBefore(folder string, before *Cursor) (convs []Conversation, next *Cursor, err error) {
	box, err := c.Client.Select(folder, nil).Wait()
	if err != nil {
		return nil, nil, err
	}
	convs = []Conversation{}
	if box.NumMessages == 0 {
		return convs, nil, nil
	}
	threads, err := c.threads()
	if err != nil {
		return nil, nil, err
	}
	var all imap.SeqSet
	all.AddRange(1, 0)
	bufs, err := c.Fetch(all, &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
	if err != nil {
		return nil, nil, err
	}
	arrived := make(map[imap.UID]time.Time, len(bufs))
	for _, b := range bufs {
		arrived[b.UID] = b.InternalDate
	}

	type keyed struct {
		uids []imap.UID
		key  Cursor
	}
	var ks []keyed
	for _, t := range threads {
		var key Cursor
		found := false
		for _, uid := range t {
			d, ok := arrived[uid]
			if !ok {
				continue // expunged since the thread was computed
			}
			if k := (Cursor{d, uid}); !found || key.before(k) {
				key, found = k, true
			}
		}
		if found && (before == nil || key.before(*before)) {
			ks = append(ks, keyed{t, key})
		}
	}
	slices.SortFunc(ks, func(a, b keyed) int {
		return cmp.Or(b.key.Date.Compare(a.key.Date), cmp.Compare(b.key.UID, a.key.UID))
	})
	if len(ks) > PageSize {
		next = &ks[PageSize-1].key
		ks = ks[:PageSize]
	}
	if len(ks) == 0 {
		return convs, nil, nil
	}
	picked := make([][]imap.UID, len(ks))
	for i, k := range ks {
		picked[i] = k.uids
	}
	convs, err = c.summarise(picked)
	return convs, next, err
}

// maxMessageIDLen is the longest Message-ID, without its angle brackets, that the searches for
// replies name: the most that fits RFC 5322's line of 998 characters as "Message-ID: <id>". The
// field can be folded before the id, which lets one reach 995 characters; one that long is left
// out as well (spec, known limits).
const maxMessageIDLen = 998 - len("Message-ID: <>")

// maxSearchIDBytes bounds the Message-IDs one search names. repliesIn names each twice, so a
// search stays under about 26 KiB, well inside dovecot's 64 KiB command line.
const maxSearchIDBytes = 12 << 10

// idBatches yields ids, bracketed, twenty at most and maxSearchIDBytes at most at a time,
// leaving out any longer than maxMessageIDLen.
func idBatches(ids []string) iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		var batch []string
		size := 0
		for _, id := range ids {
			if len(id) > maxMessageIDLen {
				continue
			}
			if len(batch) == 20 || size+len(id) > maxSearchIDBytes {
				if !yield(batch) {
					return
				}
				batch, size = nil, 0
			}
			batch = append(batch, "<"+id+">")
			size += len(id)
		}
		if len(batch) > 0 {
			yield(batch)
		}
	}
}

// AnsweredIn returns which of ids (Message-IDs without angle brackets) a message in the folder
// sent answers, by its In-Reply-To (see answering). A missing sent folder answers none.
func (c *Conn) AnsweredIn(sent string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if sent == "" || len(ids) == 0 {
		return out, nil
	}
	found, err := c.answering(sent, ids, 0, "In-Reply-To")
	if err != nil {
		return nil, err
	}
	for _, named := range found {
		for _, id := range named {
			out[id] = true
		}
	}
	return out, nil
}

// Reading the fields of reply search hits is bounded by count and size, with no probe of a
// header's length first: each hit gives at most replyFieldBytes of its In-Reply-To and
// References, read replyBatch hits at a time, and a call reads at most maxReplyHits hits. A
// search whose ids find more than maxReplyHits is split to find which do: splitting adds at most
// maxReplySearches searches a call, and it also stops at a single id.
const (
	replyFieldBytes  = 16 << 10
	replyBatch       = 64
	maxReplyHits     = 1000
	maxReplySearches = 32
)

// replyResult is one search's result: how many hits it found, and the newest of them, at most
// maxReplyHits, newest first.
type replyResult struct {
	found  int
	newest []imap.UID
}

// newestHits is a search's result kept as a replyResult, in memory of its own.
func newestHits(uids []imap.UID) replyResult {
	sorted := slices.Clone(uids)
	slices.Sort(sorted)
	slices.Reverse(sorted)
	return replyResult{found: len(uids), newest: slices.Clone(sorted[:min(len(sorted), maxReplyHits)])}
}

// answering returns the messages of the folder sent, opened read-only, whose fields (In-Reply-To,
// References) name one of ids exactly, with the ids each names. The mail server's search only
// gives candidates: with full-text search it matches any message sharing a word of an id, so
// "<com@[com]>" finds every message naming a ".com" id. So each hit's fields are read and parsed
// as a mail parser reads a msg-id list, which leaves out an id in a comment or after a phrase.
//
// At most maxReplyHits hits are read. So that ids which find few messages are not crowded out
// by one that finds thousands, a search that finds more than that is split in halves, and the
// hits are chosen from the smallest results first; of a result too large to read whole, its
// newest. The hits chosen are read newest first, and with most above 0 the reading stops once
// most replies are found, so those are the newest of the hits chosen. The cap is the call's,
// shared by every result: a reply that is not among the hits chosen is not found, so a result
// taken first can leave a later one only its newest hits. Fields longer
// than replyFieldBytes are read to that length, which can leave out an id after a very long
// References. Searches carry the ids in batches (see idBatches); an id too long to be real is
// answered by none. A missing folder answers none.
func (c *Conn) answering(sent string, ids []string, most int, fields ...string) (map[imap.UID][]string, error) {
	if _, err := c.Client.Select(sent, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		if isClientNo(err) {
			return nil, nil
		}
		return nil, err
	}
	want := map[string]string{}
	for _, id := range ids {
		want[id] = id
	}
	var results []replyResult
	splits := 0
	var search func(batch []string) error
	search = func(batch []string) error {
		found, err := c.UIDSearch(anyHeader(fields, batch), nil).Wait()
		if err != nil {
			return err
		}
		uids := found.AllUIDs()
		if len(uids) > maxReplyHits && len(batch) > 1 && splits+2 <= maxReplySearches {
			splits += 2
			if err := search(batch[:len(batch)/2]); err != nil {
				return err
			}
			return search(batch[len(batch)/2:])
		}
		results = append(results, newestHits(uids))
		return nil
	}
	for batch := range idBatches(ids) {
		if err := search(batch); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(results, func(a, b replyResult) int { return cmp.Compare(a.found, b.found) })
	var hits []imap.UID
	seen := map[imap.UID]bool{}
	unread := false
	for _, r := range results {
		unread = unread || r.found > len(r.newest)
		for _, uid := range r.newest {
			switch {
			case seen[uid]:
			case len(hits) == maxReplyHits:
				unread = true
			default:
				seen[uid] = true
				hits = append(hits, uid)
			}
		}
	}
	if unread {
		log.Printf("reply search: more than %d hits, reading %d", maxReplyHits, len(hits))
	}
	slices.Sort(hits)
	slices.Reverse(hits)
	out := map[imap.UID][]string{}
	section := headerPart(0, replyFieldBytes, fields...)
	for batch := range slices.Chunk(hits, replyBatch) {
		err := c.replyWeighed(batch, section, fields, want, func(uid imap.UID, w string) {
			if !slices.Contains(out[uid], w) {
				out[uid] = append(out[uid], w)
			}
		})
		if err != nil {
			return nil, err
		}
		if most > 0 && len(out) >= most {
			break
		}
	}
	return out, nil
}

// replyWeighed reads the fields of one batch of reply search hits under their weight of header
// reading, and calls each for each id of want a hit names. The weight is given back however it
// ends, a panic included.
func (c *Conn) replyWeighed(batch []imap.UID, section *imap.FetchItemBodySection, fields []string, want map[string]string, each func(imap.UID, string)) error {
	release, err := c.weigh(int64(len(batch)) * replyFieldBytes)
	if err != nil {
		return err
	}
	defer release()
	msgs, err := c.Client.Fetch(imap.UIDSetNum(batch...), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return err
	}
	for _, m := range msgs {
		// Fields cut at replyFieldBytes keep the lines read whole; an id cut short has no
		// closing bracket and names nothing.
		h, _ := textproto.NewReader(bufio.NewReader(bytes.NewReader(m.FindBodySection(section)))).ReadMIMEHeader()
		for _, f := range fields {
			for _, v := range h.Values(f) {
				// The list up to a malformed id is kept, as go-imap reads ENVELOPE's In-Reply-To.
				for _, id := range readMsgIDList(v) {
					if w, ok := want[id]; ok {
						each(m.UID, w)
					}
				}
			}
		}
	}
	return nil
}

// Messages returns the headers and structure of uids in folder. A UID that is gone is left out.
func (c *Conn) Messages(folder string, uids []imap.UID) ([]Message, error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	return c.messages(folder, uids)
}

// MessageID is the message's Message-ID without angle brackets, or "".
func (m Message) MessageID() string { return m.messageID }

// Source is one message's body part before any rendering, as the mail MCP server reads it.
type Source struct {
	// Header holds the header fields asked for, as the message has them.
	Header []byte
	// HeaderCut reports that the header, or the fields asked for, are too long to read whole
	// (see headlines), so Header is nil.
	HeaderCut bool
	Text      string // decoded to UTF-8
	HTML      bool   // by its label or its content (see isHTML)
	// Truncated reports that the part is longer than the limit asked for, so Text is its start.
	Truncated bool
	// Damaged reports that the part's transfer encoding is malformed, so Text is what came
	// before the fault. It is not set for a truncated part, whose encoding may end mid-way.
	Damaged bool
	// Unreadable reports that the message's structure could not be read, so Text is UnreadableText.
	Unreadable bool
}

// BodySource returns one message's body part, decoded, and the header fields named, if any,
// without the rest of the message: attachments are never read. It reads at most limit bytes of
// the part, and keeps at most limit bytes of its decoded text, cut on a character boundary. It
// never marks the message read, and reports ErrNotFound when the message is gone; a message
// with no body part has empty text. The fields are read only from a header no longer than
// maxFilteredHeader, and returned only when they are whole within maxEnvelopeBytes; otherwise
// HeaderCut is set (see headlines).
func (c *Conn) BodySource(folder string, uid imap.UID, limit int, header ...string) (Source, error) {
	l, err := c.bodyLayout(folder, uid)
	if err != nil {
		return Source{}, err
	}
	src := Source{Unreadable: l.unreadable}
	if src.Unreadable {
		src.Text = UnreadableText
	}
	var sections []*imap.FetchItemBodySection
	var head, body *imap.FetchItemBodySection
	if len(header) > 0 {
		stamps, err := c.stamps([]imap.UID{uid}, true)
		if err != nil {
			return Source{}, err
		}
		s, ok := stamps[uid]
		if !ok {
			return Source{}, ErrNotFound
		}
		if src.HeaderCut = s.header > maxFilteredHeader; !src.HeaderCut {
			head = headerPart(0, maxEnvelopeBytes, header...)
			sections = append(sections, head)
		}
	}
	if l.bodyPart != nil {
		body = section(l.body, int64(limit)+1) // one byte more shows whether there is more
		sections = append(sections, body)
	}
	if len(sections) == 0 {
		return src, nil
	}
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: sections}).Collect()
	if err != nil {
		return Source{}, err
	}
	if len(bufs) == 0 {
		return Source{}, ErrNotFound
	}
	if head != nil {
		src.Header = bufs[0].FindBodySection(head)
		if len(src.Header) >= maxEnvelopeBytes {
			src.Header, src.HeaderCut = nil, true
		}
	}
	if body == nil {
		return src, nil
	}
	raw := bufs[0].FindBodySection(body)
	if len(raw) > limit {
		raw, src.Truncated = raw[:limit], true
	}
	var damaged bool
	src.Text, damaged = decodeText(raw, l.bodyPart)
	src.Damaged = damaged && !src.Truncated
	text, cut := cutText(src.Text, limit) // a charset can grow when decoded to UTF-8
	src.Text, src.Truncated = text, src.Truncated || cut
	src.HTML = isHTML(l.bodyPart, src.Text)
	return src, nil
}
