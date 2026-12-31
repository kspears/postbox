package mailmcp

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// Caps on save_draft's and create_folder's text, in characters; the request body limit
// (maxBody) is worked out from them.
const (
	maxSubject    = 200
	maxDraftBody  = 20_000
	maxAddress    = 320 // an address of at most 254 characters and a name
	maxRecipients = 50  // to and cc together
	maxFolderName = 100
)

const (
	msgNested           = "Folders can only be created at the top level."
	maxInstructions     = 5000
	instructionsSubject = "Cleanup instructions"
	msgAcceptToApply    = "Saved as a suggestion, not in force. The owner has a message in their Inbox with a link to the page in Postbox where they can read and accept it; tell them so."
	msgAcceptInSettings = "Saved as a suggestion, not in force. The owner can read and accept it in Postbox, under Settings, Daily triage; tell them so."
	msgFlagToApply      = "Saved, not yet in force. Tell the owner to flag the newest \"Cleanup instructions\" message in the %s folder to put it in force."
)

type draftArgs struct {
	To      []string  `json:"to,omitempty" jsonschema:"recipients' addresses, for a new message"`
	Cc      []string  `json:"cc,omitempty" jsonschema:"copied addresses, for a new message"`
	Subject string    `json:"subject,omitempty" jsonschema:"the subject, for a new message"`
	ReplyTo *replyRef `json:"reply_to,omitempty" jsonschema:"the message to reply to, instead of to, cc and subject"`
	All     bool      `json:"all,omitempty" jsonschema:"with reply_to: reply to everyone"`
	Body    string    `json:"body" jsonschema:"the plain-text body; a reply quotes the original below it"`
}

type replyRef struct {
	Folder string   `json:"folder"`
	UID    imap.UID `json:"uid"`
}

func (h *Handler) saveDraft(ctx context.Context, s *session, in draftArgs) (any, error) {
	if err := checkDraft(in); err != nil {
		return nil, err
	}
	me := compose.Person{Email: s.mailbox}
	d := compose.NewDraft(me)
	if in.ReplyTo == nil {
		if len(in.To) == 0 {
			return nil, userError("Give to, or reply_to.")
		}
		var err error
		if d.To, err = people(in.To); err != nil {
			return nil, err
		}
		if d.Cc, err = people(in.Cc); err != nil {
			return nil, err
		}
		if strings.ContainsAny(in.Subject, "\r\n") {
			return nil, userError("The subject must be one line.")
		}
		if hasLink(in.Subject) {
			return nil, userError(fmt.Sprintf(msgHasLink, "A new draft's subject")) // the summary shows it
		}
		d.Subject = in.Subject
	} else {
		if len(in.To) > 0 || len(in.Cc) > 0 || in.Subject != "" {
			return nil, userError("Give either reply_to, or to, cc and subject.")
		}
		if h.ownFolder(in.ReplyTo.Folder) {
			return nil, userError(msgOwnFolder)
		}
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) {
		now := h.now()
		e := newEntry(now, actDraftSaved)
		quoteCut := false
		if in.ReplyTo != nil {
			var err error
			if d, quoteCut, err = h.replyDraft(ctx, s, *in.ReplyTo, in.All, me); err != nil {
				return nil, err
			}
		}
		var msg []byte
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			d.Text = in.Body + d.Text
			d.HTML = ""
			var err error
			if msg, err = compose.Build(d, now, nil); err != nil {
				return err
			}
			if err := h.limitCheck(c, now, "", 1, 0, 0); err != nil {
				return err
			}
			e.describeDraft(d)
			if err := h.appendLog(c, s, []entry{e}); err != nil {
				return userError(msgNoLog)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		var folder string
		var uid imap.UID
		err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) (err error) {
			folder, uid, err = c.SaveDraft(msg, 0)
			return err
		})
		e.ToFolder, e.ToUID = folder, uid
		e.settle(err)
		h.finishLog(ctx, s, []entry{e})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"folder": folder, "uid": uid}
		if quoteCut {
			out["quote_truncated"] = true
		}
		return out, nil
	})
}

// replyHeaders are the original's header fields a reply is built from.
var replyHeaders = []string{"From", "Reply-To", "To", "Cc", "Subject", "Date", "Message-ID", "In-Reply-To", "References"}

