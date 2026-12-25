package mail

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// PageSize is how many conversations one page of the list holds.
const PageSize = 50

// Person is a name and address from a message header.
type Person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Conversation is one row of the message list: a thread's messages in the open folder.
type Conversation struct {
	ID           imap.UID   `json:"id"` // the oldest message's UID; stable as the thread grows
	UIDs         []imap.UID `json:"uids"`
	Subject      string     `json:"subject"`
	Participants []Person   `json:"participants"` // senders, in the order they first wrote
	Snippet      string     `json:"snippet"`      // the start of the latest message
	Date         time.Time  `json:"date"`         // when the latest message arrived
	Count        int        `json:"count"`
	Unread       bool       `json:"unread"`
	Flagged      bool       `json:"flagged"`
	Attachments  bool       `json:"attachments"`
	// Flags holds each message's flags and keywords, and MessageIDs their Message-IDs (without
	// angle brackets), for the mail MCP server. Postbox's own API does not send them.
	Flags      map[imap.UID][]imap.Flag `json:"-"`
	MessageIDs []string                 `json:"-"`
	// SubjectCut says the header limit cut Subject, and SnippetCut that Snippet is the start of
	// a longer text, for the mail MCP server, which redacts a cut text's end apart.
	SubjectCut bool `json:"-"`
	SnippetCut bool `json:"-"`
}

// Page is one page of conversations. Next is the cursor for the page after it, or 0 at the end.
type Page struct {
	Conversations []Conversation `json:"conversations"`
	Next          imap.UID       `json:"next,omitempty"`
}

// IsMissingFolder reports whether err is the server refusing to open a folder for a reason
// of the folder's own, rather than a fault on the server's side.
func IsMissingFolder(err error) bool { return isClientNo(err) }

// Conversations returns a page of folder's conversations, newest first: the first page when
// cursor is 0, otherwise the page after the conversation whose latest message is cursor.
// shown is how many conversations the browser already has; it places the page when the
// cursor's conversation has moved or gone.
func (c *Conn) Conversations(folder string, cursor imap.UID, shown int) (*Page, error) {
	// Always SELECT, even the folder already open: a pooled connection's idea of the open
	// folder and its message count may be stale, and after a failed SELECT none is open.
	box, err := c.Client.Select(folder, nil).Wait()
	if err != nil {
		return nil, err
	}
	page := &Page{Conversations: []Conversation{}}
	if box.NumMessages == 0 {
		return page, nil
	}
	threads, err := c.threads()
	if err != nil {
		return nil, err
	}

	picked, next := pageOf(threads, cursor, shown, PageSize)
	page.Next = next
	if len(picked) == 0 {
		return page, nil
	}

	page.Conversations, err = c.summarise(picked)
	return page, err
}

// pageOf picks up to size threads after the one whose latest message is cursor, and returns
// the cursor for the page after them (0 when none follows).
//
// The cursor is a message rather than a position because new mail moves conversations up while
// someone scrolls. When the cursor's conversation has had a reply or gone, the page starts at
// position shown instead: UIDs cannot place it, since a message moved into a folder gets a new
// UID but keeps its old date. New mail above then repeats a few rows, which the browser drops.
func pageOf(threads [][]imap.UID, cursor imap.UID, shown, size int) (picked [][]imap.UID, next imap.UID) {
	start := 0
	if cursor != 0 {
		start = slices.IndexFunc(threads, func(t []imap.UID) bool { return slices.Max(t) == cursor }) + 1
		if start == 0 {
			start = min(max(shown, 0), len(threads))
		}
	}
	end := min(start+size, len(threads))
	picked = threads[start:end]
	if end < len(threads) && len(picked) > 0 {
		next = slices.Max(picked[len(picked)-1])
	}
	return picked, next
}

