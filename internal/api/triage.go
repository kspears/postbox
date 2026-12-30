package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/compose"
	"github.com/kspears/postbox/internal/session"
)

// Error codes of the "Daily triage" section.
const (
	errChanged     = "changed" // the instructions changed since the page read them
	errTextTooLong = "text_too_long"
)

type triageRunView struct {
	Time    time.Time `json:"time"`
	Moved   int       `json:"moved"`
	Kept    int       `json:"kept"`
	Problem string    `json:"problem"`
}

// triageStatus answers GET /api/triage: whether daily triage is on, how the last run went, the
// instructions it follows and what Claude suggests in their place. 404 means it is not offered here.
func (a *apiHandler) triageStatus(w http.ResponseWriter, r *http.Request, s *session.Session) {
	t, err := a.AccountAPI.Triage(r.Context(), credentials(s))
	if a.appPasswordsFailed(w, r, s, err) {
		return
	}
	in := t.Instructions
	out := map[string]any{"on": t.On, "version": in.Version, "text": in.Text}
	if !in.Changed.IsZero() {
		out["changed"] = in.Changed
		// Empty for the owner's own change.
		switch out["changedBy"] = in.ChangedBy; in.ChangedBy {
		case account.OwnerPrefix + s.Account:
			out["changedBy"] = ""
		case account.CopiedPrefix + s.Account:
			out["changedBy"], out["copied"] = "", true
		}
	}
	if t.LastRun != nil {
		out["lastRun"] = triageRunView(*t.LastRun)
	}
	if t.Suggestion != nil {
		// A message may have prompted the text, so nothing in it may be hidden from its reader.
		out["suggestion"] = map[string]any{"text": compose.DropInvisible(t.Suggestion.Text), "time": t.Suggestion.Time}
	}
	writeJSON(w, http.StatusOK, out)
}

// setTriage answers PUT /api/triage {"on"}. Switching it on gives the server standing access to the
// mailbox, so it needs the password entered recently, as making an app password does.
func (a *apiHandler) setTriage(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		On *bool `json:"on"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.On == nil {
		writeError(w, http.StatusBadRequest, errBadRequest)
		return
	}
	set := func(w http.ResponseWriter, r *http.Request, s *session.Session) {
		if a.appPasswordsFailed(w, r, s, a.AccountAPI.SetTriage(r.Context(), credentials(s), *req.On)) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	if *req.On {
		set = a.withConfirmed(set)
	}
	set(w, r, s)
}

// saveInstructions answers PUT /api/triage/instructions {"text", "version"}: text is in force at
// once and any suggestion is gone.
func (a *apiHandler) saveInstructions(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		Text    string `json:"text"`
		Version int    `json:"version"`
	}
	if !decodeUpTo(w, r, &req, 64<<10) {
		return
	}
	a.instructionsAnswer(w, r, s, a.AccountAPI.SaveInstructions(r.Context(), credentials(s), req.Text, req.Version))
}

// discardSuggestion answers POST /api/triage/discard {"version"}.
func (a *apiHandler) discardSuggestion(w http.ResponseWriter, r *http.Request, s *session.Session) {
	var req struct {
		Version int `json:"version"`
	}
	if !decode(w, r, &req) {
		return
	}
	a.instructionsAnswer(w, r, s, a.AccountAPI.DiscardSuggestion(r.Context(), credentials(s), req.Version))
}

func (a *apiHandler) instructionsAnswer(w http.ResponseWriter, r *http.Request, s *session.Session, err error) {
	switch {
	case errors.Is(err, account.ErrChanged):
		writeError(w, http.StatusConflict, errChanged)
	case errors.Is(err, account.ErrTextTooLong):
		writeError(w, http.StatusBadRequest, errTextTooLong)
	case !a.appPasswordsFailed(w, r, s, err):
		w.WriteHeader(http.StatusNoContent)
	}
}
