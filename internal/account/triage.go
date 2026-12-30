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
	ErrChanged       = errors.New("account API: the instructions changed meanwhile")
	ErrTextTooLong   = errors.New("account API: text too long")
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

// What stands before the mailbox's address in ChangedBy: its owner saved the text, or it was copied
// from the mailbox, where who wrote it is not known.
const (
	OwnerPrefix  = "owner:"
	CopiedPrefix = "mailbox:"
)

// StoredInstructions is what mailctl holds of a mailbox's cleanup instructions. Known is false until
// something was saved. Suggested is when a suggestion that waits was made, zero for none; its text
// is for people only.
type StoredInstructions struct {
	Known   bool      `json:"known"`
	Text    string    `json:"text"`
	Changed time.Time `json:"changed"`
	// ChangedBy is OwnerPrefix or CopiedPrefix and the address, or an admin.
	ChangedBy string    `json:"changed_by"`
	Suggested time.Time `json:"suggested"`
}

// Instructions reads a mailbox's cleanup instructions. ErrNotFound means that this mailctl keeps none.
func (t *TriageClient) Instructions(ctx context.Context, address string) (StoredInstructions, error) {
	var out StoredInstructions
	err := t.c.call(ctx, readTimeout, "/v1/triage/instructions/read", map[string]string{"address": address}, &out)
	return out, err
}

// Suggest leaves text for a person to put in force.
func (t *TriageClient) Suggest(ctx context.Context, address, text string) error {
	return t.c.call(ctx, changeTimeout, "/v1/triage/instructions/suggest", map[string]string{"address": address, "text": text}, &struct{}{})
}

// InstructionsCopy is what a mailbox held of its instructions before mailctl did. A zero time means
// there is no such text.
type InstructionsCopy struct {
	Text       string
	Changed    time.Time
	Suggestion string
	Suggested  time.Time
}

// Copy hands over c. mailctl ignores it once it holds anything for the mailbox.
func (t *TriageClient) Copy(ctx context.Context, address string, c InstructionsCopy) error {
	in := map[string]any{"address": address}
	if !c.Changed.IsZero() {
		in["text"], in["changed"] = c.Text, c.Changed.UTC()
	}
	if !c.Suggested.IsZero() {
		in["suggestion"], in["suggested"] = c.Suggestion, c.Suggested.UTC()
	}
	return t.c.call(ctx, changeTimeout, "/v1/triage/instructions/copy", in, &struct{}{})
}

// TriageStatus is what an owner sees of their daily triage.
type TriageStatus struct {
	On bool `json:"on"`
	// LastRun is nil before the first run.
	LastRun      *TriageRun `json:"last_run"`
	Instructions struct {
		// Version is what a change is based on; mailctl refuses one based on an older version.
		Version   int       `json:"version"`
		Text      string    `json:"text"`
		Changed   time.Time `json:"changed"`
		ChangedBy string    `json:"changed_by"`
	} `json:"instructions"`
	// Suggestion is text Claude suggested, or nil when none waits.
	Suggestion *struct {
		Text string    `json:"text"`
		Time time.Time `json:"time"`
	} `json:"suggestion"`
}

// TriageRun is one run as its owner sees it.
type TriageRun struct {
	Time    time.Time `json:"time"`
	Moved   int       `json:"moved"`
	Kept    int       `json:"kept"`
	Problem string    `json:"problem"`
}

// Triage returns the mailbox's daily triage. ErrNotFound means mailctl offers none.
func (c *Client) Triage(ctx context.Context, cr Credentials) (TriageStatus, error) {
	var out TriageStatus
	err := c.call(ctx, readTimeout, "/v1/triage/status", cr, &out)
	return out, err
}

// SetTriage switches the mailbox's daily triage.
func (c *Client) SetTriage(ctx context.Context, cr Credentials, on bool) error {
	in := struct {
		Credentials
		On bool `json:"on"`
	}{cr, on}
	return c.call(ctx, changeTimeout, "/v1/triage/set", in, &struct{}{})
}

// SaveInstructions puts text in force and drops the suggestion.
func (c *Client) SaveInstructions(ctx context.Context, cr Credentials, text string, version int) error {
	in := struct {
		Credentials
		Text    string `json:"text"`
		Version int    `json:"version"`
	}{cr, text, version}
	return c.call(ctx, changeTimeout, "/v1/triage/instructions", in, &struct{}{})
}

// DiscardSuggestion drops the text Claude suggested.
func (c *Client) DiscardSuggestion(ctx context.Context, cr Credentials, version int) error {
	in := struct {
		Credentials
		Version int `json:"version"`
	}{cr, version}
	return c.call(ctx, changeTimeout, "/v1/triage/discard", in, &struct{}{})
}
