package api

import (
	"strings"
	"testing"
)

func TestTriage(t *testing.T) {
	status, answer := 200, `{}`
	var path string
	var sent map[string]any
	x := newAccountHarness(t, func(p string, body map[string]any) (int, string) {
		path, sent = p, body
		return status, answer
	})
	want := func(what, method, path, body string, confirmed bool, code int, contains ...string) {
		t.Helper()
		w := x.send(method, path, body, confirmed)
		if w.Code != code {
			t.Errorf("%s: %d %s, want %d", what, w.Code, w.Body, code)
		}
		for _, c := range contains {
			if !strings.Contains(w.Body.String(), c) {
				t.Errorf("%s: %s, want %s", what, w.Body, c)
			}
		}
	}

	answer = `{"on":false,"instructions":{"version":0,"text":""}}`
	want("nothing yet", "GET", "/api/triage", "", false, 200, `"on":false`, `"version":0`)
	if w := x.send("GET", "/api/triage", "", false); strings.Contains(w.Body.String(), "changed") || strings.Contains(w.Body.String(), "suggestion") {
		t.Errorf("nothing yet: %s", w.Body)
	}
	answer = `{"on":true,"last_run":{"time":"2026-12-30T14:00:00Z","moved":4,"kept":2,"problem":""},
		"instructions":{"version":3,"text":"- Ads to Trash","changed":"2026-12-29T10:00:00Z","changed_by":"owner:a@example.test"},
		"suggestion":{"text":"- Gi\u200bving","time":"2026-12-30T10:00:00Z"}}`
	want("all of it", "GET", "/api/triage", "", false, 200, `"moved":4`, `"changedBy":""`, `"text":"- Giving"`)
	answer = `{"on":true,"instructions":{"version":3,"text":"x","changed":"2026-12-29T10:00:00Z","changed_by":"admin@example.test"}}`
	want("changed by an admin", "GET", "/api/triage", "", false, 200, `"changedBy":"admin@example.test"`)

	answer = `{"on":true,"instructions":{"version":1,"text":"x","changed":"2026-12-29T10:00:00Z","changed_by":"mailbox:a@example.test"}}`
	want("copied from the mailbox", "GET", "/api/triage", "", false, 200, `"changedBy":""`, `"copied":true`)

	answer = `{}`
	calls := x.api.calls
	want("on, password not entered", "PUT", "/api/triage", `{"on":true}`, false, 403, "confirm_needed")
	want("neither", "PUT", "/api/triage", `{}`, true, 400)
	if x.api.calls != calls {
		t.Error("a refused switch reached mailctl")
	}
	want("on", "PUT", "/api/triage", `{"on":true}`, true, 204)
	if path != "/v1/triage/set" || sent["on"] != true || sent["address"] != "a@example.test" || sent["password"] != sessionPassword {
		t.Errorf("sent %s %v", path, sent)
	}
	want("off needs no password", "PUT", "/api/triage", `{"on":false}`, false, 204)
	want("save", "PUT", "/api/triage/instructions", `{"text":"- Keep","version":3}`, false, 204)
	if path != "/v1/triage/instructions" || sent["text"] != "- Keep" || sent["version"] != 3.0 {
		t.Errorf("sent %s %v", path, sent)
	}
	want("discard", "POST", "/api/triage/discard", `{"version":4}`, false, 204)
	if path != "/v1/triage/discard" || sent["version"] != 4.0 {
		t.Errorf("sent %s %v", path, sent)
	}

	for _, c := range []struct {
		mailctl int
		answer  string
		code    int
		error   string
	}{
		{409, "changed", 409, "changed"},
		{400, "text_too_long", 400, "text_too_long"},
		{503, "unavailable", 503, "unavailable"},
		{429, "too_many_attempts", 429, "throttled"},
	} {
		status, answer = c.mailctl, `{"error":"`+c.answer+`"}`
		want("save answered "+c.answer, "PUT", "/api/triage/instructions", `{"text":"x","version":1}`, false, c.code, `"`+c.error+`"`)
	}
	status, answer = 409, `{"error":"limit_reached"}`
	want("no app password free", "PUT", "/api/triage", `{"on":true}`, true, 409, "limit_reached")
	// mailctl without triage, or an older one.
	status, answer = 404, `{"error":"not_found"}`
	want("not offered", "GET", "/api/triage", "", false, 404, "not_found")
}
