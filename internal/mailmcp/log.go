package mailmcp

import (
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// Log actions and states (spec, "The activity log").
const (
	actMoved               = "moved"
	actPutBack             = "put_back"
	actMovedBack           = "moved_back"
	actUnsubscribed        = "unsubscribed"
	actCouldNotUnsubscribe = "could_not_unsubscribe"
	actDraftSaved          = "draft_saved"
	actFolderCreated       = "folder_created"
	actInstructionsChanged = "instructions_changed"
	// Suggested where mailctl keeps the instructions, for a person to accept.
	actInstructionsSuggested = "instructions_suggested"
	actSummaryFiled          = "summary_filed"

	statePending = "pending"
	stateDone    = "done"
	stateFailed  = "failed"
)

const (
	msgNoLog    = "Could not write the activity log. Nothing was done."
	msgNoOldLog = "Could not move the older activity log into its folder. Nothing was done; try again."
)

// entry is one line of the activity log. The last line for an id wins.
type entry struct {
	ID         string   `json:"id"`
	Time       string   `json:"time"`
	Action     string   `json:"action"`
	State      string   `json:"state"`
	FromFolder string   `json:"from_folder,omitempty"`
	FromUID    imap.UID `json:"from_uid,omitempty"`
	// FromUIDValidity lets restore trust FromUID for a move that never finished.
	FromUIDValidity uint32   `json:"from_uidvalidity,omitempty"`
	ToFolder        string   `json:"to_folder,omitempty"`
	ToUID           imap.UID `json:"to_uid,omitempty"`
	ToUIDValidity   uint32   `json:"to_uidvalidity,omitempty"`
	Tagged          *bool    `json:"tagged,omitempty"`
	Sender          string   `json:"sender,omitempty"`
	Subject         string   `json:"subject,omitempty"`
	MessageID       string   `json:"message_id,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	// Text is the new instructions of an instructions_changed entry.
	Text string `json:"text,omitempty"`
}

func (e entry) at() time.Time {
	t, _ := time.Parse(time.RFC3339, e.Time)
	return t
}

// newEntry starts an entry with a fresh id: the UTC date and ten random letters.
func newEntry(now time.Time, action string) entry {
	return entry{
		ID:     now.UTC().Format("20060102") + "-" + strings.ToLower(rand.Text()[:10]),
		Time:   rfc3339(now),
		Action: action,
		State:  statePending,
	}
}

// entryDay is the UTC day an entry id was made on.
func entryDay(id string) (time.Time, bool) {
	day, _, ok := strings.Cut(id, "-")
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102", day)
	return t, err == nil
}

// describe fills in the message an entry is about, each value cut as in a result (clip): an
// entry is written twice per move and read back by every logged call. Nothing matches on
// these values; restore finds a message by its folders and uids.
func (e *entry) describe(m pbmail.Message) {
	if len(m.From) > 0 {
		name, email := clip(m.From[0].Name, maxName), clipEmail(m.From[0].Email, maxEmail)
		e.Sender = email
		if name != "" {
			e.Sender = name + " <" + email + ">"
		}
	}
	e.Subject = logSubject(m.Subject, m.SubjectCut)
	e.MessageID = clip(m.MessageID(), maxMessageID)
}

// logSubject is a subject as the log keeps it: as it is when whole and within
// maxHeaderSubject, or else as subjectOut gives it. Cutting the original could split a card
// number, a code from its word or a link from its password, which activity's redaction would
// then miss; cut says the mail package already cut it.
func logSubject(v string, cut bool) string {
	if !cut && utf8.RuneCountInString(v) <= maxHeaderSubject {
		return v
	}
	return subjectOut(v, cut)
}

// maxLogReason caps an entry's reason, in characters. Claude's reasons are shorter, but a
// draft's names its recipients, whom a reply to everyone takes from the original's sender.
const maxLogReason = 1000

// describeDraft fills in a saved draft's subject and recipients, cut as describe cuts. The
// draft itself keeps every recipient.
func (e *entry) describeDraft(d *compose.Draft) {
	e.Subject = logSubject(d.Subject, false)
	e.Reason = clip("to "+recipients(d.To), maxLogReason)
}

// entryOut is an entry as activity shows it: the subject redacted, and the values a sender
// can write cut and without invisible characters, for entries written before that was done on the
// way in.
func entryOut(e entry) entry {
	e.Subject = subjectOut(e.Subject, false)
	e.markOlder()
	e.Sender = clip(e.Sender, maxName+maxEmail+3)
	e.Reason = clip(e.Reason, maxLogReason)
	e.MessageID = clip(e.MessageID, maxMessageID)
	e.Text = compose.DropInvisible(e.Text)
	if e.Action == actInstructionsSuggested {
		e.Text = "" // for the owner, in Postbox: a message may have prompted it
	}
	return e
}

// markOlder marks the addresses of an entry written before clipEmail marked them: the one a sender
// is or ends with, or every one of a draft's recipients when any reads otherwise, as an address can
// hold what stands between them. A name and an address can both hold a `<`, so what follows the
// first is judged as well, but for the spaces it starts with, which a name can have there.
func (e *entry) markOlder() {
	first, i := 0, 0
	if strings.HasSuffix(e.Sender, ">") { // a name stands before the address
		first, i = strings.IndexByte(e.Sender, '<')+1, strings.LastIndexByte(e.Sender, '<')+1
	}
	if readsOtherwise(e.Sender[i:]) || readsOtherwise(strings.TrimLeft(e.Sender[first:], " ")) {
		e.Sender = e.Sender[:i] + cutMark + e.Sender[i:]
	}
	if to, ok := strings.CutPrefix(e.Reason, "to "); ok && e.Action == actDraftSaved && readsOtherwise(to) {
		e.Reason = "to " + cutMark + strings.ReplaceAll(to, ", ", ", "+cutMark)
	}
}

// logFolderName is the folder inside the server's folder that holds the activity log, so the
// instructions and summaries are not lost among log messages.
const logFolderName = "Activity log"

// logFolder is the full name of the log's folder. It rests on the mail server's hierarchy
// delimiter, which does not change, so it is worked out once.
func (h *Handler) logFolder(c *pbmail.Conn) (string, error) {
	if name := h.logName.Load(); name != nil {
		return *name, nil
	}
	_, delim, err := c.FolderTree()
	if err != nil {
		return "", err
	}
	name := h.cfg.Folder + delim + logFolderName
	h.logName.Store(&name)
	return name, nil
}

// moveOldLog moves the log messages written to the server's folder before the log had a folder
// of its own into the log's folder, once per mailbox since start. logged runs it under the
// mailbox's lock before every logged action, so no entry is written before the older ones are
// in place and the log is read from the log's folder alone.
func (h *Handler) moveOldLog(c *pbmail.Conn, s *session) error {
	if _, done := h.logMoved.Load(s.mailbox); done {
		return nil
	}
	folder, err := h.logFolder(c)
	if err != nil {
		return err
	}
	old, err := c.WithFlag(h.cfg.Folder, kwLog, time.Time{}, time.Time{})
	if err != nil && !pbmail.IsMissingFolder(err) {
		return err
	}
	if len(old) > 0 {
		if err := c.EnsureFolder(folder); err != nil {
			return err
		}
		if _, err := c.Move(h.cfg.Folder, old, folder); err != nil {
			return err
		}
	}
	h.logMoved.Store(s.mailbox, struct{}{})
	return nil
}

// appendLog adds one log message holding entries to the log's folder, creating the folder
// the first time. JSON escapes every line break, so no value can start a line of its own.
func (h *Handler) appendLog(c *pbmail.Conn, s *session, entries []entry) error {
	if len(entries) == 0 {
		return nil
	}
	var b strings.Builder
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	folder, err := h.logFolder(c)
	if err != nil {
		return err
	}
	now := h.now()
	msg := plainMessage(s.mailbox, "Mail cleanup", "Activity log: "+now.UTC().Format(time.DateOnly), b.String(), now)
	// Made first, not on a refused APPEND: a message over 4 KB is a synchronizing literal, and a
	// refusal before it is sent does not come back as a missing folder.
	if err := c.EnsureFolder(folder); err != nil {
		return err
	}
	_, _, err = c.AppendMessage(folder, msg, []imap.Flag{kwLog, imap.FlagSeen}, now)
	return err
}

// readLog returns the entries written from from until to, in the order they were written.
// A missing log folder holds none.
func (h *Handler) readLog(c *pbmail.Conn, from, to time.Time) ([]entry, error) {
	folder, err := h.logFolder(c)
	if err != nil {
		return nil, err
	}
	// The mail server counts days in its own time zone; a day either side covers it, and the
	// entries' own times decide.
	uids, err := c.WithFlag(folder, kwLog, from.AddDate(0, 0, -1), to.AddDate(0, 0, 2))
	if pbmail.IsMissingFolder(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	texts, err := c.Texts(folder, uids)
	if err != nil {
		return nil, err
	}
	slices.Sort(uids)
	bodies := make([][]byte, len(uids))
	for i, uid := range uids {
		bodies[i] = texts[uid]
	}
	return parseLog(bodies, from, to), nil
}

// parseLog reads log message bodies, oldest first, into the entries written from from until
// to. The last line for an id wins; a line that is not an entry is skipped.
func parseLog(bodies [][]byte, from, to time.Time) []entry {
	var out []entry
	at := map[string]int{}
	for _, body := range bodies {
		for line := range strings.SplitSeq(plainText(body), "\n") {
			var e entry
			if json.Unmarshal([]byte(line), &e) != nil || e.ID == "" {
				continue
			}
			if i, ok := at[e.ID]; ok {
				out[i] = e
				continue
			}
			t := e.at()
			if t.Before(from) || !t.Before(to) {
				continue
			}
			at[e.ID] = len(out)
			out = append(out, e)
		}
	}
	return out
}

// settle sets an entry's final state from the outcome of its action.
func (e *entry) settle(err error) {
	e.State = stateDone
	if err != nil {
		e.State, e.Reason = stateFailed, failure(err)
	}
}

// movedBackEntry is the log entry for a message the owner moved back to folder.
func movedBackEntry(now time.Time, folder string, m pbmail.Message) entry {
	e := newEntry(now, actMovedBack)
	e.State, e.FromFolder, e.FromUID = stateDone, folder, m.UID
	e.describe(m)
	return e
}
