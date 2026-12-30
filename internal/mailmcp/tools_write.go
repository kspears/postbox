package mailmcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

const (
	msgNoDelete     = `This app password cannot move or delete mail. Create one with "Can delete mail" ticked.`
	msgUseRestore   = "Use restore to put mail back in the Inbox."
	msgCannotTag    = "This folder cannot tag messages, so nothing was moved from it."
	msgBadReason    = "Give a reason of one line, at most 200 characters."
	msgOutOfInbox   = "The folder it came from no longer exists, so it went to the Inbox."
	msgNotAMove     = "No move with this id."
	msgNotThere     = "It is no longer where the log says."
	maxReason       = 200
	maxEntryID      = 64 // an id is 19 characters (newEntry)
	maxActivity     = 500
	loggedTimeout   = 2 * time.Minute
	finishTimeout   = 30 * time.Second
	msgNotTried     = "Not tried: the call ran out of time."
	msgNeverMoved   = "It was never moved."
	msgServerAbsent = "The mail server is not answering."
)

// logged runs a logged tool's body under the mailbox's lock, once the Inbox shows that the
// app password may delete and older log messages are in the log's folder. The body runs apart
// from the request's cancellation, with a deadline of its own: a caller that gives up mid-call
// must not leave a move with no final log line.
func (h *Handler) logged(ctx context.Context, s *session, body func(context.Context) (any, error)) (any, error) {
	unlock := h.locks.lock(s.mailbox)
	defer unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loggedTimeout)
	defer cancel()
	var state pbmail.FolderState
	var moveErr error
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) (err error) {
		state, err = c.FolderState("INBOX")
		if err != nil || !state.CanDelete {
			return err
		}
		moveErr = h.moveOldLog(c, s)
		return moveErr
	})
	if moveErr != nil {
		return nil, errors.Join(userError(msgNoOldLog), moveErr)
	}
	if err != nil {
		return nil, err
	}
	if !state.CanDelete {
		return nil, userError(msgNoDelete)
	}
	return body(ctx)
}

// finishLog appends the final lines of a logged call, trying once more if the first try
// fails. It has a deadline of its own, so a call that used up its time still records what it
// did. If both tries fail the entries stay pending, which activity shows.
func (h *Handler) finishLog(ctx context.Context, s *session, entries []entry) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	for range 2 {
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error { return h.appendLog(c, s, entries) })
		if err == nil {
			return
		}
	}
	log.Printf("mailbox=%s could not write the final log lines of %d entries; they stay pending", s.mailbox, len(entries))
}

// outOfTime reports whether a logged call should stop starting new work, leaving the rest of
// its deadline to finish what it began.
func outOfTime(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && time.Until(deadline) < finishTimeout
}

type moveArgs struct {
	Folder string     `json:"folder" jsonschema:"the folder the messages are in"`
	UIDs   []imap.UID `json:"uids" jsonschema:"the messages, at most 50"`
	To     string     `json:"to" jsonschema:"trash, junk, archive or a folder's full name"`
	Reason string     `json:"reason" jsonschema:"why, in one line of at most 200 characters"`
}

