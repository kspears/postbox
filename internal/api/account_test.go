package api

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/auth"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// fakeAccountAPI answers every call with the status and body reply returns for its path and
// request body, and counts the calls.
type fakeAccountAPI struct {
	reply func(path string, body map[string]any) (int, string)
	calls int
}

func (f *fakeAccountAPI) start(t *testing.T) *account.Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls++
		var body map[string]any
		data, _ := io.ReadAll(r.Body)
		json.Unmarshal(data, &body)
		status, out := f.reply(r.URL.Path, body)
		w.WriteHeader(status)
		io.WriteString(w, out)
	}))
	t.Cleanup(s.Close)
	return account.New(s.URL, "key")
}

// accountHarness is a handler with the account API configured and one signed-in session.
type accountHarness struct {
	t       *testing.T
	deps    Deps
	h       http.Handler
	cookie  *http.Cookie
	confirm string
	api     *fakeAccountAPI
}

const sessionPassword = "the session password"

// A password change waits for the mail server to take the new password; not a second at a time
// here.
func init() { newPasswordPoll = time.Millisecond }

func newAccountHarness(t *testing.T, reply func(path string, body map[string]any) (int, string)) *accountHarness {
	t.Helper()
	deps := newDeps(t)
	api := &fakeAccountAPI{reply: reply}
	deps.AccountAPI = api.start(t)
	cookie, confirm, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	return &accountHarness{t: t, deps: deps, h: NewHandler(dist, deps), cookie: cookie, confirm: confirm, api: api}
}

func (x *accountHarness) send(method, path, body string, confirmed bool) *httptest.ResponseRecorder {
	x.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Origin", origin)
	r.Header.Set("X-Real-IP", "203.0.113.9")
	r.AddCookie(x.cookie)
	if confirmed {
		r.Header.Set(confirmHeader, x.confirm)
	}
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, r)
	// As a browser does, keep a session cookie the answer sets.
	for _, c := range w.Result().Cookies() {
		if c.Name == x.cookie.Name && c.Value != "" {
			x.cookie = c
		}
	}
	return w
}

// sessionPassword returns the password the session now unseals, or "" when it is gone.
func (x *accountHarness) sessionPassword() string {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(x.cookie)
	s, err := x.deps.Sessions.FromRequest(r)
	if err != nil {
		return ""
	}
	return s.Password
}

func TestAccountAPINotConfigured(t *testing.T) {
	deps := newDeps(t)
	h := NewHandler(dist, deps)
	cookie, confirm, _ := deps.Sessions.Create(t.Context(), "a@example.test", "pw", session.Password, false)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/app-passwords", ""},
		{"POST", "/api/app-passwords", `{"name":"x"}`},
		{"POST", "/api/app-passwords/revoke", `{"id":"x"}`},
		{"POST", "/api/password", `{"current":"pw","new":"something long"}`},
		{"GET", "/api/triage", ""},
		{"PUT", "/api/triage", `{"on":true}`},
		{"PUT", "/api/triage/instructions", `{"text":"x","version":0}`},
		{"POST", "/api/triage/discard", `{"version":0}`},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.Header.Set("Origin", origin)
		r.Header.Set(confirmHeader, confirm)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Errorf("%s %s: %d", c.method, c.path, w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/api/settings", nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"accountAPI":false`) {
		t.Errorf("settings: %s", w.Body.String())
	}
}

func TestListAppPasswords(t *testing.T) {
	x := newAccountHarness(t, func(path string, body map[string]any) (int, string) {
		if path != "/v1/app-passwords/list" || body["address"] != "a@example.test" || body["password"] != sessionPassword {
			return 400, `{"error":"bad_request"}`
		}
		return 200, `{"app_passwords":[{"id":"p1","name":"Claude MCP","can_send":false,"can_delete":true,"created":"2026-12-06T10:00:00Z"}]}`
	})
	w := x.send("GET", "/api/app-passwords", "", false)
	want := `{"appPasswords":[{"id":"p1","name":"Claude MCP","canSend":false,"canDelete":true,"created":"2026-12-06T10:00:00Z"}]}`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
	if w := x.send("GET", "/api/settings", "", false); !strings.Contains(w.Body.String(), `"accountAPI":true`) {
		t.Errorf("settings: %s", w.Body.String())
	}
}

