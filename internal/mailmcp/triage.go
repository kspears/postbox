package mailmcp

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// Action is what triage does with one message (docs/specs/mailbox-cleanup.md, "Triage").
type Action string

const (
	Keep  Action = "keep" // leave it in the Inbox
	Trash Action = "trash"
	Junk  Action = "junk"
	File  Action = "file" // into Choice.Folder
)

// Choice is an action, with the folder when it is File.
type Choice struct {
	Action Action
	Folder string
}

func (c Choice) String() string {
	if c.Action == File {
		return "file in " + c.Folder
	}
	return string(c.Action)
}

// TriageMessage is all a judge sees of a message: no body text.
type TriageMessage struct {
	Sender         string    `json:"from"`
	Subject        string    `json:"subject"` // redacted
	Received       time.Time `json:"received"`
	Unread         bool      `json:"unread"`
	Attachments    bool      `json:"attachments"`
	CanUnsubscribe bool      `json:"can_unsubscribe"`
	// WrittenTo says the owner has sent mail to this address.
	WrittenTo bool `json:"owner_has_written_to_sender"`
	// Earlier is what was done with the sender's earlier mail, newest first.
	Earlier []Precedent `json:"earlier_from_sender,omitempty"`
}

// Precedent is what was done with one earlier message of a sender's.
type Precedent struct {
	Subject string `json:"subject"`
	Done    string `json:"done"` // a Choice, or "moved back to the Inbox by the owner"
	Reason  string `json:"reason,omitempty"`
}

// TriageRequest is one mailbox's messages to judge.
type TriageRequest struct {
	// Instructions is the owner's cleanup instructions in force, or "".
	Instructions string
	// Folders are the folders mail may be filed in.
	Folders  []string
	Messages []TriageMessage
}

// Verdict is a judge's answer for one message.
type Verdict struct {
	// Judged is false when there is no usable answer; the message then stays.
	Judged bool
	// Unusable says the judge did answer, but not usably for this message, so asking again may well
	// go the same way.
	Unusable bool
	// Unreachable says the judge could not be asked.
	Unreachable bool
	Choice
	Unsubscribe bool
	Reason      string
}

// Judge answers every message of a request, in its order. It never fails as a whole: a message
// it could not judge is not Judged, with the reason.
type Judge func(context.Context, TriageRequest) []Verdict

// Compared is one message in a Comparison.
type Compared struct {
	Sender, Subject string
	Received        time.Time
	// Then is what the recorded run did, with the reason it gave; a message it left has none.
	Then       Choice
	ThenReason string
	// Now is what triage would do.
	Now Verdict
	// Guarded says the server's own rules kept the message, without asking the judge.
	Guarded bool
}

// Agrees reports whether triage would do what the recorded run did.
func (c Compared) Agrees() bool { return (c.Guarded || c.Now.Judged) && c.Now.Choice == c.Then }

// Loses reports whether triage would send to Trash or Junk what the recorded run kept or filed:
// the mistake that matters most.
func (c Compared) Loses() bool {
	gone := func(a Action) bool { return a == Trash || a == Junk }
	return gone(c.Now.Action) && !gone(c.Then.Action)
}

// Comparison sets what triage would do beside what postbox-mcp's activity log says was done.
type Comparison struct {
	Since, Until time.Time
	// InstructionsChanged is when the instructions in force were saved; runs before it followed
	// other ones. Zero when there are none.
	InstructionsChanged time.Time
	Messages            []Compared
	// Unsubscribed counts messages the recorded runs unsubscribed from, and Unwanted those triage
	// would unsubscribe from that they did not.
	Unsubscribed, UnsubscribedToo, Unwanted int
	// Gone counts logged moves whose message is no longer where it was put, and OtherFolders
	// moves out of a folder other than the Inbox. Neither is compared.
	Gone, OtherFolders int
}

// replayLogDays is how much of the log one command reads.
const replayLogDays = 2

const (
	// precedentDays is how far back a sender's earlier mail is looked for.
	precedentDays = 30
	// maxPrecedents is how many of a sender's earlier messages a judge is shown.
	maxPrecedents = 5
	movedBackDone = "moved back to the Inbox by the owner"
)

