//go:build stacktest

package mcpstack

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wide is a name of 4-byte characters, at or past every cap the server puts on a header value.
var wide = strings.Repeat("😀", 400)

// hostileMessage is message i of a thread a sender fills to every cap: 25 people in To and in
// Cc, each with a name and address of 4-byte characters, and 55 attachments whose names and
// types are as long as the server shows. Message 0 starts the thread; the rest answer it.
func hostileMessage(i int) string {
	var people []string
	for p := range 25 {
		people = append(people, fmt.Sprintf(`"%s %d" <%s%d@example.org>`, wide, p, wide, p))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: \"%s\" <%s@example.org>\r\nTo: %s\r\nCc: %s\r\nSubject: %s\r\n", wide, wide,
		strings.Join(people, ",\r\n "), strings.Join(people, ",\r\n "), wide)
	fmt.Fprintf(&b, "Message-ID: <hostile-%d@example.org>\r\nDate: %s\r\n", i,
		time.Date(2026, 12, 1, 0, i, 0, 0, time.UTC).Format(time.RFC1123Z))
	if i > 0 {
		b.WriteString("In-Reply-To: <hostile-0@example.org>\r\nReferences: <hostile-0@example.org>\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nBody.\r\n")
	name := url.PathEscape(wide)
	for a := range 55 {
		fmt.Fprintf(&b, "--b\r\nContent-Type: application/x-%s%d\r\nContent-Disposition: attachment; filename*=UTF-8''%s%d\r\n\r\nx\r\n",
			strings.Repeat("a", 300), a, name, a)
	}
	// fill ends every message in a line of its own, which lands after the last part.
	b.WriteString("--b--\r\n")
	return b.String()
}

// fillHostile puts a hostile thread of n messages in folder.
func fillHostile(t *testing.T, mailbox, folder string, n int) {
	t.Helper()
	pool, acct := owner(t, mailbox)
	msgs := make([]string, n)
	for i := range msgs {
		msgs[i] = hostileMessage(i)
	}
	fill(t, pool, acct, folder, msgs)
}

type readOut struct {
	Messages []struct {
		UID  uint32 `json:"uid"`
		Body string `json:"body"`
	} `json:"messages"`
	Omitted int `json:"messages_omitted"`
}

// A conversation whose headers a sender filled to every cap is read up to 1 MiB of headers,
// newest first; the older messages are counted in messages_omitted and each is still read
// alone by uid, however large its own headers.
func TestHeaderBudget(t *testing.T) {
	fillHostile(t, "mcpread@example.test", "Budget", 100)
	cs := connect(t, "mcpread@example.test", env(t, "MCP_READ_PW"), "198.51.100.15")
	var list struct {
		Conversations []conv `json:"conversations"`
	}
	call(t, cs, "list_conversations", map[string]any{"folder": "Budget"}, &list)
	if len(list.Conversations) != 1 || len(list.Conversations[0].UIDs) != 100 {
		t.Fatalf("%+v", list.Conversations)
	}
	text, isErr := callText(t, cs, "read_conversation", map[string]any{"folder": "Budget", "id": list.Conversations[0].ID})
	lines := strings.Split(text, "\n")
	var out readOut
	if isErr || !isWrapped(text) || json.Unmarshal([]byte(strings.Join(lines[2:len(lines)-1], "\n")), &out) != nil {
		t.Fatalf("%.300s", text)
	}
	t.Logf("%d messages, %d omitted, %d KB", len(out.Messages), out.Omitted, len(text)>>10)
	n := len(out.Messages)
	if n == 0 || n >= 100 || out.Omitted != 100-n || out.Messages[n-1].UID != 100 || len(text) > 1<<20+64<<10 {
		t.Errorf("%d messages, %d omitted, newest %d, %d bytes", n, out.Omitted, out.Messages[n-1].UID, len(text))
	}
	var one readOut
	call(t, cs, "read_conversation", map[string]any{"folder": "Budget", "uid": 1}, &one)
	if len(one.Messages) != 1 || one.Messages[0].Body != "Body." {
		t.Errorf("the oldest by uid: %+v", one.Messages)
	}
}

// TestReadLoad reads from two mailboxes at once, MCP_LOAD_READERS readers in all, for
// MCP_LOAD_ROUNDS rounds, and reports how many reads were answered, how many bodies came back
// as text, and the size of the largest answer. It reads uid 1 of INBOX, or with MCP_LOAD_THREAD
// set to a new folder's name, a hostile thread of 100 messages it first writes there in each
// mailbox.
// The container's memory is read from outside while it runs (open questions 10 and 13 in
// docs/specs/mail-mcp.md). It runs only when MCP_LOAD_PW1 and MCP_LOAD_PW2, the app passwords
// of mcpread and mcpheavy, are set.
func TestReadLoad(t *testing.T) {
	pw1, pw2 := os.Getenv("MCP_LOAD_PW1"), os.Getenv("MCP_LOAD_PW2")
	if pw1 == "" || pw2 == "" {
		t.Skip("set MCP_LOAD_PW1 and MCP_LOAD_PW2 to run")
	}
	readers, rounds := envInt("MCP_LOAD_READERS", 8), envInt("MCP_LOAD_ROUNDS", 3)
	mailboxes := []struct{ name, pw string }{{"mcpread@example.test", pw1}, {"mcpheavy@example.test", pw2}}
	args := map[string]any{"folder": "INBOX", "uid": 1}
	if folder := os.Getenv("MCP_LOAD_THREAD"); folder != "" {
		for _, m := range mailboxes {
			fillHostile(t, m.name, folder, 100)
		}
		// The thread's id is its oldest message's uid, the first in a new folder.
		args = map[string]any{"folder": folder, "id": 1}
	}
	var answered, text, failed, errs, largest atomic.Int64
	start := time.Now()
	for round := range rounds {
		var wg sync.WaitGroup
		for i := range readers {
			m := mailboxes[i%2]
			wg.Go(func() {
				cs := connect(t, m.name, m.pw, "192.0.2."+strconv.Itoa(100+i))
				out, isErr := callText(t, cs, "read_conversation", args)
				if isErr {
					errs.Add(1)
					t.Logf("round %d reader %d: %.200s", round, i, out)
					return
				}
				answered.Add(1)
				for n := int64(len(out)); ; {
					if l := largest.Load(); n <= l || largest.CompareAndSwap(l, n) {
						break
					}
				}
				var res readOut
				lines := strings.Split(out, "\n")
				if err := json.Unmarshal([]byte(strings.Join(lines[2:len(lines)-1], "\n")), &res); err != nil || len(res.Messages) == 0 {
					t.Errorf("round %d reader %d: %v", round, i, err)
					return
				}
				for _, msg := range res.Messages {
					if msg.Body == "[This message could not be turned into text.]" {
						failed.Add(1)
					} else {
						text.Add(1)
					}
				}
			})
		}
		wg.Wait()
	}
	t.Logf("%d readers x %d rounds in %v: %d answered, largest %d KB (%d bodies as text, %d could not be turned into text), %d tool errors",
		readers, rounds, time.Since(start).Round(time.Second), answered.Load(), largest.Load()>>10, text.Load(), failed.Load(), errs.Load())
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}
