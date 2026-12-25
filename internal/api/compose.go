package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	netmail "net/mail"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/outbox"
	"github.com/kspears/postbox/internal/session"
	"github.com/kspears/postbox/internal/slots"
	"github.com/kspears/postbox/internal/store"
)

const (
	errTooLate = "too_late"
	// errSending: the draft is in its undo window; "Undo" is the way back to it.
	errSending = "sending"
	// errPartsUnclear: a copy of the message could lose a file (see mail.ErrUnclear).
	errPartsUnclear = "parts_unclear"
	// A draft with more files than the mail server can tell apart is not saved or sent.
	errTooManyFiles = "too_many_files"
)

// What a composer opens with.
type composerView struct {
	Draft      *compose.Draft   `json:"draft"`
	Identities []store.Identity `json:"identities"`
	// SizeLimit is the largest message the submission server accepts, in bytes; 0 when unknown.
	SizeLimit int64 `json:"sizeLimit"`
}

// people is identities as senders, the login address first.
func people(ids []store.Identity) []compose.Person {
	out := make([]compose.Person, len(ids))
	for i, id := range ids {
		out[i] = compose.Person{Name: id.Name, Email: id.Email}
	}
	return out
}

// sender is the identity d is from, or the login address when d names none of them.
func sender(ids []store.Identity, from compose.Person) compose.Person {
	id := ids[0]
	if i := slices.IndexFunc(ids, func(id store.Identity) bool { return strings.EqualFold(id.Email, from.Email) }); i >= 0 {
		id = ids[i]
	}
	return compose.Person{Name: id.Name, Email: id.Email}
}

