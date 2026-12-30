package mailmcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/account"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// A notice is a message the server files in the Inbox when the cleanup instructions change or a
// change waits for the owner. Its link only opens the page in Postbox where a signed-in owner can
// read and accept the text. Following it changes nothing: mail scanners follow links, and Claude can
// read the Inbox. For the same reason a notice never holds the text.

type notice struct {
	kind          imap.Flag // a new notice replaces the ones of its kind
	subject, body string
}

// noticeTime is how a notice gives a time; the mailbox's own time zone is not known.
const noticeTime = "2 January 2006, 15:04 UTC"

func triagePage(webmail string) string {
	if webmail == "" {
		return "Sign in to Postbox and open Settings, Daily triage."
	}
	return webmail + "/#triage"
}

func suggestedNotice(webmail string) notice {
	return notice{kwSuggested, "New cleanup rules are waiting for you", fmt.Sprintf(
		"Claude suggests new rules for sorting your mail. They are not used until you accept them.\n\nRead them, then accept or discard them:\n%s\n\nIf you did not ask for this, discard them.\n", triagePage(webmail))}
}

func changedNotice(webmail, by string, at time.Time) notice {
	return notice{kwChanged, "Your cleanup rules were changed", fmt.Sprintf(
		"%s changed the rules for sorting your mail on %s. They are in use now.\n\nRead or change them:\n%s\n",
		by, at.UTC().Format(noticeTime), triagePage(webmail))}
}

// noticeChange tells the owner when someone else changed the instructions after the last run and
// before this one began.
func (h *Handler) noticeChange(ctx context.Context, mailbox, password string, last, start time.Time) error {
	if h.store == nil {
		return nil
	}
	in, err := h.store.Instructions(ctx, mailbox)
	if errors.Is(err, account.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if in.ChangedBy == "" || in.ChangedBy == account.OwnerPrefix+mailbox || in.ChangedBy == account.CopiedPrefix+mailbox || in.ChangedBy == mailbox || !in.Changed.After(last) || in.Changed.After(start) {
		return nil
	}
	return h.fileNotice(ctx, &session{mailbox: mailbox, password: password}, changedNotice(h.cfg.WebmailURL, in.ChangedBy, in.Changed))
}

// fileNotice puts n in the Inbox, unread, and moves earlier notices of its kind to Trash. An error
// means that n was not filed: the move is tidying, which the next notice does again.
func (h *Handler) fileNotice(ctx context.Context, s *session, n notice) error {
	return h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		earlier, err := c.WithFlag("INBOX", n.kind, time.Time{}, time.Time{})
		if err != nil {
			return err
		}
		now := h.now()
		msg := plainMessage(s.mailbox, "Mail cleanup", n.subject, n.body, now)
		if _, _, err := c.AppendMessage("INBOX", msg, []imap.Flag{kwNotice, n.kind}, now); err != nil || len(earlier) == 0 {
			return err
		}
		trash, err := c.RoleFolder(pbmail.RoleTrash)
		if err == nil {
			_, err = c.Move("INBOX", earlier, trash)
		}
		if err != nil {
			h.logf(s.caller, s.mailbox, "notice", "earlier ones not moved: "+failure(err))
		}
		return nil
	})
}

// ownMessage reports a message this server filed in the Inbox, which no tool acts on.
func ownMessage(flags []imap.Flag) bool {
	return slices.Contains(flags, kwSummary) || slices.Contains(flags, kwNotice)
}
