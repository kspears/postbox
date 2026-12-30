package mailmcp

import (
	"context"
	"errors"
	"net/url"
	"slices"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

type unsubscribeArgs struct {
	Folder string   `json:"folder" jsonschema:"the folder the message is in"`
	UID    imap.UID `json:"uid" jsonschema:"the message to unsubscribe from"`
}

func (h *Handler) unsubscribe(ctx context.Context, s *session, in unsubscribeArgs) (any, error) {
	if err := h.checkFolderArgs(in.Folder); err != nil {
		return nil, err
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) { return h.doUnsubscribe(ctx, s, in, false) })
}

const msgStays = "It was flagged, answered or moved back since."

const msgJunkUnsubscribe = "Mail in Junk is never unsubscribed from: it would tell the sender the address is read."

// doUnsubscribe makes the request. Triage's leaves a message alone that was flagged, answered or
// moved back since it was judged, as its moves do: an unsubscribe cannot be undone.
func (h *Handler) doUnsubscribe(ctx context.Context, s *session, in unsubscribeArgs, triage bool) (any, error) {
	now := h.now()
	e := newEntry(now, actUnsubscribed)
	e.FromFolder, e.FromUID = in.Folder, in.UID
	var target *url.URL
	reason := ""
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		folders, delim, err := c.FolderTree()
		if err != nil {
			return err
		}
		// Any domain can sign its own mail, so a request would only tell a spammer the address
		// is read. Mail Claude moved out of Junk carries kwFromJunk.
		if within(in.Folder, roleFolder(folders, pbmail.RoleJunk), delim) {
			return userError(msgJunkUnsubscribe)
		}
		msgs, err := c.Messages(in.Folder, []imap.UID{in.UID})
		if err != nil {
			return folderError(err, in.Folder)
		}
		if len(msgs) == 0 {
			return userError(msgNotThere)
		}
		if flags := msgs[0].Flags; triage && (msgs[0].Flagged || slices.Contains(flags, imap.FlagAnswered) || isKept(in.Folder, flags)) {
			return userError(msgStays)
		}
		if slices.Contains(msgs[0].Flags, kwSummary) {
			return userError(msgOwnFolder)
		}
		if slices.Contains(msgs[0].Flags, kwFromJunk) {
			return userError(msgJunkUnsubscribe)
		}
		e.describe(msgs[0])
		if err := h.limitCheck(c, now, "", 1, 0, 0); err != nil {
			return err
		}
		headers, err := c.Headers(in.Folder, []imap.UID{in.UID}, unsubscribeHeaders...)
		if err != nil {
			return err
		}
		var why string
		if target, why = oneClick(headers[in.UID]); target == nil {
			// No request is made, but the attempt is logged and counted all the same.
			e.Action, e.State, e.Reason, reason = actCouldNotUnsubscribe, stateDone, why, why
		}
		if err := h.appendLog(c, s, []entry{e}); err != nil {
			return errors.Join(userError(msgNoLog), err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if target != nil {
		e.State = stateDone
		if why := h.unsub.send(ctx, target); why != "" {
			e.Action, e.Reason, reason = actCouldNotUnsubscribe, why, why
		}
		h.finishLog(ctx, s, []entry{e})
	}
	if reason != "" {
		return map[string]any{"result": "could_not", "reason": reason}, nil
	}
	return map[string]any{"result": "unsubscribed"}, nil
}