// threads returns the open folder's threads as lists of UIDs, newest conversation first.
func (c *Conn) threads() ([][]imap.UID, error) {
	all := &imap.SearchCriteria{}
	if c.Caps().Has("THREAD=REFS") {
		// REFS orders threads by their latest message, oldest first.
		data, err := c.UIDThread(&imapclient.ThreadOptions{Algorithm: "REFS", SearchCriteria: all}).Wait()
		if err != nil {
			return nil, err
		}
		threads := flatten(data)
		slices.Reverse(threads)
		return threads, nil
	}

	// Elsewhere: REFERENCES groups the messages, and a sort by arrival orders the groups.
	data, err := c.UIDThread(&imapclient.ThreadOptions{Algorithm: imap.ThreadReferences, SearchCriteria: all}).Wait()
	if err != nil {
		return nil, err
	}
	sorted, err := c.UIDSort(&imapclient.SortOptions{
		SearchCriteria: all,
		SortCriteria:   []imapclient.SortCriterion{{Key: imapclient.SortKeyArrival, Reverse: true}},
	}).Wait()
	if err != nil {
		return nil, err
	}
	rank := make(map[imap.UID]int, len(sorted))
	for i, uid := range sorted {
		rank[imap.UID(uid)] = i
	}
	threads := flatten(data)
	newest := func(t []imap.UID) int {
		best := len(sorted)
		for _, uid := range t {
			if r, ok := rank[uid]; ok && r < best {
				best = r
			}
		}
		return best
	}
	slices.SortStableFunc(threads, func(a, b []imap.UID) int { return newest(a) - newest(b) })
	return threads, nil
}

func flatten(data []imapclient.ThreadData) [][]imap.UID {
	threads := make([][]imap.UID, 0, len(data))
	var walk func(t imapclient.ThreadData, into []imap.UID) []imap.UID
	walk = func(t imapclient.ThreadData, into []imap.UID) []imap.UID {
		for _, n := range t.Chain {
			into = append(into, imap.UID(n))
		}
		for _, sub := range t.SubThreads {
			into = walk(sub, into)
		}
		return into
	}
	for _, t := range data {
		if uids := walk(t, nil); len(uids) > 0 {
			threads = append(threads, uids)
		}
	}
	return threads
}

// listNewest is how many of a conversation's newest messages the list reads, besides its
// oldest: their headers and structure give the participants, the attachment flag and the
// Message-IDs.
var listNewest = 100

