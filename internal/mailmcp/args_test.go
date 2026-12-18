package mailmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
)

// Every free-text argument is refused past its cap before any work that grows with its length:
// these calls would otherwise reach hasLink, the address parser or the mail server.
func TestArgumentCaps(t *testing.T) {
	h := &Handler{cfg: Config{Folder: DefaultFolder}, clock: &clock.Clock{}}
	s := &session{mailbox: "a@example.test"}
	ctx := t.Context()
	long := func(n int) string { return strings.Repeat("é", n) }
	calls := map[string]func() (any, error){
		"folder name": func() (any, error) {
			return h.createFolder(ctx, s, createFolderArgs{Name: long(maxFolderName + 1), Reason: "r"})
		},
		"control character": func() (any, error) { return h.createFolder(ctx, s, createFolderArgs{Name: "Bills\x00", Reason: "r"}) },
		"draft subject": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: []string{"b@example.test"}, Subject: long(maxSubject + 1)})
		},
		"draft body": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: []string{"b@example.test"}, Body: long(maxDraftBody + 1)})
		},
		"reply body": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{ReplyTo: &replyRef{Folder: "INBOX", UID: 1}, Body: long(maxDraftBody + 1)})
		},
		"address": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: []string{long(maxAddress) + "@example.test"}})
		},
		"recipients": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: make([]string, maxRecipients), Cc: []string{"c@example.test"}})
		},
		"reply folder": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{ReplyTo: &replyRef{Folder: long(maxFolderArg + 1), UID: 1}})
		},
		"list folder": func() (any, error) { return h.listConversations(ctx, s, listArgs{Folder: long(maxFolderArg + 1)}) },
		"cursor": func() (any, error) {
			return h.listConversations(ctx, s, listArgs{Folder: "INBOX", Before: strings.Repeat("1", 1000)})
		},
		"search in": func() (any, error) { return h.search(ctx, s, searchArgs{Query: "x", In: long(maxFolderArg + 1)}) },
		"read folder": func() (any, error) {
			return h.readConversation(ctx, s, readArgs{Folder: long(maxFolderArg + 1), UID: 1})
		},
		"flag folder": func() (any, error) {
			return h.setFlags(ctx, s, flagArgs{Folder: long(maxFolderArg + 1), UIDs: []imap.UID{1}, Read: new(true)})
		},
		"move from": func() (any, error) {
			return h.move(ctx, s, moveArgs{Folder: long(maxFolderArg + 1), UIDs: []imap.UID{1}, To: "trash", Reason: "r"})
		},
		"move to": func() (any, error) {
			return h.move(ctx, s, moveArgs{Folder: "INBOX", UIDs: []imap.UID{1}, To: long(maxFolderArg + 1), Reason: "r"})
		},
		"unsubscribe folder": func() (any, error) {
			return h.unsubscribe(ctx, s, unsubscribeArgs{Folder: long(maxFolderArg + 1), UID: 1})
		},
		"restore entry": func() (any, error) { return h.restore(ctx, s, restoreArgs{Entries: []string{long(maxEntryID + 1)}}) },
	}
	// A refusal for length names the cap.
	caps := map[string]string{"cursor": "40", "restore entry": "64"}
	for name, call := range calls {
		var ue userError
		if _, err := call(); !errors.As(err, &ue) {
			t.Errorf("%s: got %v, want a refusal", name, err)
		} else if c, ok := caps[name]; ok && !strings.Contains(err.Error(), c) {
			t.Errorf("%s: %q does not name the cap, %s", name, err, c)
		}
	}
}

