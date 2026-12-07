package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/auth"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/session"
)

// Error codes of the "App passwords" and "Change password" sections.
const (
	errUnavailable        = "unavailable" // the account API did not answer, or not usably
	errInvalidName        = "invalid_name"
	errNameTaken          = "name_taken"
	errLimitReached       = "limit_reached"
	errPasswordTooShort   = "password_too_short"
	errPasswordTooLong    = "password_too_long"
	errPasswordNotAllowed = "password_not_allowed"
)

// appPasswordView is an app password as Settings lists it.
type appPasswordView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CanSend   bool      `json:"canSend"`
	CanDelete bool      `json:"canDelete"`
	Created   time.Time `json:"created"`
}

func appPasswordOf(p account.AppPassword) appPasswordView {
	return appPasswordView{ID: p.ID, Name: p.Name, CanSend: p.CanSend, CanDelete: p.CanDelete, Created: p.Created}
}

// changes is the set of sessions with a password change in flight. While a session is in it, a
// refusal of its old password by the mail server is that change, not a change made elsewhere.
type changes struct {
	mu  sync.Mutex
	ids map[string]bool
}

// start marks id as changing, and reports false when it already was.
func (c *changes) start(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ids[id] {
		return false
	}
	if c.ids == nil {
		c.ids = map[string]bool{}
	}
	c.ids[id] = true
	return true
}

func (c *changes) end(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.ids, id)
}

func (c *changes) has(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ids[id]
}

// passwordMoved reports whether s, as this request read it, no longer holds the password the
// session has: it is being changed in this session now, or was changed after the request
// began. The mail server refusing s.Password is then no reason to sign the session out.
func (a *apiHandler) passwordMoved(r *http.Request, s *session.Session) bool {
	if a.changing.has(s.ID) {
		return true
	}
	_, err := a.Sessions.FromRequest(r)
	return errors.Is(err, session.ErrKeyChanged)
}

// withAccountAPI runs next only when Postbox is configured with the account API, and answers
// 404 otherwise.
func (a *apiHandler) withAccountAPI(next sessionHandler) sessionHandler {
	return func(w http.ResponseWriter, r *http.Request, s *session.Session) {
		if a.AccountAPI == nil {
			writeError(w, http.StatusNotFound, errNotFound)
			return
		}
		next(w, r, s)
	}
}

func credentials(s *session.Session) account.Credentials {
	return account.Credentials{Address: s.Account, Password: s.Password}
}

// appPasswordsFailed answers a failed list, create or revoke, and reports whether it did.
func (a *apiHandler) appPasswordsFailed(w http.ResponseWriter, r *http.Request, s *session.Session, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, account.ErrWrongPassword):
		a.sessionPasswordRefused(w, r, s)
	case errors.Is(err, account.ErrThrottled):
		writeError(w, http.StatusTooManyRequests, errThrottled)
	case errors.Is(err, account.ErrInvalidName):
		writeError(w, http.StatusBadRequest, errInvalidName)
	case errors.Is(err, account.ErrNameTaken):
		writeError(w, http.StatusConflict, errNameTaken)
	case errors.Is(err, account.ErrLimitReached):
		writeError(w, http.StatusConflict, errLimitReached)
	case errors.Is(err, account.ErrNotFound):
		writeError(w, http.StatusNotFound, errNotFound)
	default:
		log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
		writeError(w, http.StatusServiceUnavailable, errUnavailable)
	}
	return true
}

// sessionPasswordRefused answers the account API refusing the session's own password. One
// login to the mail server tells a password changed elsewhere, which signs the session out as
// any refused mail request does, from a fault of the API's, which leaves it signed in.
func (a *apiHandler) sessionPasswordRefused(w http.ResponseWriter, r *http.Request, s *session.Session) {
	err := a.Auth.StillValid(r.Context(), a.clientIP(r), s.Account, s.Password)
	if errors.Is(err, mail.ErrRefused) && !a.passwordMoved(r, s) {
		if clear, endErr := a.Sessions.End(r.Context(), s); endErr == nil {
			http.SetCookie(w, clear)
		}
		writeError(w, http.StatusUnauthorized, errPasswordChanged)
		return
	}
	answer := "accepted it"
	if err != nil {
		answer = "answered: " + err.Error()
	}
	log.Printf("%s %s: the account API refused %s's password; the mail server %s", r.Method, r.URL.Path, s.Account, answer)
	writeError(w, http.StatusServiceUnavailable, errUnavailable)
}

// appPasswords answers GET /api/app-passwords: the account's app passwords, newest first.
func (a *apiHandler) appPasswords(w http.ResponseWriter, r *http.Request, s *session.Session) {
	list, err := a.AccountAPI.List(r.Context(), credentials(s))
	if a.appPasswordsFailed(w, r, s, err) {
		return
	}
	views := make([]appPasswordView, len(list))
	for i, p := range list {
		views[i] = appPasswordOf(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"appPasswords": views})
}