// history is what the log says was done with each sender's mail, oldest first, by the address.
type history map[string][]pastMove

type pastMove struct {
	at        time.Time
	messageID string
	Precedent
}

// address is the lower-cased address of a log entry's sender, "name <address>" or the address.
func address(sender string) string {
	if i := strings.LastIndexByte(sender, '<'); i >= 0 && strings.HasSuffix(sender, ">") {
		sender = sender[i+1 : len(sender)-1]
	}
	return strings.ToLower(sender)
}

// newHistory reads entries, oldest first. A message put back counts as moved back, whether the
// owner moved it or asked Claude to.
func newHistory(entries []entry, folders []pbmail.Folder) history {
	h := history{}
	for _, e := range entries {
		p := pastMove{at: e.at(), messageID: e.MessageID, Precedent: Precedent{Subject: subjectOut(e.Subject, false)}}
		switch {
		case e.Action == actMoved && e.State == stateDone && strings.EqualFold(e.FromFolder, "INBOX"):
			p.Done, p.Reason = choiceFor(folders, e.ToFolder).String(), clip(redact(e.Reason), maxReason)
		case e.Action == actMovedBack, e.Action == actPutBack && e.State == stateDone && strings.EqualFold(e.ToFolder, "INBOX"):
			p.Done = movedBackDone
		default:
			continue
		}
		if a := address(e.Sender); a != "" {
			h[a] = append(h[a], p)
		}
	}
	return h
}

// before is what was done with sender's mail before t, newest first: what a run at t would know.
// The owner's corrections come first, so that a sender's newer mail does not crowd them out, and
// a move the owner took back is left out: it did not stand.
func (h history) before(sender string, t time.Time) []Precedent {
	var corrected, stood []Precedent
	back := map[string]bool{}
	for _, p := range slices.Backward(h[address(sender)]) {
		switch {
		case !p.at.Before(t):
		case p.Done == movedBackDone:
			corrected = append(corrected, p.Precedent)
			back[p.messageID] = true
		case p.messageID == "" || !back[p.messageID]:
			stood = append(stood, p.Precedent)
		}
	}
	out := append(corrected, stood...)
	return out[:min(len(out), maxPrecedents)]
}

