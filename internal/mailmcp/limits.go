package mailmcp

import (
	"fmt"
	"time"
)

// The per-mailbox daily limits that are not settings (spec, "The daily limit").
const (
	maxJunkMoves  = 20
	maxNewFolders = 2
)

// counted are the actions the daily limit counts. restore, file_summary and a message found
// moved back are not counted.
var counted = map[string]bool{
	actMoved: true, actUnsubscribed: true, actCouldNotUnsubscribe: true, actDraftSaved: true,
	actFolderCreated: true, actInstructionsChanged: true,
}

// dayCount is one UTC day's counted entries.
type dayCount struct{ actions, junk, folders int }

// countDay counts entries, which readLog has limited to one UTC day. A move counts once
// whatever its state, a pending one included. junk is the Junk folder's name. A message put
// back into or out of Junk counts toward the Junk limit only: it trains the filter as a move
// does.
func countDay(entries []entry, junk string) dayCount {
	var d dayCount
	for _, e := range entries {
		crossesJunk := junk != "" && (e.ToFolder == junk || e.FromFolder == junk)
		if e.Action == actPutBack && crossesJunk {
			d.junk++
		}
		if !counted[e.Action] {
			continue
		}
		d.actions++
		if e.Action == actMoved && crossesJunk {
			d.junk++
		}
		if e.Action == actFolderCreated {
			d.folders++
		}
	}
	return d
}

// check refuses a call that would take n actions, junk moves into or out of Junk and folders
// new folders, past a limit. Nothing is done when it refuses. A call taking no actions, a
// restore, is held only to the Junk limit. Moves into
// Junk train the spam filter every mailbox shares as spam, and out of it as ham; out of Junk
// to Trash trains nothing but counts too, since cleanups work in the Inbox.
func (d dayCount) check(limit, n, junk, folders int) error {
	switch {
	case n > 0 && d.actions >= limit:
		return userError(fmt.Sprintf("Daily limit of %d reached for this mailbox. It resets at 00:00 UTC. Putting mail back still works.", limit))
	case n > 0 && d.actions+n > limit:
		return userError(fmt.Sprintf("Only %d of today's %d actions are left. Nothing was done.", limit-d.actions, limit))
	case junk > 0 && d.junk+junk > maxJunkMoves:
		return userError(fmt.Sprintf("Daily limit of %d moves into or out of Junk reached.", maxJunkMoves))
	case folders > 0 && d.folders+folders > maxNewFolders:
		return userError(fmt.Sprintf("Daily limit of %d new folders reached.", maxNewFolders))
	}
	return nil
}

// dayStart is the start of t's UTC day.
func dayStart(t time.Time) time.Time {
	return t.UTC().Truncate(24 * time.Hour)
}