// createAppPassword answers POST /api/app-passwords {"name", "canSend", "canDelete"} with the
// new app password and, this once, its secret. Postbox keeps no copy of the secret.
func (a *apiHandler) createAppPassword(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		Name      string `json:"name"`
		CanSend   bool   `json:"canSend"`
		CanDelete bool   `json:"canDelete"`
	}
	if !decodeUpTo(w, r, &req, 16<<10) {
		return
	}
	p, secret, err := a.AccountAPI.Create(r.Context(), credentials(s), req.Name, req.CanSend, req.CanDelete)
	if a.appPasswordsFailed(w, r, s, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"appPassword": appPasswordOf(p), "secret": secret})
}

// revokeAppPassword answers POST /api/app-passwords/revoke {"id"}.
func (a *apiHandler) revokeAppPassword(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &req) {
		return
	}
	if a.appPasswordsFailed(w, r, s, a.AccountAPI.Revoke(r.Context(), credentials(s), req.ID)) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// changePassword answers POST /api/password {"current", "new", "revokeAppPasswords"} with
// {"revoked": n}. mailctl checks the typed current password; a wrong one counts against the
// same limits as a failed sign-in. On success this session takes the new password and stays
// signed in.
func (a *apiHandler) changePassword(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		Current            string `json:"current"`
		New                string `json:"new"`
		RevokeAppPasswords bool   `json:"revokeAppPasswords"`
	}
	if !decodeUpTo(w, r, &req, 16<<10) {
		return
	}
	// mailctl refuses it too; this session must never hold an app password either way.
	if auth.IsAppPasswordForm(req.New) {
		writeError(w, http.StatusBadRequest, errPasswordNotAllowed)
		return
	}
	if !a.changing.start(s.ID) {
		writeError(w, http.StatusServiceUnavailable, errUnavailable)
		return
	}
	defer a.changing.end(s.ID)
	// A change that reaches mailctl may well go through; it must not be cut short, nor this
	// session left with the old password, because the tab went away meanwhile.
	ctx := context.WithoutCancel(r.Context())

	var revoked int
	err := a.Auth.CheckedElsewhere(ctx, a.clientIP(r), s.Account, func() (bool, error) {
		var err error
		revoked, err = a.AccountAPI.ChangePassword(ctx, account.Credentials{Address: s.Account, Password: req.Current}, req.New, req.RevokeAppPasswords)
		if errors.Is(err, account.ErrWrongPassword) {
			return true, nil
		}
		return false, err
	})
	switch {
	case err == nil:
	case errors.Is(err, auth.ErrWrongPassword):
		writeError(w, http.StatusUnauthorized, errWrongCredentials)
		return
	case errors.Is(err, auth.ErrThrottled), errors.Is(err, account.ErrThrottled):
		writeError(w, http.StatusTooManyRequests, errThrottled)
		return
	case errors.Is(err, account.ErrPasswordTooShort):
		writeError(w, http.StatusBadRequest, errPasswordTooShort)
		return
	case errors.Is(err, account.ErrPasswordTooLong):
		writeError(w, http.StatusBadRequest, errPasswordTooLong)
		return
	case errors.Is(err, account.ErrPasswordNotAllowed):
		writeError(w, http.StatusBadRequest, errPasswordNotAllowed)
		return
	default:
		log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
		writeError(w, http.StatusServiceUnavailable, errUnavailable)
		return
	}

	a.awaitNewPassword(ctx, r, s.Account, req.New)
	cookie, err := a.Sessions.Reseal(ctx, s, req.New)
	if errors.Is(err, session.ErrNoSession) {
		writeError(w, http.StatusUnauthorized, errSignedOut)
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]int{"revoked": revoked})
}

// How often, and for how long, a password change waits for the mail server to take the new
// password.
var (
	newPasswordPoll  = time.Second
	newPasswordLimit = 5 * time.Second
)

// awaitNewPassword returns once the mail server accepts password for account, or after
// newPasswordLimit. Dovecot reads its accounts file at most once a second, so for a moment after
// mailctl publishes a change it still refuses the new password; a session holding it then would
// be signed out as if the password had changed elsewhere. The caller's "changing" mark covers
// the wait. A server that cannot be reached ends the wait: there is nothing to learn from it.
func (a *apiHandler) awaitNewPassword(ctx context.Context, r *http.Request, account, password string) {
	deadline := time.Now().Add(newPasswordLimit)
	for {
		time.Sleep(newPasswordPoll)
		err := a.Auth.StillValid(ctx, a.clientIP(r), account, password)
		if !errors.Is(err, mail.ErrRefused) || time.Now().After(deadline) {
			return
		}
	}
}

// confirmed answers GET /api/session/confirm: 204 when this tab entered the password recently
// enough to create an app password, and 403 confirm_needed otherwise (withConfirmed).
func (a *apiHandler) confirmed(w http.ResponseWriter, _ *http.Request, _ *session.Session) {
	w.WriteHeader(http.StatusNoContent)
}
