//go:build stacktest

package mcpstack

import (
	"bytes"
	"mime"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// Characters a person cannot see reach no result from any field of a message, and what a result
// gives still works when it is passed back: ids, uids, log entries, and folder names, which are the
// owner's and are given exactly.
func TestInvisibleCharacters(t *testing.T) {
	const hidden = "\U000e0049\U000e0067\U000e006e\U000e006f\U000e0072\U000e0065\u200b\u2063\ufe01"
	const folderName = "Fam\u200bily 👩‍💻"
	pool, acct := owner(t, draftBox)
	word := func(s string) string { return mime.BEncoding.Encode("utf-8", s) }
	msg := strings.ReplaceAll("From: "+word("Ali"+hidden+"ce")+" <alice@example.org>\r\nTo: "+word(hidden+"Me")+" <"+draftBox+">\r\n"+
		"Subject: "+word("Garden "+hidden+"party ❤️")+"\r\nMessage-ID: <mcpinvisible-1@example.org>\r\nDate: Mon, 7 Dec 2026 09:00:00 +0000\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n<p>Bring"+hidden+" cake.</p><p>Card 4111\u200b1111\u200b1111\u200b1111</p>\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename*=utf-8''ma~p.pdf\r\n\r\nx\r\n--b--\r\n", "~", "%E2%80%8B")
	if err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		if _, err := c.CreateFolder("", folderName); err != nil {
			return err
		}
		_, _, err := c.AppendMessage("INBOX", []byte(msg), nil, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, draftBox, env(t, "MCP_DRAFT_PW"), "198.51.100.30")
	// clean calls a tool and fails if its answer, but for the folder's name, has such a character.
	clean := func(tool string, args map[string]any, want ...string) {
		t.Helper()
		text, isErr := callText(t, cs, tool, args)
		text = strings.ReplaceAll(text, folderName, "")
		if isErr || compose.DropInvisible(text) != text {
			t.Errorf("%s: error %v, %+q", tool, isErr, text)
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s does not read %q: %+q", tool, w, text)
			}
		}
	}

	convs, _ := inbox(t, cs, "")
	i := slices.IndexFunc(convs, func(c conv) bool { return c.Subject == "Garden party ❤️" })
	if i < 0 {
		t.Fatalf("not listed: %+v", convs)
	}
	uid := imap.UID(convs[i].ID)
	clean("list_conversations", map[string]any{"folder": "INBOX"}, `"Alice"`, "Bring cake. Card [card ••1111]")
	clean("read_conversation", map[string]any{"folder": "INBOX", "id": uid}, `"Alice"`, `"Me"`, `"map.pdf"`, "Bring cake.", "[card ••1111]")
	clean("read_conversation", map[string]any{"folder": "INBOX", "uid": uid}, "Bring cake.")
	clean("search", map[string]any{"query": "cake"}, "Garden party ❤️")

	var draft struct {
		UID imap.UID `json:"uid"`
	}
	call(t, cs, "save_draft", map[string]any{"reply_to": map[string]any{"folder": "INBOX", "uid": uid}, "body": "Yes."}, &draft)
	if m, err := mail.ReadMessage(bytes.NewReader(raw(t, draftBox, "Drafts", draft.UID))); err != nil {
		t.Error(err)
	} else if to, _ := m.Header.AddressList("To"); len(to) != 1 || to[0].Address != "alice@example.org" {
		t.Errorf("the reply goes to %v", to)
	}
	clean("read_conversation", map[string]any{"folder": "Drafts", "uid": draft.UID}, "Bring cake.")

	// The folder is found by the name list_folders gives.
	var folders struct {
		Folders []folder `json:"folders"`
	}
	call(t, cs, "list_folders", nil, &folders)
	if !slices.ContainsFunc(folders.Folders, func(f folder) bool { return f.Name == folderName }) {
		t.Fatalf("list_folders: %+v", folders.Folders)
	}
	res := move(t, cs, []imap.UID{uid}, folderName, "Family mail")
	if len(res) != 1 || res[0].Result != "moved" {
		t.Fatalf("move: %+v", res)
	}
	clean("list_conversations", map[string]any{"folder": folderName}, "Garden party ❤️")
	clean("activity", nil, "Garden party ❤️", "Alice <alice@example.org>")
	clean("restore", map[string]any{"entries": []string{res[0].ID}}, "put_back")
	if back, _ := inbox(t, cs, ""); !slices.ContainsFunc(back, func(c conv) bool { return c.Subject == "Garden party ❤️" }) {
		t.Errorf("not back in the Inbox: %+v", back)
	}
}
