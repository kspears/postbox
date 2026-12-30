package mailmcp

import (
	"regexp"
	"strings"
	"time"
)

// summaryLast is the summary's last line (spec, "The summary message").
const summaryLast = "To undo, move a message back to the Inbox, or ask Claude to put it back."

// covered returns the entries a new summary covers: every one after the last summary that was
// filed, the summaries themselves left out.
func covered(entries []entry) []entry {
	start := 0
	for i, e := range entries {
		if e.Action == actSummaryFiled && e.State == stateDone {
			start = i + 1
		}
	}
	var out []entry
	for _, e := range entries[start:] {
		if e.Action != actSummaryFiled {
			out = append(out, e)
		}
	}
	return out
}

// buildSummary writes the summary's body from Claude's note and the entries it covers. trash and
// junk are the mailbox's Trash and Junk folders, which decide a move's heading.
func buildSummary(note string, entries []entry, trash, junk string) string {
	headings := []string{
		"Moved to Trash", "Moved to Junk", "Filed", "Could not move", "Unsubscribed",
		"Could not unsubscribe", "Drafts saved", "Folders created", "Instructions changed",
		"Instructions suggested",
		"You moved these back", "Put back",
	}
	lines := map[string][]string{}
	add := func(heading string, parts ...string) {
		for i, p := range parts {
			parts[i] = oneLine(p)
		}
		lines[heading] = append(lines[heading], strings.Join(parts, " | "))
	}
	for _, e := range entries {
		switch e.Action {
		case actMoved:
			switch {
			case e.State == statePending:
				add("Could not move", e.Sender, e.Subject, "not finished; may be in "+e.ToFolder)
			case e.State == stateFailed:
				add("Could not move", e.Sender, e.Subject, e.Reason)
			case e.ToFolder == trash:
				add("Moved to Trash", e.Sender, e.Subject, e.Reason)
			case e.ToFolder == junk:
				add("Moved to Junk", e.Sender, e.Subject, e.Reason)
			default:
				add("Filed", e.ToFolder, e.Sender, e.Subject, e.Reason)
			}
		case actUnsubscribed:
			if e.State == statePending {
				add("Could not unsubscribe", e.Sender, "not finished; the request may have been sent")
			} else {
				add("Unsubscribed", e.Sender)
			}
		case actCouldNotUnsubscribe:
			add("Could not unsubscribe", e.Sender, e.Reason)
		// A pending draft, folder or instructions change may have been made before the server
		// stopped, so it is listed, marked as such, rather than left out.
		case actDraftSaved:
			if e.State != stateFailed {
				add("Drafts saved", e.Subject+unconfirmed(e))
			}
		case actFolderCreated:
			if e.State != stateFailed {
				add("Folders created", e.ToFolder+unconfirmed(e), e.Reason)
			}
		case actInstructionsChanged:
			if e.State != stateFailed {
				// The whole text, each line indented so none can pass for a heading of the
				// summary's own: the owner reads exactly what changed, and puts it in force by
				// flagging it.
				lines["Instructions changed"] = append(lines["Instructions changed"],
					oneLine(e.Time+unconfirmed(e))+" (replaces any unflagged instructions before it; in force once you flag it)\n"+indent(e.Text))
			}
		case actInstructionsSuggested:
			if e.State != stateFailed {
				lines["Instructions suggested"] = append(lines["Instructions suggested"],
					oneLine(e.Time+unconfirmed(e))+" (used only once someone accepts it; read it in Postbox, under Settings, Daily triage)\n")
			}
		case actMovedBack:
			add("You moved these back", e.Sender, e.Subject)
		case actPutBack:
			if e.State == stateDone {
				add("Put back", e.Sender, e.Subject, e.ToFolder)
			}
		}
	}
	var b strings.Builder
	b.WriteString("Claude's note:\n" + indent(strings.TrimSpace(note)) + "\n") // indented like instructions, so it cannot fake a heading
	for _, h := range headings {
		if len(lines[h]) == 0 {
			continue
		}
		b.WriteString("\n" + h + "\n")
		for _, l := range lines[h] {
			b.WriteString("- " + l + "\n")
		}
	}
	b.WriteString("\n" + summaryLast + "\n")
	return b.String()
}

// unconfirmed marks an entry whose final line was never written.
func unconfirmed(e entry) string {
	if e.State == statePending {
		return " (not confirmed)"
	}
	return ""
}

// oneLine keeps a value from a message (a subject, a sender) on its line, so it cannot pose as
// a heading or an entry of its own.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ' ' || r == ' ' || r == '\t' || r == '\v' || r == '\f' || r == '\u0085'
	}), " ")
}

// lineBreak is anything a mail app may start a new line at.
var lineBreak = regexp.MustCompile(`\r\n|[\n\r\v\f\x{85}\x{2028}\x{2029}]`)

// indent puts four spaces before each line of s.
func indent(s string) string {
	return "    " + strings.Join(lineBreak.Split(s, -1), "\n    ")
}

// summaryTime is when a summary is old enough to leave the server's folder for Trash, and a log
// message old enough to go too (spec, "The summary message").
const (
	summaryKeep = 30 * 24 * time.Hour
	logKeep     = 180 * 24 * time.Hour
)