// replyDraft starts a reply to the message at ref, quoting its text. It reads the original's
// header fields and body part alone, so replying to mail with large attachments reads none of
// them, and turns the body into text once the connection is back in the pool. quoteCut reports
// that the quote holds the body's start only (see bodyEnd).
func (h *Handler) replyDraft(ctx context.Context, s *session, ref replyRef, all bool, me compose.Person) (d *compose.Draft, quoteCut bool, err error) {
	var src pbmail.Source
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) (err error) {
		src, err = c.BodySource(ref.Folder, ref.UID, maxSourceBytes, replyHeaders...)
		return err
	})
	if err == nil && src.HeaderCut {
		return nil, false, userError(fmt.Sprintf("Message %d in %s has a header too long to reply to.", ref.UID, ref.Folder))
	}
	if errors.Is(err, pbmail.ErrNotFound) || err == nil && src.Header == nil {
		return nil, false, userError(fmt.Sprintf("No message %d in %s.", ref.UID, ref.Folder))
	}
	if err != nil {
		return nil, false, folderError(err, ref.Folder)
	}
	o, err := compose.ParseHeader(src.Header)
	if err != nil {
		return nil, false, err
	}
	// The quote leaves out what the original hides from a person, as reading does.
	var complex bool
	if src.HTML {
		res, err := convert(ctx, s.mailbox, job{Source: src.Text, HTML: true})
		if err != nil {
			return nil, false, err
		}
		o.Text, complex = res.Text, res.Cut || res.Failed
		if res.Failed {
			o.Text = msgConvertFailed
		}
	} else {
		o.Text = strings.ReplaceAll(src.Text, "\r\n", "\n")
	}
	mode := compose.ModeReply
	if all {
		mode = compose.ModeReplyAll
	}
	d = compose.Respond(o, mode, []compose.Person{me})
	d.From = me
	return d, src.Unreadable || bodyEnd(src, complex) != "", nil
}

// checkDraft refuses draft arguments past their caps, before anything reads them.
func checkDraft(in draftArgs) error {
	switch {
	case utf8.RuneCountInString(in.Body) > maxDraftBody:
		return userError(fmt.Sprintf("The body can be at most %d characters.", maxDraftBody))
	case utf8.RuneCountInString(in.Subject) > maxSubject:
		return userError(fmt.Sprintf("The subject can be at most %d characters.", maxSubject))
	case len(in.To)+len(in.Cc) > maxRecipients:
		return userError(fmt.Sprintf("Give at most %d recipients in to and cc together.", maxRecipients))
	}
	for _, a := range slices.Concat(in.To, in.Cc) {
		if utf8.RuneCountInString(a) > maxAddress {
			return userError(fmt.Sprintf("A recipient can be at most %d characters.", maxAddress))
		}
	}
	if in.ReplyTo != nil {
		return checkFolders(in.ReplyTo.Folder)
	}
	return nil
}

func people(addrs []string) ([]compose.Person, error) {
	out := []compose.Person{}
	for _, a := range addrs {
		p, err := mail.ParseAddress(a)
		if err != nil {
			return nil, userError(fmt.Sprintf("%q is not an email address.", a))
		}
		out = append(out, compose.Person{Name: p.Name, Email: p.Address})
	}
	return out, nil
}

func recipients(people []compose.Person) string {
	var b strings.Builder
	for i, p := range people {
		email := clipEmail(p.Email, maxEmail)
		if i > 0 {
			if b.Len()+len(email) > maxLogReason-50 {
				fmt.Fprintf(&b, ", %s %d more", cutMark, len(people)-i)
				break
			}
			b.WriteString(", ")
		}
		b.WriteString(email)
	}
	return b.String()
}

// limitCheck refuses a call that would pass today's limits; see dayCount.check. junkName is the
// Junk folder, needed only by a call that moves mail.
func (h *Handler) limitCheck(c *pbmail.Conn, now time.Time, junkName string, n, junk, folders int) error {
	log, err := h.readLog(c, dayStart(now), dayStart(now).Add(24*time.Hour))
	if err != nil {
		return err
	}
	return countDay(log, junkName).check(h.cfg.DailyLimit, n, junk, folders)
}

type createFolderArgs struct {
	Name   string `json:"name" jsonschema:"a top-level folder name"`
	Reason string `json:"reason" jsonschema:"why, in one line of at most 200 characters"`
}

