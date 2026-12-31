// Package account is the client for mailctl's account API, through which an owner lists,
// creates and revokes app passwords and changes the account password. Every call carries the
// account's own password; mailctl checks it against its store.
package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Errors the API answers with, by its error code. Any other failure, including no answer at
// all, wraps ErrUnavailable.
var (
	ErrWrongPassword      = errors.New("account API: wrong password")
	ErrThrottled          = errors.New("account API: too many attempts")
	ErrInvalidName        = errors.New("account API: invalid name")
	ErrNameTaken          = errors.New("account API: name taken")
	ErrLimitReached       = errors.New("account API: limit reached")
	ErrNotFound           = errors.New("account API: not found")
	ErrPasswordTooShort   = errors.New("account API: password too short")
	ErrPasswordTooLong    = errors.New("account API: password too long")
	ErrPasswordNotAllowed = errors.New("account API: password has the form of an app password")
	ErrUnavailable        = errors.New("account API unavailable")
)

var codes = map[string]error{
	"wrong_password":       ErrWrongPassword,
	"too_many_attempts":    ErrThrottled,
	"invalid_name":         ErrInvalidName,
	"name_taken":           ErrNameTaken,
	"limit_reached":        ErrLimitReached,
	"not_found":            ErrNotFound,
	"password_too_short":   ErrPasswordTooShort,
	"password_too_long":    ErrPasswordTooLong,
	"password_not_allowed": ErrPasswordNotAllowed,
	"not_enabled":          ErrTriageOff,
	"too_many_issued":      ErrTooManyIssued,
	"changed":              ErrChanged,
	"text_too_long":        ErrTextTooLong,
}

// How long Postbox waits: a list reads only, and a change outlasts mailctl's own 30 seconds
// for the lock and the watcher, so mailctl answers 503 itself rather than Postbox giving up
// on a change that then goes through.
const (
	readTimeout   = 10 * time.Second
	changeTimeout = 45 * time.Second
)

// AppPassword is one app password as the API lists it. The password itself is never listed.
type AppPassword struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CanSend   bool      `json:"can_send"`
	CanDelete bool      `json:"can_delete"`
	Created   time.Time `json:"created"`
}

// Client calls the API at base with the shared key.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New returns a Client for the API at base, such as http://admin:8081.
func New(base, key string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The key and the account password go straight to mailctl, never through a proxy that the
	// environment names.
	transport.Proxy = nil
	return &Client{base: base, key: key, http: &http.Client{
		Transport: transport,
		// The body carries the account password; it must never be sent on to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Credentials name the mailbox and its account password.
type Credentials struct {
	Address  string `json:"address"`
	Password string `json:"password"`
}

// List returns the mailbox's app passwords, newest first.
func (c *Client) List(ctx context.Context, cr Credentials) ([]AppPassword, error) {
	var out struct {
		AppPasswords []AppPassword `json:"app_passwords"`
	}
	err := c.call(ctx, readTimeout, "/v1/app-passwords/list", cr, &out)
	return out.AppPasswords, err
}

// Create makes an app password and returns it with its secret, which exists nowhere else.
func (c *Client) Create(ctx context.Context, cr Credentials, name string, canSend, canDelete bool) (AppPassword, string, error) {
	in := struct {
		Credentials
		Name      string `json:"name"`
		CanSend   bool   `json:"can_send"`
		CanDelete bool   `json:"can_delete"`
	}{cr, name, canSend, canDelete}
	var out struct {
		AppPassword
		Secret string `json:"secret"`
	}
	err := c.call(ctx, changeTimeout, "/v1/app-passwords/create", in, &out)
	if err == nil && (out.Secret == "" || out.ID == "") {
		err = fmt.Errorf("%w: /v1/app-passwords/create answered with no password", ErrUnavailable)
	}
	return out.AppPassword, out.Secret, err
}

// Revoke removes the app password with id.
func (c *Client) Revoke(ctx context.Context, cr Credentials, id string) error {
	in := struct {
		Credentials
		ID string `json:"id"`
	}{cr, id}
	return c.call(ctx, changeTimeout, "/v1/app-passwords/revoke", in, &struct{}{})
}

// ChangePassword sets the account password to newPassword, checking cr.Password as the current
// one, and with revokeAll revokes every app password in the same change. It returns how many
// were revoked.
func (c *Client) ChangePassword(ctx context.Context, cr Credentials, newPassword string, revokeAll bool) (int, error) {
	in := struct {
		Credentials
		NewPassword string `json:"new_password"`
		RevokeAll   bool   `json:"revoke_app_passwords"`
	}{cr, newPassword, revokeAll}
	var out struct {
		Revoked int `json:"revoked"`
	}
	err := c.call(ctx, changeTimeout, "/v1/password/change", in, &out)
	return out.Revoked, err
}

// call posts in to path and decodes a 200 answer into out. Error texts name the path and the
// status, never the body sent.
func (c *Client) call(ctx context.Context, timeout time.Duration, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrUnavailable, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrUnavailable, path, err)
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%w: %s: bad answer: %v", ErrUnavailable, path, err)
		}
		return nil
	}
	var e struct {
		Error string `json:"error"`
	}
	json.Unmarshal(data, &e)
	// mailctl answers a path it does not know with not_found too; only revoke can mean an app
	// password, and an unknown path means there is no triage, or that this mailctl keeps no
	// instructions.
	if known, ok := codes[e.Error]; ok && (known != ErrNotFound || path == "/v1/app-passwords/revoke" || path == "/v1/triage/status" || path == "/v1/triage/instructions/read") {
		return known
	}
	return fmt.Errorf("%w: %s answered %d %q", ErrUnavailable, path, resp.StatusCode, e.Error)
}
