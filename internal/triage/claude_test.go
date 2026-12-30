package triage

import (
	"encoding/json"
	"fmt"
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

// A message that spoils every batch it is in is found, and the mail beside it is judged.
func TestJudgeBatches(t *testing.T) {
	for name, bad := range map[string][2]string{
		"cut short": {"max_tokens", `{"answers":[`},
		"refused":   {"refusal", ""},
		"not JSON":  {"end_turn", "I would rather not."},
	} {
		t.Run(name, func(t *testing.T) {
			var c *Claude
			var bodies *[]string
			c, bodies = fake(t, func(call int) (string, string) {
				body := (*bodies)[call-1]
				if strings.Contains(body, "poison") {
					return bad[0], bad[1]
				}
				var answers []string
				for n := range strings.Count(body, `\"n\":`) {
					answers = append(answers, fmt.Sprintf(`{"n":%d,"action":"trash","folder":"","unsubscribe":false,"reason":"ad"}`, n+1))
				}
				return "end_turn", `{"answers":[` + strings.Join(answers, ",") + `]}`
			})
			msgs := make([]mailmcp.TriageMessage, 2*batchSize)
			msgs[7].Subject = "poison"
			got := c.Judge(t.Context(), mailmcp.TriageRequest{Messages: msgs})
			if len(got) != len(msgs) {
				t.Fatalf("%d verdicts", len(got))
			}
			for i, v := range got {
				if v.Judged != (i != 7) || v.Unusable != (i == 7) {
					t.Errorf("message %d: %+v", i, v)
				}
			}
			if len(*bodies) > 12 {
				t.Errorf("%d requests", len(*bodies))
			}
		})
	}
}

// When Claude cannot be reached, or answers nothing usable at all, the requests stay few.
func TestJudgeFailsWhole(t *testing.T) {
	c, bodies := fake(t, func(int) (string, string) { return "refusal", "" })
	for i, v := range c.Judge(t.Context(), mailmcp.TriageRequest{Messages: make([]mailmcp.TriageMessage, 8*batchSize)}) {
		if v.Judged || v.Unreachable || v.Reason == "" {
			t.Fatalf("message %d: %+v", i, v)
		}
	}
	if want := 8 + 2*maxSplits; len(*bodies) != want {
		t.Errorf("%d requests, want %d", len(*bodies), want)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer srv.Close()
	c = New("test-key", DefaultModel, option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
	for i, v := range c.Judge(t.Context(), mailmcp.TriageRequest{Messages: make([]mailmcp.TriageMessage, 2)}) {
		if v.Judged || v.Unusable || !v.Unreachable {
			t.Errorf("message %d, with Claude down: %+v", i, v)
		}
	}
}
