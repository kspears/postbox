//go:build stacktest

// Package mcpstack drives postbox-mcp in the test stack (deploy/ci/test.sh) for the spec's
// acceptance criteria. It runs in the stack's go container; app passwords arrive in the
// environment and are never printed.
package mcpstack

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func env(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set; deploy/ci/test.sh sets it", name)
	}
	return v
}

func base(t *testing.T) string { return env(t, "MCP_URL") }

const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stack","version":"1"}}}`

// post sends initialize from caller and returns the status and body.
func post(t *testing.T, path, auth, caller string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base(t)+path, strings.NewReader(initialize))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Test-Client-IP", caller)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

type callerRT struct{ password, caller string }

func (c callerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+c.password)
	r.Header.Set("X-Test-Client-IP", c.caller)
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens an MCP client session for mailbox with password, from caller.
func connect(t *testing.T, mailbox, password, caller string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "stack", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   base(t) + "/mcp/" + mailbox,
		HTTPClient: &http.Client{Transport: callerRT{password, caller}},
	}, nil)
	if err != nil {
		t.Fatalf("connect %s: %v", mailbox, err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its JSON text into out.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("%s: tool error %q", name, text)
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		t.Fatalf("%s: %v in %s", name, err, text)
	}
}

// Criteria 1 and 4: refusals made before the mail server is asked. test.sh checks dovecot
// logged no login for mcpform.
func TestRefusedBeforeSignIn(t *testing.T) {
	const caller = "198.51.100.1"
	if s, b := post(t, "/mcp/mcpform@example.test", "Bearer "+env(t, "SEED_PASSWORD"), caller); s != 401 ||
		b != "Sign-in refused. Use an app password, not your account password." {
		t.Errorf("account password: %d %q", s, b)
	}
	if s, b := post(t, "/mcp", "Bearer "+env(t, "MCP_FORM_PW"), caller); s != 404 ||
		b != "No mailbox in the address. Use /mcp/ followed by your email address." {
		t.Errorf("no mailbox: %d %q", s, b)
	}
	if s, b := post(t, "/mcp/mcpform@example.test", "", caller); s != 401 ||
		b != "Sign-in refused. Send the app password as a bearer token." {
		t.Errorf("no header: %d %q", s, b)
	}
}

// Criterion 4: %40 signs in as @ does.
func TestPercentEncodedAt(t *testing.T) {
	if s, b := post(t, "/mcp/mcpshared%40example.test", "Bearer "+env(t, "MCP_SHARED_PW1"), "198.51.100.2"); s != 200 {
		t.Errorf("%%40: %d %q", s, b)
	}
}

// Criterion 2.
func TestWrongAppPassword(t *testing.T) {
	if s, b := post(t, "/mcp/mcpwrong@example.test", "Bearer aaaa-bbbb-cccc-dddd", "198.51.100.3"); s != 401 ||
		b != "Sign-in refused. Check the address and app password in the connector's settings." {
		t.Errorf("wrong app password: %d %q", s, b)
	}
}

// Criterion 3. test.sh checks dovecot saw five refused logins for mcpthrottle, not six.
func TestThrottle(t *testing.T) {
	good := "Bearer " + env(t, "MCP_THROTTLE_PW")
	if s, _ := post(t, "/mcp/mcpthrottle@example.test", good, "198.51.100.4"); s != 200 {
		t.Fatalf("good password before the failures: %d", s)
	}
	for i := range 5 {
		wrong := "Bearer aaaa-bbbb-cccc-" + strings.Repeat(string(rune('a'+i)), 4)
		if s, _ := post(t, "/mcp/mcpthrottle@example.test", wrong, "198.51.100.5"); s != 401 {
			t.Fatalf("failure %d: %d", i+1, s)
		}
	}
	if s, b := post(t, "/mcp/mcpthrottle@example.test", "Bearer zzzz-zzzz-zzzz-zzzz", "198.51.100.5"); s != 429 ||
		b != "Too many attempts. Try again in 15 minutes." {
		t.Errorf("sixth: %d %q", s, b)
	}
	if s, _ := post(t, "/mcp/mcpthrottle@example.test", good, "198.51.100.4"); s != 200 {
		t.Errorf("good password after the failures: %d", s)
	}
}

// Criterion 5: two app passwords at once, and a refused sign-in between, all keep working.
func TestTwoPasswordsAtOnce(t *testing.T) {
	one := connect(t, "mcpshared@example.test", env(t, "MCP_SHARED_PW1"), "198.51.100.6")
	two := connect(t, "mcpshared@example.test", env(t, "MCP_SHARED_PW2"), "198.51.100.7")
	var wg sync.WaitGroup
	for _, cs := range []*mcp.ClientSession{one, two, one, two} {
		wg.Go(func() {
			var out map[string]any
			call(t, cs, "list_folders", nil, &out)
		})
	}
	wg.Wait()
	if s, _ := post(t, "/mcp/mcpshared@example.test", "Bearer aaaa-bbbb-cccc-eeee", "198.51.100.8"); s != 401 {
		t.Errorf("wrong password: %d", s)
	}
	for _, cs := range []*mcp.ClientSession{one, two} {
		var out map[string]any
		call(t, cs, "list_folders", nil, &out)
	}
}

// Criterion 6. test.sh made a Claude folder in mcpfolders, which must not be listed.
func TestListFolders(t *testing.T) {
	cs := connect(t, "mcpfolders@example.test", env(t, "MCP_FOLDERS_PW"), "198.51.100.9")
	var out struct {
		Folders []folder `json:"folders"`
	}
	call(t, cs, "list_folders", nil, &out)
	roles := map[string]string{}
	for _, f := range out.Folders {
		roles[f.Name] = f.Role
		if f.Name == "Claude" {
			t.Error("the server's folder is listed")
		}
	}
	want := map[string]string{"INBOX": "inbox", "Drafts": "drafts", "Sent": "sent", "Junk": "junk", "Trash": "trash", "Archive": "archive"}
	for name, role := range want {
		if roles[name] != role {
			t.Errorf("%s: role %q, want %q (got %v)", name, roles[name], role, roles)
		}
	}
	i := slices.IndexFunc(out.Folders, func(f folder) bool { return f.Name == "INBOX" })
	if i < 0 || out.Folders[i].Total != 2 || out.Folders[i].Unread != 1 {
		t.Errorf("Inbox counts: %+v, want 2 total, 1 unread", out.Folders)
	}
}

type folder struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Unread uint32 `json:"unread"`
	Total  uint32 `json:"total"`
}