// summarise fetches what the list shows for each thread: the flags, arrival and size of every
// message, stampChunk at a time, which the server answers from its index; then, for each
// conversation's oldest message and its newest listNewest by arrival only, the header's length,
// the header fields and the structure in batches (see headlines), and the snippets in one more.
// Count, unread, flagged and date come from every message; the subject from the oldest, the
// snippet from the newest, and the participants, attachment flag and Message-IDs from those
// read. Probing a header costs the server about 2 ms a message, so a page of 25 threads of 800
// messages, probed whole, took longer than a request may.
func (c *Conn) summarise(threads [][]imap.UID) ([]Conversation, error) {
	var all []imap.UID
	for _, t := range threads {
		all = append(all, t...)
	}
	stamps, err := c.stamps(all, false)
	if err != nil {
		return nil, err
	}

	convs := make([]Conversation, 0, len(threads))
	var order []imap.UID // every message, a conversation's oldest first
	owner := map[imap.UID]int{}
	for _, t := range threads {
		found := slices.DeleteFunc(slices.Clone(t), func(uid imap.UID) bool {
			_, ok := stamps[uid]
			return !ok // expunged since the thread was computed
		})
		if len(found) == 0 {
			continue
		}
		// Oldest first by arrival, then UID.
		slices.SortFunc(found, func(a, b imap.UID) int {
			return cmp.Or(stamps[a].arrived.Compare(stamps[b].arrived), cmp.Compare(a, b))
		})
		// The id names a message still there, as below, so the conversation can be opened by it.
		conv := Conversation{ID: slices.Min(found), UIDs: found, Count: len(found), Participants: []Person{}, Flags: map[imap.UID][]imap.Flag{}}
		for _, uid := range found {
			owner[uid] = len(convs)
			flags := stamps[uid].flags
			conv.Flags[uid] = flags
			conv.Unread = conv.Unread || !slices.Contains(flags, imap.FlagSeen)
			conv.Flagged = conv.Flagged || slices.Contains(flags, imap.FlagFlagged)
		}
		conv.Date = stamps[found[len(found)-1]].arrived
		convs = append(convs, conv)
		if len(found) > listNewest+1 {
			found = append(found[:1:1], found[len(found)-listNewest:]...)
		}
		order = append(order, found...)
	}
	probed, err := c.stamps(order, true)
	if err != nil {
		return nil, err
	}
	read := make(map[imap.UID]bool, len(order))
	for _, uid := range order {
		read[uid] = true
		if p, ok := probed[uid]; ok {
			s := stamps[uid]
			s.header, s.longIDs = p.header, p.longIDs
			stamps[uid] = s
		}
	}

	// Each batch is reduced to the conversation before the next is read: the participants,
	// found in linear time, the first message's subject, and where the latest message's text
	// is. Messages come oldest first, so a conversation's first headline is its oldest and its
	// last the latest, of those not expunged since their flags were read.
	got := map[imap.UID]bool{}
	latest := make([]textAt, len(convs))
	seen := make([]map[string]bool, len(convs))
	// With a people limit, a conversation keeps that many participants; more marks one with
	// others, who are not counted, since that would mean keeping them.
	limit, more := c.peopleLimit(), make([]bool, len(convs))
	err = c.headlines(order, stamps, false, func(h headline) {
		i := owner[h.uid]
		conv := &convs[i]
		got[h.uid] = true
		if seen[i] == nil {
			seen[i] = map[string]bool{}
			conv.Subject, conv.SubjectCut = h.subject, h.subjectCut
		}
		// Only reply detection reads these, and it skips an id too long to be real.
		if h.messageID != "" && len(h.messageID) <= maxMessageIDLen {
			conv.MessageIDs = append(conv.MessageIDs, h.messageID)
		}
		if hasAttachment(h.structure) {
			conv.Attachments = true
		}
		for _, a := range h.from {
			p := Person{Name: a.Name, Email: strings.ToLower(a.Addr())}
			if seen[i][p.Email] {
				continue
			}
			if limit > 0 && len(conv.Participants) == limit {
				more[i] = true
				break
			}
			seen[i][p.Email] = true
			conv.Participants = append(conv.Participants, p)
		}
		switch {
		case limit > 0:
			more[i] = more[i] || h.fromCut || h.fromLeft > 0
		case h.fromCut && !seen[i][CutMark]:
			seen[i][CutMark] = true
			conv.Participants = append(conv.Participants, Person{Name: CutMark})
		}
		latest[i], _ = textOf(h.uid, h.structure)
		conv.Snippet = ""
		if h.unreadable {
			conv.Snippet = UnreadableText
		}
	})
	if err != nil {
		return nil, err
	}

	// A message read, and expunged after its flags were read, leaves its conversation, and a
	// conversation with none left is not listed.
	kept := convs[:0]
	var withText []textAt
	for i, conv := range convs {
		conv.UIDs = slices.DeleteFunc(conv.UIDs, func(uid imap.UID) bool { return read[uid] && !got[uid] })
		if len(conv.UIDs) == 0 {
			continue
		}
		if len(conv.UIDs) < conv.Count {
			// The id names a message still there, so the conversation can be opened by it.
			conv.ID = slices.Min(conv.UIDs)
			conv.Count, conv.Unread, conv.Flagged = len(conv.UIDs), false, false
			maps.DeleteFunc(conv.Flags, func(uid imap.UID, _ []imap.Flag) bool { return read[uid] && !got[uid] })
			for _, flags := range conv.Flags {
				conv.Unread = conv.Unread || !slices.Contains(flags, imap.FlagSeen)
				conv.Flagged = conv.Flagged || slices.Contains(flags, imap.FlagFlagged)
			}
			conv.Date = stamps[conv.UIDs[len(conv.UIDs)-1]].arrived
		}
		if latest[i].part != nil {
			withText = append(withText, latest[i])
		}
		conv.Participants = cutList(conv.Participants, more[i])
		kept = append(kept, conv)
	}
	convs = kept

	snippets, err := c.snippets(withText)
	if err != nil {
		return nil, err
	}
	for i := range convs {
		if s, ok := snippets[convs[i].UIDs[len(convs[i].UIDs)-1]]; ok {
			convs[i].Snippet, convs[i].SnippetCut = s.text, s.cut
		}
	}
	return convs, nil
}

func hasDisposition(part *imap.BodyStructureSinglePart, value string) bool {
	d := part.Disposition()
	return d != nil && strings.EqualFold(d.Value, value)
}

// isAttachment reports a part the sender marked as an attachment.
func isAttachment(part *imap.BodyStructureSinglePart) bool { return hasDisposition(part, "attachment") }

func hasAttachment(bs imap.BodyStructure) bool {
	found := false
	if bs == nil {
		return false
	}
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		found = isAttachment(single) ||
			(single.Filename() != "" && !hasDisposition(single, "inline") && single.Type != "text")
		return !found
	})
	return found
}
