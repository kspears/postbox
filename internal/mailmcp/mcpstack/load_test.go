//go:build stacktest

package mcpstack

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

type readOut struct {
	Messages []struct {
		UID         uint32 `json:"uid"`
		Body        string `json:"body"`
		BodyOmitted bool   `json:"body_omitted"`
	} `json:"messages"`
	Omitted int `json:"messages_omitted"`
}

// A conversation whose headers a sender filled to every cap is read up to 1 MiB of headers,
// newest first; the older messages are counted in messages_omitted and each is still read
// alone by uid, however large its own headers. A conversation in a missing folder says so.
func TestHeaderBudget(t *testing.T) {
	fillThread(t, "mcpread@example.test", "Budget", "caps", 100)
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
	// A folder that is not there is named as such, not taken for a conversation that is not.
	if text, isErr := callText(t, cs, "read_conversation", map[string]any{"folder": "No such folder", "id": 1}); !isErr || text != "No folder named No such folder." {
		t.Errorf("a missing folder: %q", text)
	}
	var one readOut
	call(t, cs, "read_conversation", map[string]any{"folder": "Budget", "uid": 1}, &one)
	if len(one.Messages) != 1 || one.Messages[0].Body != "Body." {
		t.Errorf("the oldest by uid: %+v", one.Messages)
	}
}

// ltMessage is message k of a thread whose display names, subject, attachment names and body
// are all "<": 21 people in each of From, To and Cc, 51 attachments with 1,000-character names
// and a 180-character subtype. It gave a 16.8 MB answer before the header budget.
func ltMessage(k int) string {
	name := `"` + strings.Repeat("<", 200) + `"`
	addrs := func(tag string) string {
		var list []string
		for i := range 21 {
			list = append(list, fmt.Sprintf("%s <%s%02d%s@x.test>", name, tag, i, strings.Repeat("a", 300)))
		}
		return strings.Join(list, ",\r\n ")
	}
	var parts strings.Builder
	for j := range 51 {
		fmt.Fprintf(&parts, "--B\r\nContent-Type: application/x-%s\r\nContent-Disposition: attachment; filename=\"%s%d\"\r\n\r\nAA\r\n",
			strings.Repeat("b", 180), strings.Repeat("<", 1000), j)
	}
	refs := ""
	if k > 0 {
		refs = "In-Reply-To: <big0@x.test>\r\nReferences: <big0@x.test>\r\n"
	}
	return fmt.Sprintf("From: %s\r\nTo: %s\r\nCc: %s\r\nSubject: %s\r\nDate: Thu, 17 Dec 2026 10:%02d:00 +0000\r\n"+
		"Message-ID: <big%d@x.test>\r\n%sMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n"+
		"--B\r\nContent-Type: text/plain\r\n\r\n%s\r\n%s--B--\r\n",
		addrs("f"), addrs("t"), addrs("c"), strings.Repeat("<", 400), k%60, k, refs, strings.Repeat("<", 200), parts.String())
}

// fillThread puts a thread of n messages of shape ("caps" or "lt") in folder.
func fillThread(t *testing.T, mailbox, folder, shape string, n int) {
	t.Helper()
	message := hostileMessage
	if shape == "lt" {
		message = ltMessage
	}
	msgs := make([]string, n)
	for i := range msgs {
		msgs[i] = message(i)
	}
	pool, acct := owner(t, mailbox)
	fill(t, pool, acct, folder, msgs)
}

