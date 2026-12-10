package mailmcp

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

const (
	maxNote          = 2000
	summarySubject   = "Cleanup summary"
	msgNoteHasLink   = "The note cannot contain a web address."
	msgReasonHasLink = "A reason or folder name cannot contain a web address."
	// msgInstructionsHaveLink: the summary shows the owner new instructions in full.
	msgInstructionsHaveLink = "Instructions cannot contain a web address."
	msgNothingToFile        = "Nothing changed. No summary filed."
)

type summaryArgs struct {
	Note string `json:"note" jsonschema:"a short note for the owner, at most 2,000 characters, with no web address"`
}

// movedBackOut names a message the owner moved back. Its sender and subject are left out: the
// answer is the server's own and is not wrapped, so nothing a sender wrote goes in it. Claude
// reads the message itself with read_conversation, which wraps it.
type movedBackOut struct {
	Folder string   `json:"folder"`
	UID    imap.UID `json:"uid"`
}

func (h *Handler) fileSummary(ctx context.Context, s *session, in summaryArgs) (any, error) {
	if utf8.RuneCountInString(in.Note) > maxNote {
		return nil, userError(fmt.Sprintf("The note can be at most %d characters.", maxNote))
	}
	if hasLink(in.Note) {
		return nil, userError(msgNoteHasLink)
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) { return h.doSummary(ctx, s, in.Note) })
}

func (h *Handler) doSummary(ctx context.Context, s *session, note string) (any, error) {
	now := h.now()
	out := struct {
		Filed     bool           `json:"filed"`
		MovedBack []movedBackOut `json:"moved_back"`
		Message   string         `json:"message,omitempty"`
	}{MovedBack: []movedBackOut{}}

	var trash, junk string
	var cover []entry
	started := false
	filed := newEntry(now, actSummaryFiled)
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		folders, _, err := c.FolderTree()
		if err != nil {
			return err
		}
		trash, junk = roleFolder(folders, pbmail.RoleTrash), roleFolder(folders, pbmail.RoleJunk)

		// Mail the owner moved back that nothing has marked yet.
		back, backUIDs, err := h.scanMovedBack(c, now)
		if err != nil {
			return err
		}
		since, err := h.lastSummary(c, now)
		if err != nil {
			return err
		}
		log, err := h.readLog(c, since, now.Add(24*time.Hour))
		if err != nil {
			return err
		}
		cover = append(covered(log), back...)
		if len(cover) == 0 {
			return nil
		}
		if err := h.appendLog(c, s, append(back, filed)); err != nil {
			return userError(msgNoLog)
		}
		started = true
		if len(backUIDs) > 0 {
			// Should this fail, the next move or summary finds the message again.
			c.SetFlag("INBOX", backUIDs, kwKept, true)
		}
		body := buildSummary(note, cover, trash, junk)
		msg := plainMessage(s.mailbox, "Mail cleanup", summarySubject, body, now)
		filed.ToFolder = "INBOX"
		filed.ToUID, filed.ToUIDValidity, err = c.AppendMessage("INBOX", msg, []imap.Flag{kwSummary}, now)
		return err
	})
	if err != nil && !started {
		return nil, err
	}
	if started {
		filed.settle(err)
		h.finishLog(ctx, s, []entry{filed})
		if err != nil {
			return nil, err
		}
		out.Filed = true
		for _, e := range cover {
			if e.Action == actMovedBack {
				out.MovedBack = append(out.MovedBack, movedBackOut{Folder: e.FromFolder, UID: e.FromUID})
			}
		}
	} else {
		out.Message = msgNothingToFile
	}

	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		return h.tidy(c, now, filed.ToUID, trash)
	})
	if err != nil && !out.Filed {
		return nil, err
	}
	if err != nil {
		// The summary is filed and its moved_back list must reach Claude; the next call
		// tidies again.
		log.Printf("mailbox=%s could not tidy old summaries and logs: %v", s.mailbox, err)
	}
	return out, nil
}

// domainLike matches a host name: labels joined by dots, ending in one of letters.
var domainLike = regexp.MustCompile(`[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}`)

