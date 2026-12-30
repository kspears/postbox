package account

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTriageCalls(t *testing.T) {
	var status int
	var answer, sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = r.Header.Get("Authorization") + " " + r.URL.Path + " " + string(b)
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := NewTriage(srv.URL, "k")

	status, answer = 200, `{"mailboxes":[{"address":"a@example.test","since":"2026-12-30T14:00:00Z"}]}`
	list, err := c.List(t.Context())
	if err != nil || len(list) != 1 || !list[0].LastRun.IsZero() || list[0].Since.IsZero() || sent != "Bearer k /v1/triage/list {}" {
		t.Errorf("%+v, %v; sent %s", list, err, sent)
	}
	answer = `{"secret":"s"}`
	if got, err := c.Password(t.Context(), "a@example.test"); got != "s" || err != nil {
		t.Errorf("%q, %v", got, err)
	}
	answer = `{}`
	if _, err := c.Password(t.Context(), "a@example.test"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no password: %v", err)
	}
	at := time.Date(2026, 12, 30, 6, 0, 0, 0, time.FixedZone("", -8*3600))
	if err := c.Report(t.Context(), TriageReport{Address: "a@example.test", Time: at, Moved: 1}); err != nil ||
		sent != `Bearer k /v1/triage/report {"address":"a@example.test","time":"2026-12-30T14:00:00Z","moved":1,"kept":0,"problem":""}` {
		t.Errorf("%v; sent %s", err, sent)
	}
	status, answer = 409, `{"error":"not_enabled"}`
	if _, err := c.Password(t.Context(), "a@example.test"); !errors.Is(err, ErrTriageOff) {
		t.Errorf("off: %v", err)
	}
	status, answer = 429, `{"error":"too_many_issued"}`
	if _, err := c.Password(t.Context(), "a@example.test"); !errors.Is(err, ErrTooManyIssued) {
		t.Errorf("too many: %v", err)
	}
}
