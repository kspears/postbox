//go:build stacktest

package mcpstack

import (
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// Messages whose structure the IMAP library could not parse made every tool that reads the folder
// fail. With them in the Inbox, each tool works, on them and on the mail beside them.
func TestUnusualStructures(t *testing.T) {
	const from = "From: Odd <odd@example.org>\r\nTo: " + draftBox + "\r\nMIME-Version: 1.0\r\n"
	const text = "Content-Type: text/plain\r\n\r\nThe quillfeather text.\r\n"
	raws := map[string]string{
		"International message": from + "Subject: International message\r\nMessage-ID: <odd-1@example.org>\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
			"--b\r\n" + text + "--b\r\nContent-Type: message/global\r\n\r\nSubject: inside\r\n\r\nInside\r\n--b--\r\n",
		"Unnamed parameter": from + "Subject: Unnamed parameter\r\nMessage-ID: <odd-2@example.org>\r\nContent-Type: multipart/mixed; boundary=b; =x\r\n\r\n" +
			"--b\r\n" + strings.Replace(text, "plain", "plain; =x", 1) + "--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; =x; filename=a.pdf\r\n\r\nx\r\n--b--\r\n",
	}
	pool, acct := owner(t, draftBox)
	if err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		for _, raw := range raws {
			cmd := c.Client.Append("INBOX", int64(len(raw)), nil)
			if _, err := cmd.Write([]byte(raw)); err != nil {
				return err
			}
			if err := cmd.Close(); err != nil {
				return err
			}
			if _, err := cmd.Wait(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cs := connect(t, draftBox, env(t, "MCP_DRAFT_PW"), "198.51.100.36")
	listed := map[string]conv{}
	convs, _ := inbox(t, cs, "")
	for _, c := range convs {
		listed[c.Subject] = c
	}
	if _, ok := listed["Lunch plans"]; !ok {
		t.Errorf("the ordinary message is not listed: %+v", convs)
	}
	var found struct {
		Messages []conv `json:"messages"`
	}
	call(t, cs, "search", map[string]any{"query": "quillfeather"}, &found)
	if len(found.Messages) != len(raws) {
		t.Errorf("search: %+v", found.Messages)
	}
	for subject, file := range map[string]string{"International message": "message/global", "Unnamed parameter": "application/pdf"} {
		c, ok := listed[subject]
		if !ok {
			t.Errorf("%s is not listed: %+v", subject, convs)
			continue
		}
		uid := imap.UID(c.UIDs[0])
		var read struct {
			Messages []struct {
				Body        string `json:"body"`
				Attachments []struct {
					Type string `json:"type"`
				} `json:"attachments"`
			} `json:"messages"`
		}
		call(t, cs, "read_conversation", map[string]any{"folder": "INBOX", "id": c.ID}, &read)
		if len(read.Messages) != 1 || !strings.Contains(read.Messages[0].Body, "quillfeather") ||
			len(read.Messages[0].Attachments) != 1 || read.Messages[0].Attachments[0].Type != file {
			t.Errorf("%s: %+v", subject, read.Messages)
		}
		var draft struct {
			UID imap.UID `json:"uid"`
		}
		call(t, cs, "save_draft", map[string]any{"reply_to": map[string]any{"folder": "INBOX", "uid": uid}, "body": "Seen."}, &draft)
		if got := string(raw(t, draftBox, "Drafts", draft.UID)); !strings.Contains(got, "quillfeather") {
			t.Errorf("%s: the reply does not quote it: %q", subject, got)
		}
		var flags struct {
			Changed int `json:"changed"`
		}
		call(t, cs, "set_flags", map[string]any{"folder": "INBOX", "uids": []imap.UID{uid}, "flagged": true}, &flags)
		if flags.Changed != 1 {
			t.Errorf("%s: set_flags changed %d", subject, flags.Changed)
		}
		var unsub struct {
			Result string `json:"result"`
		}
		call(t, cs, "unsubscribe", map[string]any{"folder": "INBOX", "uid": uid}, &unsub)
		if unsub.Result != "could_not" {
			t.Errorf("%s: unsubscribe %q", subject, unsub.Result)
		}
		res := move(t, cs, []imap.UID{uid}, "trash", "Not needed")
		if len(res) != 1 || res[0].Result != "moved" {
			t.Errorf("%s: move %+v", subject, res)
			continue
		}
		var back struct {
			Results []struct {
				Result string `json:"result"`
			} `json:"results"`
		}
		call(t, cs, "restore", map[string]any{"entries": []string{res[0].ID}}, &back)
		if len(back.Results) != 1 || back.Results[0].Result != "put_back" {
			t.Errorf("%s: restore %+v", subject, back)
		}
		uid, _ = find(t, draftBox, "INBOX", subject)
		if res := move(t, cs, []imap.UID{uid}, "trash", "Not needed"); len(res) != 1 || res[0].Result != "kept" {
			t.Errorf("%s: move after restore %+v", subject, res)
		}
	}
	var summary summaryResult
	if call(t, cs, "file_summary", map[string]any{"note": "Odd mail."}, &summary); !summary.Filed {
		t.Errorf("file_summary: %+v", summary)
	}
}