// hasLink reports whether text Claude writes, which a summary shows the owner, holds a web
// address: a scheme, or a bare host name such as example.com/login, which mail apps make a
// link. The domain of an email address does not count: a reason often names the sender.
func hasLink(v string) bool {
	v = strings.ToLower(v)
	if strings.Contains(v, "://") {
		return true
	}
	for _, m := range domainLike.FindAllStringIndex(v, -1) {
		before, after := byte(' '), byte(' ')
		if m[0] > 0 {
			before = v[m[0]-1]
		}
		if m[1] < len(v) {
			after = v[m[1]]
		}
		if before != '@' && after != '@' && !isWordByte(after) {
			return true
		}
	}
	return false
}

func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_'
}

// lastSummary returns where to start reading the log for a summary: a day before the newest
// summary message still in the mailbox, whose "summary filed" entry is written just after it,
// or the log's whole lifetime when there is none.
func (h *Handler) lastSummary(c *pbmail.Conn, now time.Time) (time.Time, error) {
	since := now.Add(-logKeep)
	for _, folder := range []string{"INBOX", h.cfg.Folder} {
		uids, err := c.WithFlag(folder, kwSummary, time.Time{}, time.Time{})
		if pbmail.IsMissingFolder(err) {
			continue
		}
		if err != nil {
			return time.Time{}, err
		}
		if len(uids) == 0 {
			continue
		}
		dates, err := c.Dated(folder, uids)
		if err != nil {
			return time.Time{}, err
		}
		for _, d := range dates {
			if d := d.Add(-24 * time.Hour); d.After(since) {
				since = d
			}
		}
	}
	return since, nil
}

// scanMovedBack finds every Inbox message the owner moved back that is not yet marked kept,
// and makes its "moved back" entry.
func (h *Handler) scanMovedBack(c *pbmail.Conn, now time.Time) ([]entry, []imap.UID, error) {
	uids, err := c.WithFlag("INBOX", kwMoved, time.Time{}, time.Time{})
	if err != nil || len(uids) == 0 {
		return nil, nil, err
	}
	msgs, err := c.Messages("INBOX", uids)
	if err != nil {
		return nil, nil, err
	}
	var back []entry
	var backUIDs []imap.UID
	for _, m := range msgs {
		if !movedBack("INBOX", m.Flags) {
			continue
		}
		back = append(back, movedBackEntry(now, "INBOX", m))
		backUIDs = append(backUIDs, m.UID)
	}
	return back, backUIDs, nil
}

// tidy moves every earlier summary out of the Inbox to the server's folder, and to Trash every
// summary there filed more than 30 days ago and every log message more than 180 days old.
// latest is the summary just filed, or 0.
func (h *Handler) tidy(c *pbmail.Conn, now time.Time, latest imap.UID, trash string) error {
	earlier, err := c.WithFlag("INBOX", kwSummary, time.Time{}, time.Time{})
	if err != nil {
		return err
	}
	if latest == 0 && len(earlier) > 0 {
		// Nothing was filed: the newest summary stays in the Inbox.
		latest = slices.Max(earlier)
	}
	earlier = slices.DeleteFunc(earlier, func(u imap.UID) bool { return u == latest })
	if len(earlier) > 0 {
		if err := c.EnsureFolder(h.cfg.Folder); err != nil {
			return err
		}
		if _, err := c.Move("INBOX", earlier, h.cfg.Folder); err != nil {
			return err
		}
	}
	if trash == "" {
		return nil
	}
	for _, old := range []struct {
		flag imap.Flag
		keep time.Duration
	}{{kwSummary, summaryKeep}, {kwLog, logKeep}} {
		cutoff := now.Add(-old.keep)
		// BEFORE counts whole days on the server; a day's margin, then the exact dates decide.
		uids, err := c.WithFlag(h.cfg.Folder, old.flag, time.Time{}, cutoff.Add(24*time.Hour))
		if pbmail.IsMissingFolder(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(uids) == 0 {
			continue
		}
		dates, err := c.Dated(h.cfg.Folder, uids)
		if err != nil {
			return err
		}
		var due []imap.UID
		for uid, d := range dates {
			if d.Before(cutoff) {
				due = append(due, uid)
			}
		}
		if len(due) > 0 {
			if _, err := c.Move(h.cfg.Folder, due, trash); err != nil {
				return err
			}
		}
	}
	return nil
}