// logFrom reads the activity log from from until now, a few days to a command.
func (h *Handler) logFrom(ctx context.Context, s *session, from time.Time) ([]entry, error) {
	var entries []entry
	now := h.now()
	for ; from.Before(now); from = from.AddDate(0, 0, replayLogDays) {
		to := from.AddDate(0, 0, replayLogDays)
		if to.After(now) {
			to = now.Add(time.Second)
		}
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			part, err := h.readLog(c, from, to)
			entries = append(entries, part...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// writtenTo is every address the owner has sent mail to, lower-cased.
func (h *Handler) writtenTo(ctx context.Context, s *session) (map[string]bool, error) {
	out := map[string]bool{}
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		return c.SentRecipients(func(a imap.Address, _ *imap.Envelope) { out[strings.ToLower(a.Addr())] = true })
	})
	return out, err
}

// Replay judges the mail that postbox-mcp's runs have dealt with since since, and compares. It
// only reads: nothing is moved, flagged, marked read or logged, so an app password that can
// neither send nor delete is enough.
//
// A message counts as moved when the log says so and it is still where it was put, and as kept
// when it arrived in the Inbox after since and before the last run and is still there. What the
// owner moved by hand is in neither. Flags are as they are now, not as they were then.
func (h *Handler) Replay(ctx context.Context, mailbox, password string, since time.Time, judge Judge) (*Comparison, error) {
	s := &session{mailbox: mailbox, password: password}
	out := &Comparison{Since: since, Until: since}

	st, err := h.readInstructions(ctx, s)
	if err != nil {
		return nil, err
	}
	out.InstructionsChanged = st.inForce.saved

	entries, err := h.logFrom(ctx, s, since.AddDate(0, 0, -precedentDays))
	if err != nil {
		return nil, err
	}
	moves := map[string][]entry{} // by the folder the mail is in now
	unsubscribed := map[string]bool{}
	for _, e := range entries {
		if e.at().Before(since) {
			continue // for the senders' history only
		}
		switch {
		case e.Action == actUnsubscribed:
			unsubscribed[e.MessageID] = true
		case e.Action == actMoved && e.State == stateDone && !strings.EqualFold(e.FromFolder, "INBOX"):
			out.OtherFolders++
		case e.Action == actMoved && e.State == stateDone:
			moves[e.ToFolder] = append(moves[e.ToFolder], e)
		}
		if (e.Action == actMoved || e.Action == actSummaryFiled) && e.at().After(out.Until) {
			out.Until = e.at()
		}
	}

	var folders []pbmail.Folder
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		folders, _, err = c.FolderTree()
		return err
	})
	if err != nil {
		return nil, err
	}

	var items []replayItem
	for _, folder := range slices.Sorted(maps.Keys(moves)) {
		then := choiceFor(folders, folder)
		for part := range slices.Chunk(moves[folder], maxUIDs) {
			found, err := h.replayMoved(ctx, s, folder, then, part)
			if err != nil {
				return nil, err
			}
			out.Gone += len(part) - len(found)
			items = append(items, found...)
		}
	}
	left, err := h.replayKept(ctx, s, since, out.Until)
	if err != nil {
		return nil, err
	}
	items = append(items, left...)
	slices.SortStableFunc(items, func(a, b replayItem) int { return a.msg.Received.Compare(b.msg.Received) })

	past := newHistory(entries, folders)
	known, err := h.writtenTo(ctx, s)
	if err != nil {
		return nil, err
	}
	for i := range items {
		m := &items[i].msg
		m.WrittenTo, m.Earlier = known[address(m.Sender)], past.before(m.Sender, m.Received)
	}

	req := TriageRequest{Instructions: st.inForce.text, Folders: h.fileable(folders)}
	for _, it := range items {
		if !it.guarded {
			req.Messages = append(req.Messages, it.msg)
		}
	}
	verdicts := judge(ctx, req)
	if len(verdicts) != len(req.Messages) {
		return nil, errors.New("the judge did not answer every message")
	}
	for _, it := range items {
		c := Compared{
			Sender: it.msg.Sender, Subject: it.msg.Subject, Received: it.msg.Received,
			Then: it.then, ThenReason: it.reason, Guarded: it.guarded,
			Now: Verdict{Choice: Choice{Action: Keep}, Reason: "flagged or answered"},
		}
		if !it.guarded {
			c.Now, verdicts = settleVerdict(verdicts[0], it.msg, req.Folders), verdicts[1:]
		}
		was := unsubscribed[it.messageID]
		switch {
		case was && c.Now.Unsubscribe:
			out.Unsubscribed++
			out.UnsubscribedToo++
		case was:
			out.Unsubscribed++
		case c.Now.Unsubscribe:
			out.Unwanted++
		}
		out.Messages = append(out.Messages, c)
	}
	return out, nil
}

// settleVerdict holds a judge's answer to the server's rules. Anything that does not fit them
// leaves the message where it is.
func settleVerdict(v Verdict, m TriageMessage, folders []string) Verdict {
	keep := func(why string) Verdict {
		return Verdict{Choice: Choice{Action: Keep}, Reason: why, Unusable: v.Judged || v.Unusable, Unreachable: v.Unreachable}
	}
	if !v.Judged {
		return keep(cmp.Or(v.Reason, "no answer"))
	}
	switch v.Action {
	case Keep, Trash, Junk:
		v.Folder = ""
	case File:
		if !slices.Contains(folders, v.Folder) {
			return keep("filed in a folder that is not offered")
		}
	default:
		return keep("not an action")
	}
	// Only mail on its way to Trash is unsubscribed from: an unsubscribe cannot be undone, and
	// one sent for junk tells its sender the address is read.
	v.Unsubscribe = v.Unsubscribe && v.Action == Trash && m.CanUnsubscribe
	v.Reason = clip(v.Reason, maxReason)
	return v
}

type replayItem struct {
	msg       TriageMessage
	messageID string
	then      Choice
	reason    string
	guarded   bool
}