func (h *Handler) createFolder(ctx context.Context, s *session, in createFolderArgs) (any, error) {
	in.Name = strings.TrimSpace(in.Name)
	var err error
	if in.Reason, err = checkReason(in.Reason); err != nil {
		return nil, err
	}
	switch {
	case in.Name == "" || strings.ContainsAny(in.Name, "\r\n"):
		return nil, userError("Give the folder a name.")
	case utf8.RuneCountInString(in.Name) > maxFolderName:
		return nil, userError(fmt.Sprintf("A folder name can be at most %d characters.", maxFolderName))
	case strings.ContainsFunc(in.Name, unicode.IsControl):
		return nil, userError("A folder name cannot contain control characters.")
	case hasLink(in.Name):
		return nil, userError(fmt.Sprintf(msgHasLink, "A reason or folder name"))
	case h.ownFolder(in.Name):
		return nil, userError(msgOwnFolder)
	case slices.ContainsFunc(specialNames, func(n string) bool { return strings.EqualFold(n, in.Name) }):
		return nil, userError(fmt.Sprintf("%s is a special folder's name.", in.Name))
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) {
		now := h.now()
		e := newEntry(now, actFolderCreated)
		e.ToFolder, e.Reason = in.Name, in.Reason
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			folders, delim, err := c.FolderTree()
			if err != nil {
				return err
			}
			if strings.Contains(in.Name, delim) {
				return userError(msgNested)
			}
			if slices.ContainsFunc(folders, func(f pbmail.Folder) bool { return strings.EqualFold(f.Name, in.Name) }) {
				return userError(fmt.Sprintf("A folder named %s exists.", in.Name))
			}
			if err := h.limitCheck(c, now, "", 1, 0, 1); err != nil {
				return err
			}
			if err := h.appendLog(c, s, []entry{e}); err != nil {
				return userError(msgNoLog)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			_, err := c.CreateFolder("", in.Name)
			return err
		})
		e.settle(err)
		h.finishLog(ctx, s, []entry{e})
		if errors.Is(err, pbmail.ErrFolderExists) {
			return nil, userError(fmt.Sprintf("A folder named %s exists.", in.Name))
		}
		if err := folderRefused(in.Name, err); err != nil {
			return nil, err
		}
		return map[string]any{"name": in.Name}, nil
	})
}

// folderRefused is err, or a plain message in its place when the mail server refused to create
// the folder name: its own text names no rule a caller can act on and carries its timings.
func folderRefused(name string, err error) error {
	var status *imap.Error
	if !errors.As(err, &status) || status.Type != imap.StatusResponseTypeNo {
		return err
	}
	return userError(fmt.Sprintf("The mail server refused to create a folder named %s. It may accept a shorter name.", name))
}

// instructionsVersion is one instructions message: uid 0 when there is none.
type instructionsVersion struct {
	uid   imap.UID
	saved time.Time
	text  string
}

// instructionsState is what the server's folder holds: every instructions message; the one
// in force, the newest the owner has flagged; and the newest of all when it is newer than that,
// waiting for the owner's flag.
type instructionsState struct {
	all              []imap.UID
	inForce, pending instructionsVersion
}