type moveOut struct {
	UID    imap.UID `json:"uid"`
	Result string   `json:"result"`
	ID     string   `json:"id,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

func (h *Handler) move(ctx context.Context, s *session, in moveArgs) (any, error) {
	if err := h.checkFolderArgs(in.Folder, in.To); err != nil {
		return nil, err
	}
	if strings.EqualFold(in.To, "INBOX") {
		return nil, userError(msgUseRestore)
	}
	if len(in.UIDs) == 0 || len(in.UIDs) > maxUIDs {
		return nil, userError("Give between 1 and 50 uids.")
	}
	in.UIDs = unique(in.UIDs)
	var err error
	if in.Reason, err = checkReason(in.Reason); err != nil {
		return nil, err
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) { return h.doMove(ctx, s, in, nil) })
}

// doMove makes a move. Triage gives a reason for each message in reasons, and its moves leave a
// message that was flagged or answered since it was judged; reasons is nil for a tool call.
func (h *Handler) doMove(ctx context.Context, s *session, in moveArgs, reasons map[imap.UID]string) (map[string][]moveOut, error) {
	now := h.now()
	results := map[imap.UID]moveOut{}
	var dest string
	var pending []entry
	var movable []imap.UID
	var fromJunk bool
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		folders, delim, err := c.FolderTree()
		if err != nil {
			return err
		}
		fromJunk = within(in.Folder, roleFolder(folders, pbmail.RoleJunk), delim)
		var junkMove bool
		if dest, junkMove, err = destination(c, folders, in.To); err != nil {
			return err
		}
		if dest == in.Folder {
			return userError(fmt.Sprintf("The messages are already in %s.", dest))
		}
		var fromValidity uint32
		for _, f := range []string{in.Folder, dest} {
			state, err := c.FolderState(f)
			if err != nil {
				return folderError(err, f)
			}
			if !state.CanTag {
				return userError(msgCannotTag)
			}
			if f == in.Folder {
				fromValidity = state.UIDValidity
			}
		}
		msgs, err := c.Messages(in.Folder, in.UIDs)
		if err != nil {
			return folderError(err, in.Folder)
		}
		found := map[imap.UID]pbmail.Message{}
		for _, m := range msgs {
			found[m.UID] = m
		}
		var back []entry
		var backUIDs []imap.UID
		for _, uid := range in.UIDs {
			m, ok := found[uid]
			switch {
			case !ok:
				results[uid] = moveOut{UID: uid, Result: "not_found"}
			case slices.Contains(m.Flags, kwSummary):
				results[uid] = moveOut{UID: uid, Result: "failed", Reason: msgOwnFolder}
			case movedBack(in.Folder, m.Flags):
				back = append(back, movedBackEntry(now, in.Folder, m))
				backUIDs = append(backUIDs, uid)
				results[uid] = moveOut{UID: uid, Result: "kept"}
			case isKept(in.Folder, m.Flags):
				results[uid] = moveOut{UID: uid, Result: "kept"}
			case reasons != nil && (m.Flagged || slices.Contains(m.Flags, imap.FlagAnswered)):
				results[uid] = moveOut{UID: uid, Result: "kept"}
			default:
				e := newEntry(now, actMoved)
				e.FromFolder, e.FromUID, e.ToFolder, e.Reason = in.Folder, uid, dest, in.Reason
				if reasons != nil {
					e.Reason = reasons[uid]
				}
				e.FromUIDValidity = fromValidity
				e.describe(m)
				pending = append(pending, e)
				movable = append(movable, uid)
			}
		}
		if len(movable) > 0 {
			junkName := roleFolder(folders, pbmail.RoleJunk)
			if junkMove {
				junkName = dest // it may have been created just now
			}
			junk := countDay(pending, junkName).junk // the rule the day's count uses
			if err := h.limitCheck(c, now, junkName, len(movable), junk, 0); err != nil {
				return err
			}
		}
		if err := h.appendLog(c, s, slices.Concat(pending, back)); err != nil {
			return errors.Join(userError(msgNoLog), err)
		}
		if len(backUIDs) > 0 {
			// Should this fail, the next move or summary finds the message again.
			c.SetFlag(in.Folder, backUIDs, kwKept, true)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// One call per message, so that a long batch is not cut off by one command's time limit.
	for i, uid := range movable {
		e := &pending[i]
		if outOfTime(ctx) {
			e.State, e.Reason = stateFailed, msgNotTried
			results[uid] = moveOut{UID: uid, Result: "failed", ID: e.ID, Reason: e.Reason}
			continue
		}
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			moved, err := c.Move(in.Folder, []imap.UID{uid}, dest)
			if err != nil || len(moved.UIDs) == 0 {
				return err
			}
			e.ToUID, e.ToUIDValidity = moved.UIDs[0], moved.UIDValidity
			if e.ToUIDValidity == 0 {
				if state, err := c.FolderState(dest); err == nil {
					e.ToUIDValidity = state.UIDValidity
				}
			}
			tagged := c.SetFlag(dest, []imap.UID{e.ToUID}, kwMoved, true) == nil
			if fromJunk { // so unsubscribe refuses it wherever it goes
				tagged = c.SetFlag(dest, []imap.UID{e.ToUID}, kwFromJunk, true) == nil && tagged
			}
			if reasons != nil && !strings.EqualFold(in.Folder, "INBOX") {
				tagged = c.SetFlag(dest, []imap.UID{e.ToUID}, kwExpired, true) == nil && tagged
			}
			e.Tagged = &tagged
			return nil
		})
		switch {
		case err != nil:
			e.State, e.Reason = stateFailed, failure(err)
			results[uid] = moveOut{UID: uid, Result: "failed", ID: e.ID, Reason: e.Reason}
		case e.ToUID == 0:
			e.State, e.Reason = stateFailed, msgNotThere
			results[uid] = moveOut{UID: uid, Result: "not_found", ID: e.ID}
		default:
			e.State = stateDone
			if !*e.Tagged {
				e.Reason += " (moved, but could not be tagged)"
			}
			results[uid] = moveOut{UID: uid, Result: "moved", ID: e.ID}
		}
	}
	h.finishLog(ctx, s, pending)

	out := make([]moveOut, 0, len(in.UIDs))
	for _, uid := range in.UIDs {
		out = append(out, results[uid])
	}
	return map[string][]moveOut{"results": out}, nil
}

// movedBack reports whether a message is one the owner moved back to the Inbox that the
// server has not yet marked kept.
func movedBack(folder string, flags []imap.Flag) bool {
	return strings.EqualFold(folder, "INBOX") && slices.Contains(flags, kwMoved) && !slices.Contains(flags, kwKept)
}

// destination resolves a move's to: a role, or an existing folder's full name. It also reports
// whether the destination is the Junk folder, which has a daily limit of its own.
func destination(c *pbmail.Conn, folders []pbmail.Folder, to string) (string, bool, error) {
	junk := roleFolder(folders, pbmail.RoleJunk)
	if role := pbmail.Role(strings.ToLower(to)); slices.Contains([]pbmail.Role{pbmail.RoleTrash, pbmail.RoleJunk, pbmail.RoleArchive}, role) {
		if name := roleFolder(folders, role); name != "" {
			return name, role == pbmail.RoleJunk, nil
		}
		name, err := c.RoleFolder(role)
		return name, role == pbmail.RoleJunk, err
	}
	for _, f := range folders {
		if f.Name == to && f.Selectable {
			return to, to == junk, nil
		}
	}
	return "", false, userError(fmt.Sprintf("No folder named %s.", to))
}

func roleFolder(folders []pbmail.Folder, role pbmail.Role) string {
	for _, f := range folders {
		if f.Role == role {
			return f.Name
		}
	}
	return ""
}

// failure is a failed action's reason for the log and the result.
func failure(err error) string {
	if errors.Is(err, pbmail.ErrUnreachable) {
		return msgServerAbsent
	}
	return plainLine(err.Error())
}

type restoreArgs struct {
	Entries []string `json:"entries,omitempty" jsonschema:"ids of moved entries from activity, at most 50, moved since 00:00 UTC yesterday"`
	Since   string   `json:"since,omitempty" jsonschema:"an RFC 3339 time no earlier than 00:00 UTC yesterday: put back every message moved after it"`
}

type restoreOut struct {
	Entry  string `json:"entry"`
	Result string `json:"result"`
	Folder string `json:"folder,omitempty"`
	Note   string `json:"note,omitempty"`
}

func (h *Handler) restore(ctx context.Context, s *session, in restoreArgs) (any, error) {
	if (len(in.Entries) == 0) == (in.Since == "") {
		return nil, userError("Give either entries or since.")
	}
	if len(in.Entries) > maxUIDs {
		return nil, userError("Give at most 50 entries.")
	}
	for _, id := range in.Entries {
		if len(id) > maxEntryID {
			return nil, userError(fmt.Sprintf("An entry id can be at most %d characters. Use the ids activity gives.", maxEntryID))
		}
	}
	in.Entries = unique(in.Entries)
	since, err := parseTime(in.Since, time.Time{})
	if err != nil {
		return nil, err
	}
	if in.Since != "" && since.Before(restoreFrom(h.now())) {
		return nil, userError(msgRestoreSince)
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) { return h.doRestore(ctx, s, in.Entries, since) })
}

// putBack is one message restore will move: where it is now and where it goes.
type putBack struct {
	moved  entry
	folder string
	uid    imap.UID
	dest   string
	note   string
	log    entry
}

func (h *Handler) doRestore(ctx context.Context, s *session, ids []string, since time.Time) (any, error) {
	now := h.now()
	var out []restoreOut
	var moves []entry
	var folders []pbmail.Folder
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		var err error
		if folders, _, err = c.FolderTree(); err != nil {
			return err
		}
		if len(ids) == 0 {
			log, err := h.readLog(c, since, now.Add(time.Second))
			for _, e := range log {
				// Checked again here: waiting for the mailbox lock may have crossed midnight.
				if e.Action == actMoved && e.at().After(since) && !e.at().Before(restoreFrom(now)) {
					moves = append(moves, e)
				}
			}
			return err
		}
		byID := map[string]entry{}
		read := map[time.Time]bool{}
		for _, id := range ids {
			day, ok := entryDay(id)
			if !ok || read[day] || day.Before(restoreFrom(now)) {
				continue
			}
			read[day] = true
			log, err := h.readLog(c, day, day.Add(24*time.Hour))
			if err != nil {
				return err
			}
			for _, e := range log {
				byID[e.ID] = e
			}
		}
		for _, id := range ids {
			if e, ok := byID[id]; ok && e.Action == actMoved && !e.at().Before(restoreFrom(now)) {
				moves = append(moves, e)
			} else if day, ok := entryDay(id); ok && day.Before(restoreFrom(now)) {
				out = append(out, restoreOut{Entry: id, Result: "not_found", Note: msgTooOld})
			} else {
				out = append(out, restoreOut{Entry: id, Result: "not_found", Note: msgNotAMove})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Find each message where the log says it is: where it went, or, for a move that never
	// finished, where it was.
	var todo []*putBack
	for _, m := range moves {
		if m.State == stateFailed {
			// Marking the message kept where it was would only make it unmovable. When the
			// mail server stopped answering mid-move, the move may have happened unrecorded.
			note := msgNeverMoved
			if m.Reason == msgServerAbsent {
				note = fmt.Sprintf("It may not have moved; if it did, it is in %s.", plainLine(m.ToFolder))
			}
			out = append(out, restoreOut{Entry: m.ID, Result: "not_found", Note: note})
			continue
		}
		if outOfTime(ctx) {
			out = append(out, restoreOut{Entry: m.ID, Result: "not_found", Note: msgNotTried})
			continue
		}
		p := &putBack{moved: m, folder: m.ToFolder, uid: m.ToUID, dest: m.FromFolder}
		if m.State != stateDone {
			p.folder, p.uid = m.FromFolder, m.FromUID
		}
		found := false
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			state, err := c.FolderState(p.folder)
			if pbmail.IsMissingFolder(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if m.State == stateDone && state.UIDValidity != m.ToUIDValidity ||
				m.State != stateDone && m.FromUIDValidity != 0 && state.UIDValidity != m.FromUIDValidity {
				return nil
			}
			msgs, err := c.Messages(p.folder, []imap.UID{p.uid})
			found = len(msgs) == 1
			return err
		})
		if err != nil {
			return nil, err
		}
		if !found {
			note := msgNotThere
			if m.State != stateDone {
				note = fmt.Sprintf("Not where it was; it may be in %s.", plainLine(m.ToFolder))
			}
			out = append(out, restoreOut{Entry: m.ID, Result: "not_found", Note: note})
			continue
		}
		if !slices.ContainsFunc(folders, func(f pbmail.Folder) bool { return f.Name == p.dest && f.Selectable }) {
			p.dest, p.note = "INBOX", msgOutOfInbox
		}
		p.log = newEntry(now, actPutBack)
		p.log.FromFolder, p.log.FromUID, p.log.ToFolder = p.folder, p.uid, p.dest
		p.log.Sender, p.log.Subject, p.log.MessageID = m.Sender, m.Subject, m.MessageID
		p.log.Reason = "restore of " + m.ID
		todo = append(todo, p)
	}
	var pending []entry
	for _, p := range todo {
		pending = append(pending, p.log)
	}
	if len(pending) > 0 {
		if err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error { return h.appendLog(c, s, pending) }); err != nil {
			return nil, userError(msgNoLog)
		}
	}

	for i, p := range todo {
		e := &pending[i]
		if outOfTime(ctx) {
			e.State, e.Reason = stateFailed, msgNotTried
			out = append(out, restoreOut{Entry: p.moved.ID, Result: "not_found", Note: msgNotTried})
			continue
		}
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			uid := p.uid
			if p.folder != p.dest {
				moved, err := c.Move(p.folder, []imap.UID{p.uid}, p.dest)
				if err != nil || len(moved.UIDs) == 0 {
					return err
				}
				uid = moved.UIDs[0]
			}
			e.ToUID = uid
			tagged := c.SetFlag(p.dest, []imap.UID{uid}, kwKept, true) == nil
			e.Tagged = &tagged
			return nil
		})
		switch {
		case err != nil:
			e.State, e.Reason = stateFailed, failure(err)
			out = append(out, restoreOut{Entry: p.moved.ID, Result: "not_found", Note: e.Reason})
		case e.ToUID == 0:
			e.State = stateFailed
			out = append(out, restoreOut{Entry: p.moved.ID, Result: "not_found", Note: msgNotThere})
		default:
			e.State = stateDone
			out = append(out, restoreOut{Entry: p.moved.ID, Result: "put_back", Folder: p.dest, Note: p.note})
		}
	}
	h.finishLog(ctx, s, pending)
	if out == nil {
		out = []restoreOut{}
	}
	return map[string]any{"results": out}, nil
}

const (
	msgBadTime      = "Give times in RFC 3339, such as 2026-12-09T08:00:00Z."
	msgRestoreSince = "since can go back no further than 00:00 UTC yesterday."
	msgTooOld       = "Moved before yesterday: the owner can move it back in a mail app."

	// maxActivityWindow bounds what one activity call reads, all of it in one command's time.
	maxActivityWindow = 7 * 24 * time.Hour
	msgActivityWindow = "Ask for at most 7 days of activity at a time."
)

// within reports whether folder is root or a folder inside it; false when root is empty.
func within(folder, root, delim string) bool {
	return root != "" && (folder == root || delim != "" && strings.HasPrefix(folder, root+delim))
}

// restoreFrom is the oldest move restore undoes: since 00:00 UTC yesterday. A put back trains
// the spam filter every mailbox shares when it crosses Junk, and is not counted, so a prompted
// call must not be able to undo older filing; the owner moves older mail back by hand.
func restoreFrom(now time.Time) time.Time {
	return dayStart(now).AddDate(0, 0, -1)
}

// parseTime reads an optional RFC 3339 argument, def when it is empty.
func parseTime(v string, def time.Time) (time.Time, error) {
	if v == "" {
		return def, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, userError(msgBadTime)
	}
	return t, nil
}

// checkReason trims a reason Claude gives and refuses one that is empty, longer than one line
// or 200 characters, or holds a web address.
func checkReason(v string) (string, error) {
	v = strings.TrimSpace(v)
	switch {
	case v == "" || strings.ContainsAny(v, "\r\n") || utf8.RuneCountInString(v) > maxReason:
		return "", userError(msgBadReason)
	case hasLink(v):
		return "", userError(fmt.Sprintf(msgHasLink, "A reason or folder name"))
	}
	return v, nil
}

type activityArgs struct {
	Since string `json:"since,omitempty" jsonschema:"an RFC 3339 time; default the start of yesterday, UTC"`
	Until string `json:"until,omitempty" jsonschema:"an RFC 3339 time; default now"`
}

func (h *Handler) activity(ctx context.Context, s *session, in activityArgs) (any, error) {
	now := h.now()
	since, err := parseTime(in.Since, dayStart(now).AddDate(0, 0, -1))
	if err != nil {
		return nil, err
	}
	until, err := parseTime(in.Until, now.Add(time.Second))
	if err != nil {
		return nil, err
	}
	if until.Sub(since) > maxActivityWindow {
		return nil, userError(msgActivityWindow)
	}
	var log []entry
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) (err error) {
		log, err = h.readLog(c, since, until)
		return err
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(log)
	slices.SortStableFunc(log, func(a, b entry) int { return cmp.Compare(b.Time, a.Time) })
	more := len(log) > maxActivity
	if more {
		log = log[:maxActivity]
	}
	if log == nil {
		log = []entry{}
	}
	// The log keeps subjects as they were; what the model reads is redacted like any mail text.
	for i := range log {
		log[i] = entryOut(log[i])
	}
	return wrapped{map[string]any{"entries": log, "more": more}}, nil
}

// unique returns vs without repeats, in their first order.
func unique[T comparable](vs []T) []T {
	seen := make(map[T]bool, len(vs))
	out := vs[:0:0]
	for _, v := range vs {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