// replayMoved finds the messages of moves, all into folder, that are still there.
func (h *Handler) replayMoved(ctx context.Context, s *session, folder string, then Choice, moves []entry) ([]replayItem, error) {
	var out []replayItem
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		state, err := c.FolderState(folder)
		if pbmail.IsMissingFolder(err) {
			return nil
		}
		if err != nil {
			return err
		}
		byUID := map[imap.UID]entry{}
		for _, e := range moves {
			if e.ToUID != 0 && e.ToUIDValidity == state.UIDValidity {
				byUID[e.ToUID] = e
			}
		}
		if len(byUID) == 0 {
			return nil
		}
		items, err := h.replayItems(c, folder, slices.Collect(maps.Keys(byUID)))
		if err != nil {
			return err
		}
		for uid, it := range items {
			it.then, it.reason = then, byUID[uid].Reason
			out = append(out, it)
		}
		return nil
	})
	return out, err
}

// replayKept finds the messages that arrived in the Inbox from since until until and are still
// there, the server's own left out.
func (h *Handler) replayKept(ctx context.Context, s *session, since, until time.Time) ([]replayItem, error) {
	var uids []imap.UID
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		all, err := c.Find("INBOX", &imap.SearchCriteria{Since: since.AddDate(0, 0, -1)})
		if err != nil {
			return err
		}
		dates, err := c.Dated("INBOX", all)
		for uid, d := range dates {
			if !d.Before(since) && d.Before(until) {
				uids = append(uids, uid)
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []replayItem
	for part := range slices.Chunk(slices.Sorted(slices.Values(uids)), maxUIDs) {
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			items, err := h.replayItems(c, "INBOX", part)
			for _, it := range items {
				it.then = Choice{Action: Keep}
				out = append(out, it)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// replayItems reads what a judge is shown of uids in folder. The server's own messages and those
// that are gone are left out.
func (h *Handler) replayItems(c *pbmail.Conn, folder string, uids []imap.UID) (map[imap.UID]replayItem, error) {
	msgs, err := c.Messages(folder, uids)
	if err != nil {
		return nil, err
	}
	headers, err := c.Headers(folder, uids, unsubscribeHeaders...)
	if err != nil {
		return nil, err
	}
	dates, err := c.Dated(folder, uids)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range msgs {
		if id := m.MessageID(); id != "" {
			ids = append(ids, id)
		}
	}
	sent, err := c.SentFolder()
	if err != nil {
		return nil, err
	}
	answered := map[string]bool{}
	if sent != "" && len(ids) > 0 {
		if answered, err = c.AnsweredIn(sent, ids); err != nil {
			return nil, err
		}
	}
	out := map[imap.UID]replayItem{}
	for _, m := range msgs {
		if slices.Contains(m.Flags, kwSummary) {
			continue
		}
		var e entry
		e.describe(m)
		target, _ := oneClick(headers[m.UID])
		out[m.UID] = replayItem{
			messageID: e.MessageID,
			guarded:   m.Flagged || slices.Contains(m.Flags, imap.FlagAnswered) || answered[m.MessageID()],
			msg: TriageMessage{
				Sender: e.Sender, Subject: subjectOut(m.Subject, m.SubjectCut),
				// The time the mail arrived, which a move keeps; Date is the sender's.
				Received: dates[m.UID].UTC(), Unread: m.Unread,
				Attachments: len(m.Attachments) > 0, CanUnsubscribe: target != nil,
			},
		}
	}
	return out, nil
}

// choiceFor is the choice that puts mail in folder.
func choiceFor(folders []pbmail.Folder, folder string) Choice {
	switch folder {
	case roleFolder(folders, pbmail.RoleTrash):
		return Choice{Action: Trash}
	case roleFolder(folders, pbmail.RoleJunk):
		return Choice{Action: Junk}
	}
	return Choice{Action: File, Folder: folder}
}

// fileable lists the folders triage may file mail in: not the Inbox, Trash, Junk, Drafts or Sent,
// and not the server's own.
func (h *Handler) fileable(folders []pbmail.Folder) []string {
	var out []string
	for _, f := range folders {
		if f.Selectable && !h.ownFolder(f.Name) && (f.Role == "" || f.Role == pbmail.RoleArchive) {
			out = append(out, f.Name)
		}
	}
	return out
}