// composer answers GET /api/compose?mode=new|reply|replyAll|forward|draft[&folder=&uid=]: the
// content a composer opens with.
func (a *apiHandler) composer(w http.ResponseWriter, r *http.Request, s *session.Session) {
	q := r.URL.Query()
	mode, folder := q.Get("mode"), q.Get("folder")
	uid, hasUID := uidParam(r, "uid")
	modes := []string{"new", compose.ModeReply, compose.ModeReplyAll, compose.ModeForward, "draft"}
	if !slices.Contains(modes, mode) || (mode != "new" && (!hasUID || (folder == "" && mode != "draft"))) {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	ids, err := a.Store.Identities(r.Context(), s.Account)
	if err != nil {
		internalError(w, r, err)
		return
	}
	view := composerView{Identities: ids}
	if mode == "new" {
		view.Draft = compose.NewDraft(people(ids)[0])
	} else {
		var src *mail.FetchedOriginal
		if !a.withMessage(w, r, s, func(c *mail.Conn) error {
			if mode == "draft" && folder == "" {
				var err error
				if folder, err = c.RoleFolder(mail.RoleDrafts); err != nil {
					return err
				}
			}
			if mode == "draft" {
				// Saving the draft from a composer would replace the copy the outbox is about to send.
				waiting, err := a.Store.SendWaiting(r.Context(), s.Account, folder, uint32(uid))
				if err != nil {
					return err
				}
				if waiting {
					return errDraftSending
				}
			}
			var err error
			src, err = c.FetchOriginal(folder, uid, mode == "draft" || compose.CarriesFiles(mode))
			return err
		}, func() error {
			var err error
			view.Draft, err = opened(src, mode, folder, uint32(uid), ids)
			return err
		}) {
			return
		}
	}
	view.SizeLimit = a.Submit.SizeLimit(r.Context())
	writeJSON(w, http.StatusOK, view)
}

var errDraftSending = errors.New("the draft is being sent")

// opened is the draft a composer opens with for fetched, a saved draft or the message answered.
func opened(fetched *mail.FetchedOriginal, mode, folder string, uid uint32, ids []store.Identity) (*compose.Draft, error) {
	src, err := fetched.Read(mode == "draft")
	if err != nil {
		return nil, err
	}
	var files []compose.Attachment
	for _, f := range src.Files {
		files = append(files, compose.Attachment{
			Folder: folder, UID: uid, Part: f.Part, Name: f.Name, Type: f.Type, Size: f.Size, Inline: f.Inline, ContentID: f.ContentID,
		})
	}
	original, err := compose.Read(src.Header, src.Text, src.HTML, files)
	if err != nil {
		return nil, err
	}
	if mode == "draft" {
		d := compose.FromDraft(original, uid)
		d.From = sender(ids, d.From)
		return d, nil
	}
	return compose.Respond(original, mode, people(ids)), nil
}

// draftRequest is a composer's content, as it is saved or sent.
type draftRequest struct {
	compose.Draft
	// Save is an id the composer makes for each save or send. It is in the Message-ID of the copy
	// stored and is the id of the send, so when the answer is an error or never arrives, the
	// composer can ask what became of the request. Empty from a page loaded before there was one.
	Save string `json:"save"`
	// Account is whose message it is. A page can outlive its session, and the browser may be
	// signed in to another account by the time it saves. Empty as Save is.
	Account string `json:"account"`
}

var validSave = regexp.MustCompile(`^[0-9a-f-]{36}$`)

// saving has each account save and send one draft at a time. A question about a save or send
// waits its turn as well, so the answer cannot be "no" while the request is still at work.
var saving = slots.Slots{Size: 1 << 10}

// settledSaves are the ids of saves and sends whose fate a composer has been told, or that the
// person has undone or been told the outcome of. A request that arrives after that, held up on
// its way, is refused: the composer has saved or sent the message again by then.
var settledSaves = settled{at: map[string]map[string]time.Time{}}

type settled struct {
	mu sync.Mutex
	at map[string]map[string]time.Time // by account, then id
}

const (
	settledFor = time.Hour
	settledMax = 1000 // of one account; more are not remembered
)

func (l *settled) add(account, id string) {
	if !validSave.MatchString(id) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	ids := l.at[account]
	if ids == nil {
		ids = map[string]time.Time{}
		l.at[account] = ids
	}
	if len(ids) >= settledMax {
		maps.DeleteFunc(ids, func(_ string, t time.Time) bool { return now.Sub(t) > settledFor })
	}
	if len(ids) < settledMax {
		ids[id] = now
	}
}

func (l *settled) has(account, id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.at[account][id]
	return ok && time.Since(t) <= settledFor
}

// takeTurn waits until account may save or send d, and returns how to end its turn. It answers
// the request itself when d's id has been settled without it.
func (a *apiHandler) takeTurn(w http.ResponseWriter, r *http.Request, s *session.Session, d *draftRequest) (leave func(), ok bool) {
	leave, err := saving.Acquire(r.Context(), s.Account)
	if err != nil {
		internalError(w, r, err)
		return nil, false
	}
	if settledSaves.has(s.Account, d.Save) {
		leave()
		writeError(w, http.StatusConflict, errTooLate)
		return nil, false
	}
	return leave, true
}

// ofAnother reports whether account, as a composer names it, is not the one signed in.
func ofAnother(account string, s *session.Session) bool { return account != "" && account != s.Account }

// readDraft reads a composer's content from the request and makes it the account's own: the
// sender is one of the account's identities, and the rest is checked for size and for
// attachments that name a real part. The request may carry files the person added, base64
// encoded, up to well past any submission server's limit.
func (a *apiHandler) readDraft(w http.ResponseWriter, r *http.Request, s *session.Session) (*draftRequest, bool) {
	var d draftRequest
	if !decodeUpTo(w, r, &d, 160<<20) {
		return nil, false
	}
	ids, err := a.Store.Identities(r.Context(), s.Account)
	if err != nil {
		internalError(w, r, err)
		return nil, false
	}
	d.From = sender(ids, d.From)
	ok := !ofAnother(d.Account, s) && (d.Save == "" || validSave.MatchString(d.Save)) && len(d.Subject) <= 1000 && len(d.To)+len(d.Cc)+len(d.Bcc) <= 500
	for _, p := range slices.Concat(d.To, d.Cc, d.Bcc) {
		parsed, err := netmail.ParseAddress(p.Email)
		ok = ok && err == nil && parsed.Address == p.Email && parsed.Name == ""
	}
	for _, at := range d.Attachments {
		ok = ok && (at.Data != nil || (at.Folder != "" && at.UID != 0 && validPart(at.Part)))
	}
	if !ok {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return nil, false
	}
	return &d, true
}

// saveDraft builds d and stores it in Drafts in place of its previous copy, answering the
// request itself when that fails. A request that stored its copy before is not stored again:
// browsers repeat one on their own when a connection breaks. It returns where the draft is now; d's attachments then
// point into that copy, as the one they came from may be gone.
func (a *apiHandler) saveDraft(w http.ResponseWriter, r *http.Request, s *session.Session, d *draftRequest) (folder string, uid imap.UID, ok bool) {
	ok = a.withMail(w, r, s, func(c *mail.Conn) (err error) {
		if d.Save != "" {
			if folder, uid, err = c.FindDraft(d.Save, imap.UID(d.UID)); err != nil {
				return err
			}
			if uid != 0 {
				d.Attachments = compose.Saved(&d.Draft, folder, uint32(uid))
				return nil
			}
			d.MessageID = compose.MessageID(d.Save, d.From.Email)
		}
		raw, err := compose.Build(&d.Draft, time.Now(), func(at compose.Attachment) ([]byte, error) {
			return c.Part(at.Folder, imap.UID(at.UID), at.Part)
		})
		if err != nil {
			return err
		}
		folder, uid, err = c.SaveDraft(raw, imap.UID(d.UID))
		if err == nil {
			d.Attachments = compose.Saved(&d.Draft, folder, uint32(uid))
		}
		return err
	})
	return folder, uid, ok
}

// saveDraftHandler answers POST /api/drafts with the composer's content: it saves the draft and
// returns where it is now.
func (a *apiHandler) saveDraftHandler(w http.ResponseWriter, r *http.Request, s *session.Session) {
	d, ok := a.readDraft(w, r, s)
	if !ok {
		return
	}
	// Once the draft has arrived, a lost connection must not stop it from being saved whole.
	r = r.WithContext(context.WithoutCancel(r.Context()))
	leave, ok := a.takeTurn(w, r, s, d)
	if !ok {
		return
	}
	defer leave()
	if _, uid, ok := a.saveDraft(w, r, s, d); ok {
		writeJSON(w, http.StatusOK, map[string]any{"uid": uid, "messageId": d.MessageID, "attachments": d.Attachments})
	}
}

// findDraft answers POST /api/drafts/find with what a save or send carried, its text and the
// files' content left out: where the copy it stored is, as POST /api/drafts would have answered,
// or uid 0 when it stored none. The composer asks when it got an error or no answer. The copy
// that was replaced is removed if that is all the request did not get to.
func (a *apiHandler) findDraft(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var d draftRequest
	if !decodeUpTo(w, r, &d, 8<<20) {
		return
	}
	if !validSave.MatchString(d.Save) || ofAnother(d.Account, s) {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	leave, err := saving.Acquire(r.Context(), s.Account)
	if err != nil {
		return // the browser went away
	}
	defer leave()
	var folder string
	var uid imap.UID
	if a.withMail(w, r, s, func(c *mail.Conn) (err error) {
		folder, uid, err = c.FindDraft(d.Save, imap.UID(d.UID))
		return err
	}) {
		settledSaves.add(s.Account, d.Save)
		writeJSON(w, http.StatusOK, map[string]any{"uid": uid, "attachments": compose.Saved(&d.Draft, folder, uint32(uid))})
	}
}

// discardDraft answers POST /api/drafts/discard {"uid"}.
func (a *apiHandler) discardDraft(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		UID     imap.UID `json:"uid"`
		Account string   `json:"account"` // as in draftRequest
	}
	if !decode(w, r, &req) {
		return
	}
	if req.UID == 0 || ofAnother(req.Account, s) {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	if a.withMail(w, r, s, func(c *mail.Conn) error { return c.DiscardDraft("", req.UID) }) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// send answers POST /api/send with the composer's content: the message is saved to Drafts and
// enters the outbox's undo window. It returns the send's id. A request that comes a second time
// is not sent again.
func (a *apiHandler) send(w http.ResponseWriter, r *http.Request, s *session.Session) {
	d, ok := a.readDraft(w, r, s)
	if !ok {
		return
	}
	// Once the message has arrived, a closed tab must not stop it from being queued.
	r = r.WithContext(context.WithoutCancel(r.Context()))
	if len(d.Recipients()) == 0 {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	leave, ok := a.takeTurn(w, r, s, d)
	if !ok {
		return
	}
	defer leave()
	if d.Save != "" {
		_, err := a.Outbox.Status(r.Context(), s.Account, d.Save)
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"id": d.Save})
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			internalError(w, r, err)
			return
		}
	}
	folder, uid, ok := a.saveDraft(w, r, s, d)
	if !ok {
		return
	}
	id, err := a.Outbox.Queue(r.Context(), a.account(r, s), folder, uid, d.Save)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// undoSend answers POST /api/send/undo {"id"}: within the window, the message stays a draft.
func (a *apiHandler) undoSend(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &req) || req.ID == "" {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	send, err := a.Outbox.Undo(r.Context(), s.Account, req.ID)
	if err == nil {
		settledSaves.add(s.Account, req.ID)
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, errNotFound)
	case errors.Is(err, outbox.ErrTooLate):
		writeError(w, http.StatusConflict, errTooLate)
	case err != nil:
		internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"folder": send.DraftsFolder, "uid": send.DraftUID})
	}
}