// The largest legitimate call, a save_draft with every argument at its cap and every character
// written as a JSON escape, fits the request body limit.
func TestLargestCallFits(t *testing.T) {
	const astral = "\U0001F600" // one character, twelve bytes as a JSON escape
	escaped := func(n int) string { return strings.Repeat(`\ud83d\ude00`, n) }
	addrs := make([]string, maxRecipients)
	for i := range addrs {
		addrs[i] = `"` + escaped(maxAddress) + `"`
	}
	half := maxRecipients / 2
	args := fmt.Sprintf(`{"to":[%s],"cc":[%s],"subject":"%s","body":"%s"}`,
		strings.Join(addrs[:half], ","), strings.Join(addrs[half:], ","), escaped(maxSubject), escaped(maxDraftBody))
	call := `{"jsonrpc":"2.0","id":4294967295,"method":"tools/call","params":{"name":"save_draft","arguments":` + args + `}}`
	var check struct {
		Params struct {
			Arguments draftArgs `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(call), &check); err != nil || !strings.HasPrefix(check.Params.Arguments.Body, astral) {
		t.Fatalf("the call does not decode: %v", err)
	}
	if len(call) > maxBody {
		t.Errorf("the largest call is %d bytes, over the %d byte limit", len(call), maxBody)
	}
}

// Requests for one mailbox past its in-flight cap are refused with 429; other mailboxes go on.
func TestInFlightCap(t *testing.T) {
	var f inFlight
	var done []func()
	for range maxInFlight {
		release, ok := f.start("a@example.test")
		if !ok {
			t.Fatal("refused under the cap")
		}
		done = append(done, release)
	}
	if _, ok := f.start("a@example.test"); ok {
		t.Error("admitted past the cap")
	}
	if release, ok := f.start("b@example.test"); !ok {
		t.Error("another mailbox was refused")
	} else {
		release()
	}
	done[0]()
	if release, ok := f.start("a@example.test"); !ok {
		t.Error("refused after one finished")
	} else {
		release()
	}
	for _, release := range done[1:] {
		release()
	}
	if len(f.n) != 0 {
		t.Errorf("entries left behind: %v", f.n)
	}

	srv, _ := testHandler(t)
	h := srv.Config.Handler.(*Handler)
	for range maxInFlight {
		h.inFlight.start("a@example.test")
	}
	if status, body := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != http.StatusTooManyRequests || body != msgBusy {
		t.Errorf("past the cap: %d %q", status, body)
	}
}

// A request body over the limit never reaches a tool.
func TestRequestBodyLimit(t *testing.T) {
	srv, _ := testHandler(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_folders","arguments":{"x":"` + strings.Repeat("a", maxBody) + `"}}}`
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/mcp/a@example.test", strings.NewReader(body))
	req.RequestURI = ""
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+goodPW)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Errorf("a %d byte body was accepted", len(body))
	}
}

// postBody sends body as a signed-in MCP request with no MCP-Protocol-Version header, which the
// SDK reads as a protocol old enough to allow batches.
func postBody(t *testing.T, url, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+goodPW)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A JSON-RPC batch would carry any number of calls past maxInFlight, so the server refuses
// one before the SDK reads it, however it is spaced; a single call still goes through.
func TestBatchRefused(t *testing.T) {
	srv, _ := testHandler(t)
	url := srv.URL + "/mcp/a@example.test"
	call := `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"list_folders","arguments":{}}}`
	batch := "[" + fmt.Sprintf(call, 1) + "," + fmt.Sprintf(call, 2) + "]"
	for _, lead := range []string{"", " ", "\r\n\t "} {
		if status, body := postBody(t, url, lead+batch); status != http.StatusBadRequest || body != msgBatch {
			t.Errorf("batch after %q: %d %q", lead, status, body)
		}
	}
	if status, body := postBody(t, url, " \n"+initialize); status != http.StatusOK {
		t.Errorf("single call: %d %q", status, body)
	}
}

// A folder the mail server refuses to create is reported in plain words, without the server's
// own text and timings.
func TestFolderRefused(t *testing.T) {
	no := &imap.Error{Type: imap.StatusResponseTypeNo, Code: "CANNOT", Text: "Mailbox name too long (0.001 + 0.000 secs)"}
	err := folderRefused("Bills", fmt.Errorf("create: %w", no))
	var ue userError
	if !errors.As(err, &ue) || strings.Contains(err.Error(), "secs") || !strings.Contains(err.Error(), "Bills") {
		t.Errorf("refusal: %v", err)
	}
	other := errors.New("connection reset")
	if folderRefused("Bills", other) != other || folderRefused("Bills", nil) != nil {
		t.Error("an error that is not a refusal changed")
	}
}