func TestCreateAppPasswordNeedsTheTabsToken(t *testing.T) {
	x := newAccountHarness(t, func(path string, body map[string]any) (int, string) {
		if body["name"] != "Claude MCP" || body["can_send"] != true || body["can_delete"] != false {
			return 400, `{"error":"bad_request"}`
		}
		return 200, `{"id":"p1","name":"Claude MCP","can_send":true,"can_delete":false,"created":"2026-12-06T10:00:00Z","secret":"abcd-efgh-ijkl-mnop"}`
	})
	body := `{"name":"Claude MCP","canSend":true,"canDelete":false}`
	if w := x.send("POST", "/api/app-passwords", body, false); w.Code != 403 || errorCode(t, w) != errConfirmNeeded {
		t.Errorf("without the token: %d %s", w.Code, w.Body.String())
	}
	if w := x.send("GET", "/api/session/confirm", "", false); w.Code != 403 {
		t.Errorf("confirm check without the token: %d", w.Code)
	}
	if w := x.send("GET", "/api/session/confirm", "", true); w.Code != 204 {
		t.Errorf("confirm check with the token: %d", w.Code)
	}
	if x.api.calls != 0 {
		t.Errorf("the API was called %d times before confirmation", x.api.calls)
	}
	w := x.send("POST", "/api/app-passwords", body, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"secret":"abcd-efgh-ijkl-mnop"`) || !strings.Contains(w.Body.String(), `"canSend":true`) {
		t.Errorf("with the token: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", w.Header().Get("Cache-Control"))
	}
}

// Revoking an app password that is gone answers not_found, and the tab reloads its list.
func TestRevokeGoneAppPassword(t *testing.T) {
	x := newAccountHarness(t, func(string, map[string]any) (int, string) { return 404, `{"error":"not_found"}` })
	if w := x.send("POST", "/api/app-passwords/revoke", `{"id":"p1"}`, false); w.Code != 404 || errorCode(t, w) != errNotFound {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}

func TestAppPasswordErrors(t *testing.T) {
	tests := []struct {
		status     int
		apiBody    string
		wantStatus int
		wantCode   string
	}{
		{400, `{"error":"invalid_name"}`, 400, errInvalidName},
		{409, `{"error":"name_taken"}`, 409, errNameTaken},
		{409, `{"error":"limit_reached"}`, 409, errLimitReached},
		{429, `{"error":"too_many_attempts"}`, 429, errThrottled},
		{503, `{"error":"unavailable"}`, 503, errUnavailable},
		{500, `{"error":"internal"}`, 503, errUnavailable},
		{401, `{"error":"unauthorized"}`, 503, errUnavailable},
	}
	for _, tt := range tests {
		x := newAccountHarness(t, func(string, map[string]any) (int, string) { return tt.status, tt.apiBody })
		for _, c := range []struct{ method, path, body string }{
			{"GET", "/api/app-passwords", ""},
			{"POST", "/api/app-passwords", `{"name":"x"}`},
			{"POST", "/api/app-passwords/revoke", `{"id":"p1"}`},
		} {
			w := x.send(c.method, c.path, c.body, true)
			if w.Code != tt.wantStatus || errorCode(t, w) != tt.wantCode {
				t.Errorf("API %d %s, %s %s: got %d %s", tt.status, tt.apiBody, c.method, c.path, w.Code, w.Body.String())
			}
		}
		if x.sessionPassword() != sessionPassword {
			t.Errorf("API %d: the session ended", tt.status)
		}
	}
}

// refusingAuth is an authenticator whose mail server refuses every password.
func refusingAuth(t *testing.T, deps Deps) *auth.Authenticator {
	t.Helper()
	return mailAuth(t, deps, func() bool { return false })
}

// mailAuth is an Authenticator whose mail server accepts a LOGIN when accept says so.
func mailAuth(t *testing.T, deps Deps, accept func() bool) *auth.Authenticator {
	t.Helper()
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, _ string) (string, bool) {
		if verb == "LOGIN" && !accept() {
			return tag + " NO [AUTHENTICATIONFAILED] Authentication failed.\r\n", false
		}
		return tag + " OK\r\n", false
	})
	a, err := auth.New(deps.Store, deps.Clock, &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}},
		&url.URL{Scheme: "https", Host: "mail.example.test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The API refusing the session's password signs the session out only when the mail server
// refuses it too; otherwise the fault is the API's and the session stays.
func TestAppPasswordsWrongSessionPassword(t *testing.T) {
	wrong := func(string, map[string]any) (int, string) { return 403, `{"error":"wrong_password"}` }

	// The mail server cannot be reached (newDeps): stay signed in.
	x := newAccountHarness(t, wrong)
	if w := x.send("GET", "/api/app-passwords", "", false); w.Code != 503 || errorCode(t, w) != errUnavailable {
		t.Errorf("unreachable mail server: %d %s", w.Code, w.Body.String())
	}
	if x.sessionPassword() == "" {
		t.Error("the session ended though the mail server was not asked")
	}

	// The mail server refuses it too: the password changed elsewhere.
	x = newAccountHarness(t, wrong)
	x.deps.Auth = refusingAuth(t, x.deps)
	x.h = NewHandler(dist, x.deps)
	w := x.send("GET", "/api/app-passwords", "", false)
	if w.Code != 401 || errorCode(t, w) != errPasswordChanged {
		t.Errorf("refused by the mail server: %d %s", w.Code, w.Body.String())
	}
	if x.sessionPassword() != "" {
		t.Error("the session survived a password changed elsewhere")
	}
}

func TestChangePassword(t *testing.T) {
	var got map[string]any
	x := newAccountHarness(t, func(path string, body map[string]any) (int, string) {
		got = body
		if body["password"] != "typed current" {
			return 403, `{"error":"wrong_password"}`
		}
		return 200, `{"revoked":2}`
	})
	old := x.cookie
	w := x.send("POST", "/api/password", `{"current":"typed current","new":"a new password","revokeAppPasswords":true}`, false)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"revoked":2}` {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if got["address"] != "a@example.test" || got["new_password"] != "a new password" || got["revoke_app_passwords"] != true {
		t.Errorf("sent %v", got)
	}
	if x.cookie == old {
		t.Fatal("the answer set no new session cookie")
	}
	if p := x.sessionPassword(); p != "a new password" {
		t.Errorf("the session holds %q, want the new password", p)
	}

	// A copy of the old cookie, such as a stolen one, no longer opens the session. A request
	// still carrying it neither clears the browser's new cookie nor ends the session.
	r := httptest.NewRequest("GET", "/api/folders", nil)
	r.AddCookie(old)
	w = httptest.NewRecorder()
	x.h.ServeHTTP(w, r)
	if w.Code != 401 || errorCode(t, w) != errSessionRenewed || len(w.Result().Cookies()) != 0 || x.sessionPassword() != "a new password" {
		t.Errorf("old cookie: %d, cookies %v, session %q", w.Code, w.Result().Cookies(), x.sessionPassword())
	}
}

// The mail server takes a moment to accept a new password. The change waits for it, so a request
// with the new password is never refused after the session holds it.
func TestChangePasswordWaitsForTheMailServer(t *testing.T) {
	x := newAccountHarness(t, func(string, map[string]any) (int, string) { return 200, `{}` })
	var logins atomic.Int32
	x.deps.Auth = mailAuth(t, x.deps, func() bool { return logins.Add(1) >= 3 })
	x.h = NewHandler(dist, x.deps)
	if w := x.send("POST", "/api/password", `{"current":"c","new":"a new password"}`, false); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if n := logins.Load(); n != 3 {
		t.Errorf("%d logins, want 3: until the server took the new password", n)
	}
	if p := x.sessionPassword(); p != "a new password" {
		t.Errorf("the session holds %q", p)
	}
}

func TestChangePasswordErrors(t *testing.T) {
	for apiBody, want := range map[string]string{
		`{"error":"password_too_short"}`:   errPasswordTooShort,
		`{"error":"password_too_long"}`:    errPasswordTooLong,
		`{"error":"password_not_allowed"}`: errPasswordNotAllowed,
		`{"error":"too_many_attempts"}`:    errThrottled,
		`{"error":"unavailable"}`:          errUnavailable,
	} {
		x := newAccountHarness(t, func(string, map[string]any) (int, string) { return 400, apiBody })
		w := x.send("POST", "/api/password", `{"current":"c","new":"n"}`, false)
		if errorCode(t, w) != want {
			t.Errorf("%s: got %d %s", apiBody, w.Code, w.Body.String())
		}
		if x.sessionPassword() != sessionPassword {
			t.Errorf("%s: the session changed", apiBody)
		}
	}
}

// A new password of the form of an app password is refused before mailctl is asked.
func TestChangePasswordRefusesAppPasswordForm(t *testing.T) {
	called := false
	x := newAccountHarness(t, func(string, map[string]any) (int, string) { called = true; return 200, `{}` })
	w := x.send("POST", "/api/password", `{"current":"c","new":"abcd-efgh-ijkl-mnop"}`, false)
	if w.Code != 400 || errorCode(t, w) != errPasswordNotAllowed || called {
		t.Errorf("%d %s, API called %v", w.Code, w.Body.String(), called)
	}
}

// A wrong current password counts like a failed sign-in: after five, Postbox blocks the
// address itself and no longer calls the API.
func TestChangePasswordWrongCurrentIsThrottled(t *testing.T) {
	x := newAccountHarness(t, func(string, map[string]any) (int, string) { return 403, `{"error":"wrong_password"}` })
	for range 5 {
		if w := x.send("POST", "/api/password", `{"current":"guess","new":"a new password"}`, false); w.Code != 401 || errorCode(t, w) != errWrongCredentials {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	if w := x.send("POST", "/api/password", `{"current":"guess","new":"a new password"}`, false); w.Code != 429 || errorCode(t, w) != errThrottled {
		t.Errorf("sixth: %d %s", w.Code, w.Body.String())
	}
	if x.api.calls != 5 {
		t.Errorf("the API was called %d times, want 5", x.api.calls)
	}
	if x.sessionPassword() != sessionPassword {
		t.Error("the session changed")
	}
}

// While a change is in flight, a mail request whose password is refused does not sign the
// session out, and a second change is refused.
func TestChangeInFlightKeepsTheSession(t *testing.T) {
	x := newAccountHarness(t, func(string, map[string]any) (int, string) { return 200, `{}` })
	a := &apiHandler{Deps: x.deps}
	r := httptest.NewRequest("GET", "/api/folders", nil)
	r.AddCookie(x.cookie)
	s, err := x.deps.Sessions.FromRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	a.changing.Store(s.ID, struct{}{})
	second := httptest.NewRequest("POST", "/api/password", strings.NewReader(`{"current":"c","new":"n"}`))
	w := httptest.NewRecorder()
	a.changePassword(w, second, s)
	if w.Code != 503 {
		t.Errorf("second change: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	a.answerMailError(w, r, s, mail.ErrRefused)
	if w.Code != 503 || x.sessionPassword() == "" {
		t.Errorf("during the change: %d, session kept %v", w.Code, x.sessionPassword() != "")
	}
	a.changing.Delete(s.ID)

	// After the change the session holds the new password; a request that began with the old
	// one is refused without signing out.
	x.cookie, err = x.deps.Sessions.Reseal(t.Context(), &session.Session{ID: s.ID, Account: s.Account}, "new one")
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.answerMailError(w, r, s, mail.ErrRefused)
	if w.Code != 503 || x.sessionPassword() != "new one" {
		t.Errorf("after the change: %d, session %q", w.Code, x.sessionPassword())
	}

	// A refusal of the session's current password still signs out.
	r = httptest.NewRequest("GET", "/api/folders", nil)
	r.AddCookie(x.cookie)
	s.Password = "new one"
	w = httptest.NewRecorder()
	a.answerMailError(w, r, s, mail.ErrRefused)
	if w.Code != 401 || errorCode(t, w) != errPasswordChanged || x.sessionPassword() != "" {
		t.Errorf("changed elsewhere: %d %s", w.Code, w.Body.String())
	}
}

// Postbox never signs in with a password of the form of an app password.
func TestSignInRefusesAppPasswordForm(t *testing.T) {
	h := newHandler(t, dist)
	w := signIn(t, h, `{"email":"a@example.test","password":"abcd-efgh-ijkl-mnop"}`, "203.0.113.40")
	if w.Code != 401 || errorCode(t, w) != errWrongCredentials {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}