// locateInstructions finds the instructions messages, without reading them. Text Claude saves
// takes effect only once the owner flags its message in a mail app: nothing this server offers
// can flag mail in its own folder, so one message read during a cleanup cannot change what
// every later one follows.
func (h *Handler) locateInstructions(c *pbmail.Conn) (instructionsState, error) {
	var st instructionsState
	all, err := c.WithFlag(h.cfg.Folder, kwInstructions, time.Time{}, time.Time{})
	if pbmail.IsMissingFolder(err) || err == nil && len(all) == 0 {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.all = all
	flaggedUIDs, err := c.WithFlag(h.cfg.Folder, imap.FlagFlagged, time.Time{}, time.Time{})
	if err != nil {
		return st, err
	}
	flagged := map[imap.UID]bool{}
	for _, u := range flaggedUIDs {
		flagged[u] = true
	}
	dates, err := c.Dated(h.cfg.Folder, all)
	if err != nil {
		return st, err
	}
	var newest instructionsVersion
	for u, d := range dates {
		v := instructionsVersion{uid: u, saved: d}
		if v.after(newest) {
			newest = v
		}
		if flagged[u] && v.after(st.inForce) {
			st.inForce = v
		}
	}
	if newest.uid != st.inForce.uid {
		st.pending = newest
	}
	return st, nil
}

// after orders messages by internal date, then UID; any message is after none.
func (v instructionsVersion) after(than instructionsVersion) bool {
	return than.uid == 0 || v.saved.After(than.saved) || v.saved.Equal(than.saved) && v.uid > than.uid
}

// InstructionsStore is mailctl's side of the cleanup instructions: account.TriageClient. There a
// person puts text in force, in Postbox or the admin UI, and Claude only suggests it.
type InstructionsStore interface {
	Instructions(ctx context.Context, address string) (account.StoredInstructions, error)
	Suggest(ctx context.Context, address, text string) error
	Copy(ctx context.Context, address string, c account.InstructionsCopy) error
}

// readInstructions returns the instructions in force, and when newer text that waits was saved. The
// first look at a mailbox the store knows nothing of hands over what the mailbox holds.
func (h *Handler) readInstructions(ctx context.Context, s *session) (instructionsState, error) {
	if h.store == nil {
		return h.mailboxInstructions(ctx, s, false)
	}
	in, err := h.store.Instructions(ctx, s.mailbox)
	if errors.Is(err, account.ErrNotFound) { // an older mailctl
		return h.mailboxInstructions(ctx, s, false)
	}
	if err != nil {
		return instructionsState{}, err
	}
	if !in.Known {
		old, err := h.mailboxInstructions(ctx, s, true)
		if err != nil || old.inForce.uid == 0 && old.pending.uid == 0 {
			return instructionsState{}, err
		}
		if err := h.store.Copy(ctx, s.mailbox, account.InstructionsCopy{
			Text: old.inForce.text, Changed: old.inForce.saved, Suggestion: old.pending.text, Suggested: old.pending.saved,
		}); err != nil {
			return instructionsState{}, err
		}
		// Read again: someone may have saved text of their own meanwhile, which wins.
		if in, err = h.store.Instructions(ctx, s.mailbox); err != nil {
			return instructionsState{}, err
		}
		if !in.Suggested.IsZero() {
			if err := h.fileNotice(ctx, s, suggestedNotice(h.cfg.WebmailURL)); err != nil {
				h.logf(s.caller, s.mailbox, "notice", failure(err)) // it shows in Settings
			}
		}
	}
	return instructionsState{
		inForce: instructionsVersion{saved: in.Changed, text: compose.DropInvisible(in.Text)},
		pending: instructionsVersion{saved: in.Suggested},
	}, nil
}

// mailboxInstructions is locateInstructions with the text in force and, when asked for, the text
// that waits.
func (h *Handler) mailboxInstructions(ctx context.Context, s *session, pending bool) (instructionsState, error) {
	var st instructionsState
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		var err error
		if st, err = h.locateInstructions(c); err != nil {
			return err
		}
		want := []*instructionsVersion{&st.inForce}
		if pending {
			want = append(want, &st.pending)
		}
		for _, v := range want {
			if v.uid == 0 {
				continue
			}
			texts, err := c.Texts(h.cfg.Folder, []imap.UID{v.uid})
			if err != nil {
				return err
			}
			// The owner, who put the text in force, could not see an invisible character in it.
			v.text = compose.DropInvisible(strings.TrimRight(plainText(texts[v.uid]), "\n"))
		}
		return nil
	})
	return st, err
}

func (h *Handler) getInstructions(ctx context.Context, s *session, _ noArgs) (any, error) {
	st, err := h.readInstructions(ctx, s)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"text": st.inForce.text, "changed": ""}
	if !st.inForce.saved.IsZero() {
		out["changed"] = rfc3339(st.inForce.saved)
	}
	// Only the time: text no person accepted may have been prompted by a message, so it never reaches
	// Claude as the server's own words. The owner reads it in Postbox, or without a store in the summary.
	if !st.pending.saved.IsZero() {
		out["pending"] = rfc3339(st.pending.saved)
	}
	return out, nil
}

type instructionsArgs struct {
	Text string `json:"text" jsonschema:"the whole of the new instructions, at most 5,000 characters"`
}

