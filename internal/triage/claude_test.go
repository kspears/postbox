package triage

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/kspears/postbox/internal/mailmcp"
)

// fake answers each request with reply, as the Messages API would, and keeps the bodies sent.
func fake(t *testing.T, reply func(call int) (stop, text string)) (*Claude, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		stop, text := reply(len(bodies))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "m", "stop_reason": stop,
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "", "signature": "s"},
				map[string]any{"type": "text", "text": text},
			},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	t.Cleanup(srv.Close)
	return New("test-key", DefaultModel, option.WithBaseURL(srv.URL), option.WithMaxRetries(0)), &bodies
}

func TestJudge(t *testing.T) {
	c, bodies := fake(t, func(int) (string, string) {
		return "end_turn", `{"answers":[
			{"n":2,"action":"file","folder":"Receipts","unsubscribe":false,"reason":"a receipt"},
			{"n":1,"action":"trash","folder":"","unsubscribe":true,"reason":"an ad"},
			{"n":3,"action":"keep","folder":"","unsubscribe":false,"reason":"first"},
			{"n":3,"action":"trash","folder":"","unsubscribe":false,"reason":"second"},
			{"n":9,"action":"trash","folder":"","unsubscribe":false,"reason":"no such message"}]}`
	})
	got := c.Judge(t.Context(), mailmcp.TriageRequest{
		Instructions: "Keep mail from the club.", Folders: []string{"Receipts"},
		Messages: []mailmcp.TriageMessage{{Sender: "a@shop.example", Subject: "Sale"}, {Subject: "Receipt"}, {}, {}},
	})
	if len(got) != 4 {
		t.Fatalf("%d verdicts, want 4", len(got))
	}
	if v := got[0]; !v.Judged || v.Action != mailmcp.Trash || !v.Unsubscribe {
		t.Errorf("first = %+v", v)
	}
	if v := got[1]; !v.Judged || v.Action != mailmcp.File || v.Folder != "Receipts" {
		t.Errorf("second = %+v", v)
	}
	if got[2].Judged || got[3].Judged {
		t.Errorf("a message answered twice, or not at all, was judged: %+v", got[2:])
	}
	for _, want := range []string{"Keep mail from the club.", "a@shop.example", `"` + DefaultModel + `"`, "json_schema"} {
		if !strings.Contains((*bodies)[0], want) {
			t.Errorf("the request has no %q", want)
		}
	}
	if c.Requests != 1 || c.Input != 10 || c.Output != 5 {
		t.Errorf("counted %d requests, %d in, %d out", c.Requests, c.Input, c.Output)
	}
}

// One bad answer leaves its own batch unjudged and no other.
func TestJudgeBatches(t *testing.T) {
	for name, bad := range map[string][2]string{
		"cut short": {"max_tokens", `{"answers":[`},
		"refused":   {"refusal", ""},
		"not JSON":  {"end_turn", "I would rather not."},
	} {
		t.Run(name, func(t *testing.T) {
			c, bodies := fake(t, func(call int) (string, string) {
				if call == 1 {
					return bad[0], bad[1]
				}
				return "end_turn", `{"answers":[{"n":1,"action":"trash","folder":"","unsubscribe":false,"reason":"ad"}]}`
			})
			got := c.Judge(t.Context(), mailmcp.TriageRequest{Messages: make([]mailmcp.TriageMessage, batchSize+1)})
			if len(got) != batchSize+1 || len(*bodies) != 2 {
				t.Fatalf("%d verdicts in %d requests", len(got), len(*bodies))
			}
			for i, v := range got[:batchSize] {
				if v.Judged || v.Reason == "" {
					t.Fatalf("message %d of the bad batch: %+v", i, v)
				}
			}
			if !got[batchSize].Judged {
				t.Errorf("the good batch was not judged: %+v", got[batchSize])
			}
		})
	}
}
