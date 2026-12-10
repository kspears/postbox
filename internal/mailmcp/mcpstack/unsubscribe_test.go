//go:build stacktest

package mcpstack

import (
	"testing"

	"github.com/emersion/go-imap/v2"
)

// Criterion 24. test.sh checks the listener saw exactly one request.
func TestUnsubscribe(t *testing.T) {
	const box = "mcpunsub@example.test"
	cs := connect(t, box, env(t, "MCP_UNSUB_PW"), "198.51.100.33")
	type result struct {
		Result string `json:"result"`
		Reason string `json:"reason"`
	}
	for _, c := range []struct {
		subject, result, reason string
		can                     bool
	}{
		{"Weekly deals", "unsubscribed", "", true},
		{"Mailto only", "could_not", "no one-click unsubscribe", false},
		{"Unsigned post", "could_not", "sender not verified", false},
	} {
		uid, _ := find(t, box, "INBOX", c.subject)
		var read struct {
			Messages []struct {
				CanUnsubscribe bool `json:"can_unsubscribe"`
			} `json:"messages"`
		}
		call(t, cs, "read_conversation", map[string]any{"folder": "INBOX", "uid": uid}, &read)
		if len(read.Messages) != 1 || read.Messages[0].CanUnsubscribe != c.can {
			t.Errorf("%s: can_unsubscribe %+v, want %v", c.subject, read, c.can)
		}
		var got result
		call(t, cs, "unsubscribe", map[string]any{"folder": "INBOX", "uid": imap.UID(uid)}, &got)
		if got.Result != c.result || got.Reason != c.reason {
			t.Errorf("%s: %+v, want %s %q", c.subject, got, c.result, c.reason)
		}
	}
	counts := map[string]int{}
	for _, e := range activity(t, cs) {
		counts[e.Action]++
	}
	if counts["unsubscribed"] != 1 || counts["could_not_unsubscribe"] != 2 {
		t.Errorf("activity: %v", counts)
	}
}