// TestReadLoad loads the server from two mailboxes at once, MCP_LOAD_READERS callers in all, for
// MCP_LOAD_ROUNDS rounds, and reports how many calls were answered, how many bodies came back
// as text, and the largest answer. MCP_LOAD_SHAPE says what is read: "body" (the default),
// uid 1 of INBOX; "caps" or "lt", a hostile thread of 100 messages it first writes to the new
// folder MCP_LOAD_FOLDER in each mailbox (see hostileMessage and ltMessage). MCP_LOAD_TOOL is
// read_conversation (the default), list_conversations or search, for MCP_LOAD_QUERY. With MCP_LOAD_PW3, the app
// password of mcppaging, an ordinary reader reads a 20-message thread there over and over while
// the load runs, and reports how long its reads took.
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
	tool, folder := os.Getenv("MCP_LOAD_TOOL"), os.Getenv("MCP_LOAD_FOLDER")
	if tool == "" {
		tool = "read_conversation"
	}
	args := map[string]any{"folder": "INBOX", "uid": 1}
	if shape := os.Getenv("MCP_LOAD_SHAPE"); shape != "" && shape != "body" {
		for _, m := range mailboxes {
			fillThread(t, m.name, folder, shape, 100)
		}
		// The thread's id is its oldest message's uid, the first in a new folder.
		args = map[string]any{"folder": folder, "id": 1}
	}
	switch tool {
	case "list_conversations":
		args = map[string]any{"folder": args["folder"]}
	case "search":
		args = map[string]any{"query": cmp.Or(os.Getenv("MCP_LOAD_QUERY"), "x.test"), "in": args["folder"]}
	}

	stop := make(chan struct{})
	var probe sync.WaitGroup
	var waits []time.Duration
	if pw3 := os.Getenv("MCP_LOAD_PW3"); pw3 != "" {
		const ordinary = "mcppaging@example.test"
		pool, acct := owner(t, ordinary)
		var thread []string
		for i := range 20 {
			h := fmt.Sprintf("From: Colleague %d <colleague%d@example.org>\r\nTo: Team <team@example.org>\r\nSubject: Re: Plans\r\nMessage-ID: <plans-%s-%d@example.org>\r\n", i, i, folder, i)
			if i > 0 {
				h += fmt.Sprintf("In-Reply-To: <plans-%s-0@example.org>\r\nReferences: <plans-%s-0@example.org>\r\n", folder, folder)
			}
			thread = append(thread, h)
		}
		fill(t, pool, acct, "Ordinary"+folder, thread)
		cs := connect(t, ordinary, pw3, "192.0.2.99")
		probe.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(500 * time.Millisecond):
				}
				start := time.Now()
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "read_conversation", Arguments: map[string]any{"folder": "Ordinary" + folder, "id": 1}})
				if err != nil || res.IsError {
					t.Logf("ordinary read: %v", err)
					continue
				}
				waits = append(waits, time.Since(start))
			}
		})
	}

	var answered, text, failed, omitted, errs, largest atomic.Int64
	start := time.Now()
	for round := range rounds {
		var wg sync.WaitGroup
		for i := range readers {
			m := mailboxes[i%2]
			wg.Go(func() {
				cs := connect(t, m.name, m.pw, "192.0.2."+strconv.Itoa(100+i))
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
				if err != nil || res.IsError {
					errs.Add(1)
					if err == nil {
						err = fmt.Errorf("%.200s", res.Content[0].(*mcp.TextContent).Text)
					}
					t.Logf("round %d caller %d: %v", round, i, err)
					return
				}
				answered.Add(1)
				out := res.Content[0].(*mcp.TextContent).Text
				for n := int64(len(out)); ; {
					if l := largest.Load(); n <= l || largest.CompareAndSwap(l, n) {
						break
					}
				}
				if tool != "read_conversation" {
					return
				}
				var read readOut
				lines := strings.Split(out, "\n")
				if err := json.Unmarshal([]byte(strings.Join(lines[2:len(lines)-1], "\n")), &read); err != nil || len(read.Messages) == 0 {
					t.Errorf("round %d caller %d: %v", round, i, err)
					return
				}
				for _, msg := range read.Messages {
					switch {
					case msg.BodyOmitted:
						omitted.Add(1)
					case msg.Body == "[This message could not be turned into text.]":
						failed.Add(1)
					default:
						text.Add(1)
					}
				}
			})
		}
		wg.Wait()
	}
	close(stop)
	probe.Wait()
	t.Logf("%s, %d callers x %d rounds in %v: %d answered, largest %d KB (%d bodies as text, %d could not be turned into text, %d omitted), %d errors",
		tool, readers, rounds, time.Since(start).Round(time.Second), answered.Load(), largest.Load()>>10, text.Load(), failed.Load(), omitted.Load(), errs.Load())
	if len(waits) > 0 {
		slices.Sort(waits)
		t.Logf("ordinary reads: %d, median %v, slowest %v", len(waits), waits[len(waits)/2].Round(time.Millisecond), waits[len(waits)-1].Round(time.Millisecond))
	}
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}
