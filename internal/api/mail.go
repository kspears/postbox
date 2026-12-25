package api

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/session"
	"github.com/kspears/postbox/internal/slots"
)

// withMail runs fn on one of the account's IMAP connections and answers the request itself when
// that fails. It reports whether fn ran without error.
//
// The mail server refusing the session's password means it was changed elsewhere: the session
// ends and the browser is told why, unless it was changed in this very session meanwhile. Any
// other failure to reach the server leaves the session alone.
func (a *apiHandler) withMail(w http.ResponseWriter, r *http.Request, s *session.Session, fn func(*mail.Conn) error) bool {
	return a.answerMailError(w, r, s, a.Mail.Do(r.Context(), a.account(r, s), fn))
}

// Limits on turning messages into what webmail shows: a body rendered for the reading pane, or
// a message read for a reply, a forward or an opened draft. A crafted message can make that
// cost hundreds of megabytes or a few seconds (docs/specs/postbox.md).
const (
	// maxProcessing is how many messages are rendered or read at once.
	maxProcessing = 2
	// maxOpening is how many are fetched, waiting to be, or being rendered or read: each is
	// held in memory.
	maxOpening = 16
)

// One account has one message at most in each, so it can fill neither. A request waits for its
// turn as long as it lasts.
var (
	opening    = slots.Slots{Size: maxOpening}
	processing = slots.Slots{Size: maxProcessing}
)

// withMessage fetches a message with fetch, on one of the session's mail connections, and then
// runs show, the work on what was fetched, under the limits above. The connection is free while
// show waits its turn and runs, and neither waits on another account's connections. It reports
// whether both succeeded, answering the request itself when not.
func (a *apiHandler) withMessage(w http.ResponseWriter, r *http.Request, s *session.Session, fetch func(*mail.Conn) error, show func() error) bool {
	leave, err := opening.Acquire(r.Context(), s.Account)
	if err != nil {
		return false // the browser went away
	}
	defer leave()
	if !a.withMail(w, r, s, fetch) {
		return false
	}
	done, err := processing.Acquire(r.Context(), s.Account)
	if err != nil {
		return false
	}
	defer done()
	return a.answerMailError(w, r, s, show())
}

// account is what the mail server is told about the person behind the request.
func (a *apiHandler) account(r *http.Request, s *session.Session) mail.Account {
	return mail.Account{ClientIP: a.clientIP(r), Name: s.Account, Password: s.Password}
}

// answerMailError answers the request when err is not nil, and reports whether it was nil.
func (a *apiHandler) answerMailError(w http.ResponseWriter, r *http.Request, s *session.Session, err error) bool {
	switch {
	case err == nil:
		return true
	case r.Context().Err() != nil:
		// The browser went away; nobody is listening for an answer.
	case errors.Is(err, mail.ErrRefused) && a.passwordMoved(r, s):
		// The password was changed in this session while the request ran: a retry uses the
		// new one.
		writeError(w, http.StatusServiceUnavailable, errUnreachable)
	case errors.Is(err, mail.ErrRefused):
		if clear, endErr := a.Sessions.End(r.Context(), s); endErr == nil {
			http.SetCookie(w, clear)
		}
		writeError(w, http.StatusUnauthorized, errPasswordChanged)
	case errors.Is(err, mail.ErrNotFound) || mail.IsMissingFolder(err):
		writeError(w, http.StatusNotFound, errNotFound)
	case errors.Is(err, mail.ErrFolderExists):
		writeError(w, http.StatusConflict, errFolderExists)
	case errors.Is(err, errDraftSending):
		writeError(w, http.StatusConflict, errSending)
	case errors.Is(err, mail.ErrUnclear):
		writeError(w, http.StatusUnprocessableEntity, errPartsUnclear)
	case errors.Is(err, compose.ErrTooManyFiles):
		writeError(w, http.StatusUnprocessableEntity, errTooManyFiles)
	case errors.Is(err, mail.ErrSpecialFolder), errors.Is(err, mail.ErrIntoItself), errors.Is(err, mail.ErrNotTrash):
		writeError(w, http.StatusBadRequest, errBadRequest)
	case errors.Is(err, mail.ErrUnreachable):
		log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
		writeError(w, http.StatusServiceUnavailable, errUnreachable)
	default:
		internalError(w, r, err)
	}
	return false
}

// withStream is withMail for long work, on a connection of its own (see mail.Pool.Stream).
func (a *apiHandler) withStream(w http.ResponseWriter, r *http.Request, s *session.Session, fn func(*mail.Conn) error) bool {
	return a.answerMailError(w, r, s, a.Mail.Stream(r.Context(), a.account(r, s), fn))
}

func (a *apiHandler) folders(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var folders []mail.Folder
	ok := a.withMail(w, r, s, func(c *mail.Conn) (err error) {
		folders, err = c.Folders()
		return err
	})
	if !ok {
		return
	}
	var order []string
	if err := a.Store.Setting(r.Context(), s.Account, folderOrderKey, &order); err != nil {
		internalError(w, r, err)
		return
	}
	mail.SortFolders(folders, order)
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders})
}

// conversations answers GET /api/conversations?folder=<name>[&cursor=<uid>&shown=<n>], where
// shown is how many conversations the browser already lists.
func (a *apiHandler) conversations(w http.ResponseWriter, r *http.Request, s *session.Session) {
	q := r.URL.Query()
	folder := q.Get("folder")
	cursor, cursorErr := strconv.ParseUint(q.Get("cursor"), 10, 32)
	shown, shownErr := strconv.Atoi(q.Get("shown"))
	if folder == "" || (cursorErr != nil && q.Has("cursor")) || (shownErr != nil && q.Has("shown")) {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	var page *mail.Page
	missing := false
	ok := a.withMail(w, r, s, func(c *mail.Conn) error {
		var err error
		page, err = c.Conversations(folder, imap.UID(cursor), shown)
		if mail.IsMissingFolder(err) {
			missing = true
			return nil
		}
		return err
	})
	switch {
	case !ok:
	case missing:
		writeError(w, http.StatusNotFound, errNoFolder)
	default:
		writeJSON(w, http.StatusOK, page)
	}
}