func (h *Handler) updateInstructions(ctx context.Context, s *session, in instructionsArgs) (any, error) {
	sent := utf8.RuneCountInString(in.Text)
	if sent <= maxInstructions {
		in.Text = compose.DropInvisible(in.Text) // as get_instructions gives it back
	}
	if max(sent, utf8.RuneCountInString(in.Text)) > maxInstructions {
		return nil, userError(fmt.Sprintf("Instructions can be at most %d characters.", maxInstructions))
	}
	if hasLink(in.Text) {
		return nil, userError(fmt.Sprintf(msgHasLink, "Instructions"))
	}
	if h.store != nil {
		if _, err := h.store.Instructions(ctx, s.mailbox); !errors.Is(err, account.ErrNotFound) {
			return h.suggestInstructions(ctx, s, in.Text)
		} // else an older mailctl, which keeps none
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) {
		now := h.now()
		e := newEntry(now, actInstructionsChanged)
		e.Text = in.Text
		var earlier []imap.UID
		started, saved := false, false
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			st, err := h.locateInstructions(c)
			if err != nil {
				return err
			}
			// Earlier saves go to Trash, except the instructions in force until the owner
			// flags the new text.
			earlier = slices.DeleteFunc(st.all, func(u imap.UID) bool { return u == st.inForce.uid })
			if err := h.limitCheck(c, now, "", 1, 0, 0); err != nil {
				return err
			}
			// The instructions are written to the server's folder; make sure of it.
			if err := c.EnsureFolder(h.cfg.Folder); err != nil {
				return err
			}
			if err := h.appendLog(c, s, []entry{e}); err != nil {
				return userError(msgNoLog)
			}
			started = true
			msg := plainMessage(s.mailbox, "Mail cleanup", instructionsSubject, in.Text, now)
			e.ToFolder = h.cfg.Folder
			e.ToUID, e.ToUIDValidity, err = c.AppendMessage(h.cfg.Folder, msg, []imap.Flag{kwInstructions, imap.FlagSeen}, now)
			if err != nil {
				return err
			}
			// The new text is saved from here. Moving the earlier ones to Trash is tidying,
			// and the next change retries it.
			saved = true
			if len(earlier) > 0 {
				trash, err := c.RoleFolder(pbmail.RoleTrash)
				if err != nil {
					return err
				}
				if _, err := c.Move(h.cfg.Folder, earlier, trash); err != nil {
					return err
				}
			}
			return nil
		})
		if !started {
			return nil, err
		}
		if saved {
			err = nil // the text is saved; see above
		}
		e.settle(err)
		h.finishLog(ctx, s, []entry{e})
		if err != nil {
			return nil, err
		}
		return map[string]any{"saved": rfc3339(now), "in_force": false,
			"message": fmt.Sprintf(msgFlagToApply, h.cfg.Folder)}, nil
	})
}

// suggestInstructions is updateInstructions where the store keeps them.
func (h *Handler) suggestInstructions(ctx context.Context, s *session, text string) (any, error) {
	return h.logged(ctx, s, func(ctx context.Context) (any, error) {
		// Hands over what the mailbox holds first, so that the suggestion does not take its place.
		if _, err := h.readInstructions(ctx, s); err != nil {
			return nil, err
		}
		now := h.now()
		e := newEntry(now, actInstructionsSuggested)
		e.Text = text
		started := false
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			if err := h.limitCheck(c, now, "", 1, 0, 0); err != nil {
				return err
			}
			if err := c.EnsureFolder(h.cfg.Folder); err != nil {
				return err
			}
			if err := h.appendLog(c, s, []entry{e}); err != nil {
				return userError(msgNoLog)
			}
			started = true
			return nil
		})
		if !started {
			return nil, err
		}
		err = h.store.Suggest(ctx, s.mailbox, text)
		e.settle(err)
		h.finishLog(ctx, s, []entry{e})
		if err != nil {
			return nil, err
		}
		message := msgAcceptToApply
		if err := h.fileNotice(ctx, s, suggestedNotice(h.cfg.WebmailURL)); err != nil {
			h.logf(s.caller, s.mailbox, "notice", failure(err))
			message = msgAcceptInSettings
		}
		return map[string]any{"saved": rfc3339(now), "in_force": false, "message": message}, nil
	})
}
