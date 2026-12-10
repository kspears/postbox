package mail

import (
	"bytes"
	"cmp"
	"io"
	"slices"
	"strings"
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

// AnsweredIn returns which of ids (Message-IDs without angle brackets) a message in the folder
// sent answers, by its In-Reply-To. Searches carry twenty ids each, the size repliesIn keeps to.
// A missing sent folder answers none.
func (c *Conn) AnsweredIn(sent string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if sent == "" || len(ids) == 0 {
		return out, nil
	}
	if _, err := c.Client.Select(sent, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		if isClientNo(err) {
			return out, nil
		}
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var hits []imap.UID
	for batch := range slices.Chunk(ids, 20) {
		var criteria *imap.SearchCriteria
		for _, id := range batch {
			one := imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "In-Reply-To", Value: "<" + id + ">"}}}
			if criteria == nil {
				criteria = &one
				continue
			}
			criteria = &imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{*criteria, one}}}
		}
		found, err := c.UIDSearch(criteria, nil).Wait()
		if err != nil {
			return nil, err
		}
		hits = append(hits, found.AllUIDs()...)
	}
	if len(hits) == 0 {
		return out, nil
	}
	bufs, err := c.Fetch(imap.UIDSetNum(hits...), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		return nil, err
	}
	for _, b := range bufs {
		if b.Envelope == nil {
			continue
		}
		for _, id := range b.Envelope.InReplyTo {
			if want[id] {
				out[id] = true
			}
		}
	}
	return out, nil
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

// BodySource returns the text of one message's body part, decoded, before any rendering, and
// whether it is HTML. It reads at most maxBodyBytes and never marks the message read. It
// reports ErrNotFound when the message is gone; a message with no body part has empty text.
func (c *Conn) BodySource(folder string, uid imap.UID) (text string, html bool, err error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return "", false, err
	}
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
	if err != nil {
		return "", false, err
	}
	if len(bufs) == 0 {
		return "", false, ErrNotFound
	}
	l := plan(bufs[0].BodyStructure)
	if l.bodyPart == nil {
		return "", false, nil
	}
	body := section(l.body, maxBodyBytes)
	bufs, err = c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{body}}).Collect()
	if err != nil {
		return "", false, err
	}
	if len(bufs) == 0 {
		return "", false, ErrNotFound
	}
	raw, _ := io.ReadAll(textDecoder(bytes.NewReader(bufs[0].FindBodySection(body)), l.bodyPart))
	return strings.ToValidUTF8(string(raw), "�"), strings.EqualFold(l.bodyPart.Subtype, "html"), nil
}