// sendStatus answers GET /api/send?id=: what has become of a send.
func (a *apiHandler) sendStatus(w http.ResponseWriter, r *http.Request, s *session.Session) {
	id := r.URL.Query().Get("id")
	send, err := a.Outbox.Status(r.Context(), s.Account, id)
	if errors.Is(err, store.ErrNotFound) {
		// It may be in a request still being answered, which is recorded last.
		leave, waitErr := saving.Acquire(r.Context(), s.Account)
		if waitErr != nil {
			return // the browser went away
		}
		if send, err = a.Outbox.Status(r.Context(), s.Account, id); errors.Is(err, store.ErrNotFound) {
			settledSaves.add(s.Account, id)
		}
		leave()
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, errNotFound)
	case err != nil:
		internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, send)
	}
}

// notices answers GET /api/notices: sends whose outcome the person has not been told.
func (a *apiHandler) notices(w http.ResponseWriter, r *http.Request, s *session.Session) {
	sends, err := a.Store.SendsIn(r.Context(), s.Account, outbox.Failed, outbox.Unsent, outbox.Unknown, outbox.SentNoCopy)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if sends == nil {
		sends = []store.Send{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"notices": sends})
}

// dismissNotice answers POST /api/notices/dismiss {"id"}: the person has been told.
func (a *apiHandler) dismissNotice(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &req) || req.ID == "" {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	settledSaves.add(s.Account, req.ID) // the record may go, and with it what stops a second send
	if err := a.Store.DismissSend(r.Context(), s.Account, req.ID); err != nil {
		internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
