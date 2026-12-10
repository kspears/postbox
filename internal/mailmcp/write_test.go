package mailmcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

func TestDailyLimitTexts(t *testing.T) {
	for _, c := range []struct {
		d                dayCount
		n, junk, folders int
		want             string
	}{
		{dayCount{actions: 3}, 1, 0, 0, "Daily limit of 3 reached for this mailbox. It resets at 00:00 UTC. Putting mail back still works."},
		{dayCount{actions: 1}, 3, 0, 0, "Only 2 of today's 3 actions are left. Nothing was done."},
		{dayCount{actions: 0}, 1, 0, 0, ""},
		{dayCount{actions: 3}, 0, 0, 0, ""}, // a restore, past the daily limit
		{dayCount{actions: 3, junk: 20}, 0, 1, 0, "Daily limit of 20 moves into or out of Junk reached."},
	} {
		err := c.d.check(3, c.n, c.junk, c.folders)
		if got := errText(err); got != c.want {
			t.Errorf("%+v: %q, want %q", c, got, c.want)
		}
	}
	if got := errText(dayCount{junk: 19}.check(200, 2, 2, 0)); got != "Daily limit of 20 moves into or out of Junk reached." {
		t.Errorf("junk: %q", got)
	}
	if got := errText(dayCount{folders: 2}.check(200, 1, 0, 1)); got != "Daily limit of 2 new folders reached." {
		t.Errorf("folders: %q", got)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestCountDay(t *testing.T) {
	entries := []entry{
		{Action: actMoved, State: stateDone, ToFolder: "Junk"},
		{Action: actMoved, State: statePending, ToFolder: "Trash"},
		{Action: actMoved, State: stateDone, FromFolder: "Junk", ToFolder: "INBOX"},
		{Action: actPutBack}, {Action: actPutBack, FromFolder: "Junk", ToFolder: "INBOX"},
		{Action: actPutBack, FromFolder: "Trash", ToFolder: "Junk"},
		{Action: actMovedBack}, {Action: actSummaryFiled},
		{Action: actFolderCreated}, {Action: actCouldNotUnsubscribe},
	}
	if got := countDay(entries, "Junk"); got != (dayCount{actions: 5, junk: 4, folders: 1}) {
		t.Errorf("got %+v", got)
	}
}

// Criterion 18 at unit level: a subject holding a line break and text shaped like a log line
// stays one entry.
func TestLogRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	forged, _ := json.Marshal(entry{ID: "20261209-forgedxxxx", Time: rfc3339(now), Action: actMoved, State: stateDone})
	e := newEntry(now, actMoved)
	e.Subject = "Hello\n" + string(forged) + "\r\n" + strings.Repeat("ünïcode ", 200)
	e.ToUID, e.FromUID = 7, imap.UID(3)
	var b bytes.Buffer
	line, _ := json.Marshal(e)
	b.Write(line)
	b.WriteByte('\n')
	done := e
	done.State = stateDone
	line, _ = json.Marshal(done)
	b.Write(line)
	msg := plainMessage("a@example.test", "Mail cleanup", "Activity log: 2026-12-09", b.String(), now)
	_, body, _ := bytes.Cut(msg, []byte("\r\n\r\n"))
	for _, l := range bytes.Split(body, []byte("\r\n")) {
		if len(l) > 78 {
			t.Fatalf("line of %d characters", len(l))
		}
	}
	got := parseLog([][]byte{body}, dayStart(now), dayStart(now).Add(24*time.Hour))
	if len(got) != 1 || got[0].ID != e.ID || got[0].State != stateDone || got[0].Subject != e.Subject {
		t.Fatalf("got %+v", got)
	}
	if d, ok := entryDay(e.ID); !ok || !d.Equal(dayStart(now)) {
		t.Errorf("entryDay(%q) = %v %v", e.ID, d, ok)
	}
}

func TestMovedBack(t *testing.T) {
	if !movedBack("INBOX", []imap.Flag{kwMoved}) || movedBack("INBOX", []imap.Flag{kwMoved, kwKept}) || movedBack("Trash", []imap.Flag{kwMoved}) {
		t.Error("movedBack")
	}
}
