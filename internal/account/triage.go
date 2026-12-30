package account

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Errors of the triage calls.
var (
	ErrTriageOff     = errors.New("account API: triage is off for this mailbox")
	ErrTooManyIssued = errors.New("account API: too many passwords issued today")
)

// TriageClient makes the triage calls, which carry a key of their own and no mailbox password.
type TriageClient struct{ c *Client }

// NewTriage returns a TriageClient for the API at base with the triage key.
func NewTriage(base, key string) *TriageClient { return &TriageClient{New(base, key)} }

// TriageMailbox is one mailbox whose daily triage is on.
type TriageMailbox struct {
	Address string    `json:"address"`
	Since   time.Time `json:"since"`
	// Requested is when an admin last asked for a run, and LastRun when the last one started;
	// zero for never.
	Requested time.Time `json:"requested"`
	LastRun   time.Time `json:"last_run"`
}

// TriageReport is how a run went. Problem is empty or one of mailctl's fixed list.
type TriageReport struct {
	Address string    `json:"address"`
	Time    time.Time `json:"time"`
	Moved   int       `json:"moved"`
	Kept    int       `json:"kept"`
	Problem string    `json:"problem"`
}

// List returns the mailboxes that are on and can sign in.
func (t *TriageClient) List(ctx context.Context) ([]TriageMailbox, error) {
	var out struct {
		Mailboxes []TriageMailbox `json:"mailboxes"`
	}
	err := t.c.call(ctx, readTimeout, "/v1/triage/list", struct{}{}, &out)
	return out.Mailboxes, err
}

// Password makes an app password for a mailbox's runs, in place of the one before.
func (t *TriageClient) Password(ctx context.Context, address string) (string, error) {
	var out struct {
		Secret string `json:"secret"`
	}
	err := t.c.call(ctx, changeTimeout, "/v1/triage/password", map[string]string{"address": address}, &out)
	if err == nil && out.Secret == "" {
		err = fmt.Errorf("%w: /v1/triage/password answered with no password", ErrUnavailable)
	}
	return out.Secret, err
}

// Report records a run.
func (t *TriageClient) Report(ctx context.Context, r TriageReport) error {
	r.Time = r.Time.UTC()
	return t.c.call(ctx, changeTimeout, "/v1/triage/report", r, &struct{}{})
}
