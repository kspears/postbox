package account

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var cr = Credentials{Address: "kevin@example.test", Password: "account-password"}

// server answers every request with status and body, and records what it was sent.
func server(t *testing.T, status int, body string) (*Client, *[]*http.Request, *[]map[string]any) {
	t.Helper()
	var reqs []*http.Request
	var bodies []map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		data, _ := io.ReadAll(r.Body)
		json.Unmarshal(data, &m)
		reqs, bodies = append(reqs, r), append(bodies, m)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return New(s.URL, "the-key"), &reqs, &bodies
}

func TestList(t *testing.T) {
	c, reqs, bodies := server(t, 200, `{"app_passwords":[{"id":"abc","name":"Claude MCP","can_send":true,"can_delete":false,"created":"2026-12-06T10:00:00Z"}]}`)
	got, err := c.List(t.Context(), cr)
	if err != nil {
		t.Fatal(err)
	}
	want := AppPassword{ID: "abc", Name: "Claude MCP", CanSend: true, Created: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	if len(got) != 1 || got[0] != want {
		t.Errorf("got %+v", got)
	}
	r := (*reqs)[0]
	if r.Method != "POST" || r.URL.Path != "/v1/app-passwords/list" || r.Header.Get("Authorization") != "Bearer the-key" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("request %s %s %v", r.Method, r.URL, r.Header)
	}
	if b := (*bodies)[0]; b["address"] != cr.Address || b["password"] != cr.Password {
		t.Errorf("body %v", b)
	}
}

func TestCreate(t *testing.T) {
	c, reqs, bodies := server(t, 200, `{"id":"abc","name":"x","can_send":false,"can_delete":true,"created":"2026-12-06T10:00:00Z","secret":"abcd-efgh-ijkl-mnop"}`)
	p, secret, err := c.Create(t.Context(), cr, "x", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "abc" || !p.CanDelete || secret != "abcd-efgh-ijkl-mnop" {
		t.Errorf("got %+v %q", p, secret)
	}
	b := (*bodies)[0]
	if (*reqs)[0].URL.Path != "/v1/app-passwords/create" || b["name"] != "x" || b["can_send"] != false || b["can_delete"] != true || b["address"] != cr.Address {
		t.Errorf("body %v", b)
	}
}

func TestRevokeAndChange(t *testing.T) {
	c, reqs, bodies := server(t, 200, `{"revoked":3}`)
	if err := c.Revoke(t.Context(), cr, "abc"); err != nil {
		t.Fatal(err)
	}
	n, err := c.ChangePassword(t.Context(), cr, "a new password", true)
	if err != nil || n != 3 {
		t.Fatalf("got %d, %v", n, err)
	}
	if (*reqs)[0].URL.Path != "/v1/app-passwords/revoke" || (*bodies)[0]["id"] != "abc" {
		t.Errorf("revoke %v", (*bodies)[0])
	}
	b := (*bodies)[1]
	if (*reqs)[1].URL.Path != "/v1/password/change" || b["new_password"] != "a new password" || b["revoke_app_passwords"] != true || b["password"] != cr.Password {
		t.Errorf("change %v", b)
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		status int
		body   string
		want   error
	}{
		{403, `{"error":"wrong_password"}`, ErrWrongPassword},
		{429, `{"error":"too_many_attempts"}`, ErrThrottled},
		{400, `{"error":"invalid_name"}`, ErrInvalidName},
		{409, `{"error":"name_taken"}`, ErrNameTaken},
		{409, `{"error":"limit_reached"}`, ErrLimitReached},
		// mailctl's answer to an unknown path; only revoke's not_found names an app password.
		{404, `{"error":"not_found"}`, ErrUnavailable},
		{400, `{"error":"password_too_short"}`, ErrPasswordTooShort},
		{400, `{"error":"password_too_long"}`, ErrPasswordTooLong},
		{400, `{"error":"password_not_allowed"}`, ErrPasswordNotAllowed},
		{401, `{"error":"unauthorized"}`, ErrUnavailable},
		{500, `{"error":"internal"}`, ErrUnavailable},
		{503, `{"error":"unavailable"}`, ErrUnavailable},
		{502, `<html>bad gateway</html>`, ErrUnavailable},
		{200, `not json`, ErrUnavailable},
	}
	for _, tt := range tests {
		c, _, _ := server(t, tt.status, tt.body)
		if _, err := c.List(t.Context(), cr); !errors.Is(err, tt.want) {
			t.Errorf("%d %s: got %v, want %v", tt.status, tt.body, err, tt.want)
		}
	}
}

func TestRevokeNotFound(t *testing.T) {
	c, _, _ := server(t, 404, `{"error":"not_found"}`)
	if err := c.Revoke(t.Context(), cr, "gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

// A create that answers without the password is no success: the owner would be shown nothing.
func TestCreateWithoutSecret(t *testing.T) {
	c, _, _ := server(t, 200, `{"id":"abc","name":"x","created":"2026-12-06T10:00:00Z"}`)
	if _, _, err := c.Create(t.Context(), cr, "x", false, false); !errors.Is(err, ErrUnavailable) {
		t.Errorf("got %v, want ErrUnavailable", err)
	}
}

func TestUnreachableAndTimeout(t *testing.T) {
	c := New("http://127.0.0.1:1", "k")
	if _, err := c.List(t.Context(), cr); !errors.Is(err, ErrUnavailable) {
		t.Errorf("unreachable: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, _, _ = server(t, 200, `{}`)
	if _, err := c.List(ctx, cr); !errors.Is(err, ErrUnavailable) {
		t.Errorf("cancelled: %v", err)
	}
}

// A redirect is never followed: the body carries the account password.
func TestRedirectIsNotFollowed(t *testing.T) {
	followed := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	_, err := New(redirector.URL, "k").List(t.Context(), cr)
	if followed || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "307") {
		t.Errorf("followed %v, err %v", followed, err)
	}
}
