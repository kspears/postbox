package main

import (
	"strings"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/mailmcp"
)

func TestReport(t *testing.T) {
	day := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	keep, trash := mailmcp.Choice{Action: mailmcp.Keep}, mailmcp.Choice{Action: mailmcp.Trash}
	yes := func(c mailmcp.Choice) mailmcp.Verdict { return mailmcp.Verdict{Judged: true, Choice: c} }
	var b strings.Builder
	report(&b, &mailmcp.Comparison{
		Since: day, Until: day.AddDate(0, 0, 9), InstructionsChanged: day.AddDate(0, 0, 5),
		Messages: []mailmcp.Compared{
			{Subject: "same, before", Received: day, Then: trash, Now: yes(trash)},
			{Subject: "same, after", Received: day.AddDate(0, 0, 6), Then: keep, Now: yes(keep)},
			{Subject: "lost\x1b[2J", Received: day.AddDate(0, 0, 6), Then: keep, Now: yes(trash)},
			{Subject: "no answer", Received: day.AddDate(0, 0, 6), Then: keep, Now: mailmcp.Verdict{Choice: keep, Reason: "none"}},
		},
	})
	got := b.String()
	for _, want := range []string{
		"Same choice: 2 of 4 (50%)", "since the instructions last changed: 1 of 3 (33%)",
		"Would trash or junk what was kept or filed: 1\n", "Would leave it in the Inbox: 1 (1 with no answer from Claude)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") || strings.Contains(got, "same, ") {
		t.Errorf("an escape sequence, or a message with the same choice, is listed:\n%s", got)
	}
}

func TestRunRefuses(t *testing.T) {
	env := map[string]string{"POSTBOX_IMAP_ADDR": "mail.example.test:993", "POSTBOX_APP_PASSWORD": "hunter2", "POSTBOX_ANTHROPIC_API_KEY": "k"}
	get := func(k string) string { return env[k] }
	for _, args := range [][]string{nil, {"replay"}, {"replay", "-days", "0", "a@example.test"}, {"clean", "a@example.test"}} {
		if err := run(t.Context(), args, get, nil); err != errUsage {
			t.Errorf("%v: %v, want the usage", args, err)
		}
	}
	if err := run(t.Context(), []string{"replay", "a@example.test"}, get, nil); err == nil || !strings.Contains(err.Error(), "POSTBOX_APP_PASSWORD") {
		t.Errorf("an account password was not refused: %v", err)
	}
}
