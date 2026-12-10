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
			if err := h.limitCheck(c, now, 1, 0, 0); err != nil {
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
		e.State = stateDone
		if err != nil {
			e.State, e.Reason = stateFailed, failure(err)
		}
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

// limitCheck refuses an action past today's limits, reading today's log.
func (h *Handler) limitCheck(c *pbmail.Conn, now time.Time, n, junk, folders int) error {
	log, err := h.readLog(c, dayStart(now), dayStart(now).Add(24*time.Hour))
	if err != nil {
		return err
	}
	return countDay(log, "").check(h.cfg.DailyLimit, n, junk, folders)
}

type createFolderArgs struct {
	Name   string `json:"name" jsonschema:"a top-level folder name"`
	Reason string `json:"reason" jsonschema:"why, in one line of at most 200 characters"`
}

func (h *Handler) createFolder(ctx context.Context, s *session, in createFolderArgs) (any, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.Reason = strings.TrimSpace(in.Reason)
	switch {
	case in.Name == "" || strings.ContainsAny(in.Name, "\r\n"):
		return nil, userError("Give the folder a name.")
	case in.Reason == "" || strings.ContainsAny(in.Reason, "\r\n") || utf8.RuneCountInString(in.Reason) > maxReason:
		return nil, userError(msgBadReason)
	case hasLink(in.Name) || hasLink(in.Reason):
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
			delim, err := c.Delimiter()
			if err != nil {
				return err
			}
			if strings.Contains(in.Name, delim) {
				return userError(msgNested)
			}
			folders, err := c.Folders()
			if err != nil {
				return err
			}
			if slices.ContainsFunc(folders, func(f pbmail.Folder) bool { return strings.EqualFold(f.Name, in.Name) }) {
				return userError(fmt.Sprintf("A folder named %s exists.", in.Name))
			}
			if err := h.limitCheck(c, now, 1, 0, 1); err != nil {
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
		e.State = stateDone
		if err != nil {
			e.State, e.Reason = stateFailed, failure(err)
		}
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

// instructions finds the cleanup instructions: of the messages carrying the keyword in the
// server's folder, the one with the latest internal date. uid is 0 when there are none.
func (h *Handler) instructions(c *pbmail.Conn) (uid imap.UID, text string, saved time.Time, all []imap.UID, err error) {
	all, err = c.WithFlag(h.cfg.Folder, kwInstructions, time.Time{}, time.Time{})
	if pbmail.IsMissingFolder(err) || err == nil && len(all) == 0 {
		return 0, "", time.Time{}, nil, nil
	}
	if err != nil {
		return 0, "", time.Time{}, nil, err
	}
	dates, err := c.Dated(h.cfg.Folder, all)
	if err != nil {
		return 0, "", time.Time{}, nil, err
	}
	for u, d := range dates {
		if uid == 0 || d.After(saved) || d.Equal(saved) && u > uid {
			uid, saved = u, d
		}
	}
	texts, err := c.Texts(h.cfg.Folder, []imap.UID{uid})
	if err != nil {
		return 0, "", time.Time{}, nil, err
	}
	return uid, strings.TrimRight(plainText(texts[uid]), "\n"), saved, all, nil
}

func (h *Handler) getInstructions(ctx context.Context, s *session, _ noArgs) (any, error) {
	var text, changed string
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		uid, t, saved, _, err := h.instructions(c)
		if uid != 0 {
			text, changed = t, rfc3339(saved)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"text": text, "changed": changed}, nil
}

type instructionsArgs struct {
	Text string `json:"text" jsonschema:"the whole of the new instructions, at most 5,000 characters"`
}

func (h *Handler) updateInstructions(ctx context.Context, s *session, in instructionsArgs) (any, error) {
	if utf8.RuneCountInString(in.Text) > maxInstructions {
		return nil, userError(fmt.Sprintf("Instructions can be at most %d characters.", maxInstructions))
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) {
		now := h.now()
		e := newEntry(now, actInstructionsChanged)
		e.Text = in.Text
		var earlier []imap.UID
		started, saved := false, false
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			var err error
			if _, _, _, earlier, err = h.instructions(c); err != nil {
				return err
			}
			if err := h.limitCheck(c, now, 1, 0, 0); err != nil {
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
			// The new text is in force from here: get_instructions reads the latest. Moving
			// the earlier ones to Trash is tidying, and the next change retries it.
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
		e.State = stateDone
		if err != nil && !saved {
			e.State, e.Reason = stateFailed, failure(err)
		}
		h.finishLog(ctx, s, []entry{e})
		if e.State == stateFailed {
			return nil, err
		}
		return map[string]any{"changed": rfc3339(now)}, nil
	})
}
