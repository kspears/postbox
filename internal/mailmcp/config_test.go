package mailmcp

import "testing"

func TestFromEnv(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	if _, err := FromEnv(env(nil)); err == nil || err.Error() != "POSTBOX_IMAP_ADDR is required (host:port)" {
		t.Errorf("missing IMAP: %v", err)
	}
	c, err := FromEnv(env(map[string]string{"POSTBOX_IMAP_ADDR": "dovecot:993"}))
	if err != nil || c.Listen != ":8080" || c.DailyLimit != 200 || c.Folder != "Claude" {
		t.Errorf("defaults: %+v %v", c, err)
	}
	for _, bad := range []map[string]string{
		{"POSTBOX_MCP_DAILY_LIMIT": "0"},
		{"POSTBOX_MCP_DAILY_LIMIT": "x"},
		{"POSTBOX_MCP_FOLDER": "a/b"},
		{"POSTBOX_MCP_FOLDER": "a.b"},
		{"POSTBOX_MCP_FOLDER": "inbox"},
		{"POSTBOX_MCP_FOLDER": "Trash"},
		{"POSTBOX_MCP_FOLDER": " x"},
		{"POSTBOX_CLIENT_IP_HEADER": "X-Forwarded-For"},
		{"POSTBOX_TRUSTED_PROXY": "10.0.0.0/8"},
		{"POSTBOX_MCP_OWN_NAME": "https://mail.example.test"},
		{"POSTBOX_ACCOUNT_API_URL": "http://admin:8081", "POSTBOX_TRIAGE_API_KEY": "k"},
		{"POSTBOX_ACCOUNT_API_URL": "http://admin:8081", "POSTBOX_ANTHROPIC_API_KEY": "k"},
		{"POSTBOX_ACCOUNT_API_URL": "admin:8081", "POSTBOX_ANTHROPIC_API_KEY": "k", "POSTBOX_TRIAGE_API_KEY": "k"},
		{"POSTBOX_ACCOUNT_API_URL": "http://admin:8081", "POSTBOX_ANTHROPIC_API_KEY": "k", "POSTBOX_TRIAGE_API_KEY": "k", "POSTBOX_TRIAGE_TIME": "6am"},
	} {
		bad["POSTBOX_IMAP_ADDR"] = "dovecot:993"
		if _, err := FromEnv(env(bad)); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}
