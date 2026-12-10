package mailmcp

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
)

const (
	msgNested           = "Folders can only be created at the top level."
	maxInstructions     = 5000
	instructionsSubject = "Cleanup instructions"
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
		var msg []byte
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			if in.ReplyTo != nil {
				raw, err := c.Raw(in.ReplyTo.Folder, in.ReplyTo.UID)
				if errors.Is(err, pbmail.ErrNotFound) || err == nil && raw == nil {
					return userError(fmt.Sprintf("No message %d in %s.", in.ReplyTo.UID, in.ReplyTo.Folder))
				}
				if err != nil {
					return folderError(err, in.ReplyTo.Folder)
				}
				o, err := compose.Parse(raw, in.ReplyTo.Folder, uint32(in.ReplyTo.UID))
				if err != nil {
					return err
				}
				// The quote leaves out what the original hides from a person, as reading does.
				if o.HTML != "" {
					o.Text = bodyText(o.HTML, true)
				}
				mode := compose.ModeReply
				if in.All {
					mode = compose.ModeReplyAll
				}
				d = compose.Respond(o, mode, []compose.Person{me})
				d.From = me
			}
			d.Text = in.Body + d.Text
			d.HTML = ""
			var err error
			if msg, err = compose.Build(d, now, nil); err != nil {
				return err
			}
			if err := h.limitCheck(c, now, "", 1, 0, 0); err != nil {
				return err
			}
			e.Subject = d.Subject
			e.Reason = "to " + recipients(d.To)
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
		return map[string]any{"folder": folder, "uid": uid}, nil
	})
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
	var emails []string
	for _, p := range people {
		emails = append(emails, p.Email)
	}
	return strings.Join(emails, ", ")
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
	case hasLink(in.Name):
		return nil, userError(msgReasonHasLink)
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
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": in.Name}, nil
	})
}

// instructionsState is what the server's folder holds: the instructions in force, the newest
// instructions message the owner has flagged (uid 0 when there is none), and the newest one
// waiting for the owner's flag (pendingUID 0 when there is none).
type instructionsState struct {
	uid, pendingUID   imap.UID
	text, pendingText string
	saved, pending    time.Time
	all               []imap.UID
}

// instructions reads the cleanup instructions. Text Claude saves takes effect only once the
// owner flags its message in a mail app: nothing this server offers can flag mail in its own
// folder, so one message read during a cleanup cannot change what every later one follows.
func (h *Handler) instructions(c *pbmail.Conn) (instructionsState, error) {
	var st instructionsState
	all, err := c.WithFlag(h.cfg.Folder, kwInstructions, time.Time{}, time.Time{})
	if pbmail.IsMissingFolder(err) || err == nil && len(all) == 0 {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.all = all
	flagged, err := c.WithFlag(h.cfg.Folder, imap.FlagFlagged, time.Time{}, time.Time{})
	if err != nil {
		return st, err
	}
	dates, err := c.Dated(h.cfg.Folder, all)
	if err != nil {
		return st, err
	}
	var newest imap.UID
	var newestAt time.Time
	for u, d := range dates {
		if newest == 0 || later(d, u, newestAt, newest) {
			newest, newestAt = u, d
		}
		if slices.Contains(flagged, u) && (st.uid == 0 || later(d, u, st.saved, st.uid)) {
			st.uid, st.saved = u, d
		}
	}
	if newest != st.uid {
		st.pendingUID, st.pending = newest, newestAt
	}
	texts, err := c.Texts(h.cfg.Folder, slices.DeleteFunc([]imap.UID{st.uid, st.pendingUID}, func(u imap.UID) bool { return u == 0 }))
	if err != nil {
		return st, err
	}
	st.text = strings.TrimRight(plainText(texts[st.uid]), "\n")
	st.pendingText = strings.TrimRight(plainText(texts[st.pendingUID]), "\n")
	return st, nil
}

// later orders messages by internal date, then UID.
func later(d time.Time, u imap.UID, than time.Time, thanUID imap.UID) bool {
	return d.After(than) || d.Equal(than) && u > thanUID
}

func (h *Handler) getInstructions(ctx context.Context, s *session, _ noArgs) (any, error) {
	var st instructionsState
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) (err error) {
		st, err = h.instructions(c)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"text": st.text, "changed": ""}
	if st.uid != 0 {
		out["changed"] = rfc3339(st.saved)
	}
	if st.pendingUID != 0 {
		out["pending"] = rfc3339(st.pending)
		out["pending_text"] = st.pendingText
	}
	return out, nil
}

type instructionsArgs struct {
	Text string `json:"text" jsonschema:"the whole of the new instructions, at most 5,000 characters"`
}

func (h *Handler) updateInstructions(ctx context.Context, s *session, in instructionsArgs) (any, error) {
	if utf8.RuneCountInString(in.Text) > maxInstructions {
		return nil, userError(fmt.Sprintf("Instructions can be at most %d characters.", maxInstructions))
	}
	if hasLink(in.Text) {
		return nil, userError(msgInstructionsHaveLink)
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) {
		now := h.now()
		e := newEntry(now, actInstructionsChanged)
		e.Text = in.Text
		var earlier []imap.UID
		started, saved := false, false
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			st, err := h.instructions(c)
			if err != nil {
				return err
			}
			// Earlier saves go to Trash, except the instructions in force until the owner
			// flags the new text.
			earlier = slices.DeleteFunc(st.all, func(u imap.UID) bool { return u == st.uid })
			if err := h.limitCheck(c, now, "", 1, 0, 0); err != nil {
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
