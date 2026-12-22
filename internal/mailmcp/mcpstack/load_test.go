//go:build stacktest

package mcpstack

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestReadLoad reads uid 1 of INBOX from two mailboxes at once, MCP_LOAD_READERS readers in
// all, for MCP_LOAD_ROUNDS rounds, and reports how many reads were answered and how many bodies
// came back as text. The container's memory is read from outside while it runs (open question
// 13 in docs/specs/mail-mcp.md). It runs only when MCP_LOAD_PW1 and MCP_LOAD_PW2, the app
// passwords of mcpread and mcpheavy, are set.
func TestReadLoad(t *testing.T) {
	pw1, pw2 := os.Getenv("MCP_LOAD_PW1"), os.Getenv("MCP_LOAD_PW2")
	if pw1 == "" || pw2 == "" {
		t.Skip("set MCP_LOAD_PW1 and MCP_LOAD_PW2 to run")
	}
	readers, rounds := envInt("MCP_LOAD_READERS", 8), envInt("MCP_LOAD_ROUNDS", 3)
	mailboxes := []struct{ name, pw string }{{"mcpread@example.test", pw1}, {"mcpheavy@example.test", pw2}}
	var answered, text, failed, errs atomic.Int64
	start := time.Now()
	for round := range rounds {
		var wg sync.WaitGroup
		for i := range readers {
			m := mailboxes[i%2]
			wg.Go(func() {
				cs := connect(t, m.name, m.pw, "192.0.2."+strconv.Itoa(100+i))
				out, isErr := callText(t, cs, "read_conversation", map[string]any{"folder": "INBOX", "uid": 1})
				if isErr {
					errs.Add(1)
					t.Logf("round %d reader %d: %.200s", round, i, out)
					return
				}
				answered.Add(1)
				var res struct{ Messages []struct{ Body string } }
				lines := strings.Split(out, "\n")
				if err := json.Unmarshal([]byte(strings.Join(lines[2:len(lines)-1], "\n")), &res); err != nil || len(res.Messages) != 1 {
					t.Errorf("round %d reader %d: %v", round, i, err)
					return
				}
				if res.Messages[0].Body == "[This message could not be turned into text.]" {
					failed.Add(1)
				} else {
					text.Add(1)
				}
			})
		}
		wg.Wait()
	}
	t.Logf("%d readers x %d rounds in %v: %d answered (%d text, %d could not be turned into text), %d tool errors",
		readers, rounds, time.Since(start).Round(time.Second), answered.Load(), text.Load(), failed.Load(), errs.Load())
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}
