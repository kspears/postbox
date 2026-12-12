package mailmcp

import (
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"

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
	actSummaryFiled        = "summary_filed"

	statePending = "pending"
	stateDone    = "done"
	stateFailed  = "failed"
)

const msgNoLog = "Could not write the activity log. Nothing was done."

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

// describe fills in the message an entry is about.
func (e *entry) describe(m pbmail.Message) {
	if len(m.From) > 0 {
		e.Sender = m.From[0].Email
		if m.From[0].Name != "" {
			e.Sender = m.From[0].Name + " <" + m.From[0].Email + ">"
		}
	}
	e.Subject = m.Subject
	e.MessageID = m.MessageID()
}

// logFolderName is the folder inside the server's folder that holds the activity log, so the
// instructions and summaries are not lost among log messages.
const logFolderName = "Activity log"

// logFolder is the full name of the log's folder.
func (h *Handler) logFolder(c *pbmail.Conn) (string, error) {
	delim, err := c.Delimiter()
	return h.cfg.Folder + delim + logFolderName, err
}

// logFolders are the folders the log is read from, oldest writes first: the server's folder,
// which held the log before it had its own folder and still does until prepare moves it, then
// the log's folder.
func (h *Handler) logFolders(c *pbmail.Conn) ([]string, error) {
	folder, err := h.logFolder(c)
	return []string{h.cfg.Folder, folder}, err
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
// A missing folder holds none.
func (h *Handler) readLog(c *pbmail.Conn, from, to time.Time) ([]entry, error) {
	folders, err := h.logFolders(c)
	if err != nil {
		return nil, err
	}
	var bodies [][]byte
	for _, folder := range folders {
		// The mail server counts days in its own time zone; a day either side covers it, and
		// the entries' own times decide.
		uids, err := c.WithFlag(folder, kwLog, from.AddDate(0, 0, -1), to.AddDate(0, 0, 2))
		if pbmail.IsMissingFolder(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		texts, err := c.Texts(folder, uids)
		if err != nil {
			return nil, err
		}
		slices.Sort(uids)
		for _, uid := range uids {
			bodies = append(bodies, texts[uid])
		}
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
