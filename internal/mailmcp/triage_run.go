package mailmcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// Triage marks what it left in the Inbox, so that each message is judged once. One judged unread
// is judged once more when it has been read, because an instruction can turn on that.
const (
	kwTriaged       imap.Flag = "$TriageLeft"
	kwTriagedUnread imap.Flag = "$TriageLeftUnread"
)

const (
	// maxTriage is how many messages one run judges, oldest first; the rest wait for the next.
	maxTriage = 200
	// triageBefore is how far before triage was switched on its first run reaches.
	triageBefore = 24 * time.Hour
	noReason     = "no reason given"
	// triageBatch is how many messages move between two looks at whether to stop. A batch cut off
	// by the process's end leaves its log lines unfinished.
	triageBatch = 10
	// judgeTimeout is how much of a run judging may take. What was judged by then is carried out.
	judgeTimeout = 15 * time.Minute
	// giveUpAfter is how old a message is when the judge's failure to answer usably for it stops
	// being tried again. It is then marked as left.
	giveUpAfter = 3 * 24 * time.Hour
)

// The problems a run reports (mailstack's store.TriageProblems).
const (
	ProblemNoInstructions = "no_instructions"
	ProblemRefused        = "sign_in_refused"
	ProblemMail           = "mail_unavailable"
	ProblemClaude         = "claude_unavailable"
	ProblemLimit          = "daily_limit"
	ProblemPasswords      = "password_limit"
	ProblemFull           = "mailbox_full"
	ProblemInternal       = "internal"
)

// errNoAnswer is a run in which Claude could not be reached for any message.
var errNoAnswer = errors.New("Claude could not be asked about any message")

// TriageResult is how a run went.
type TriageResult struct {
	Moved, Kept, Unsubscribed int
	// Unjudged counts messages Claude gave no usable answer for. The next run tries them again.
	Unjudged int
	Problem  string
}

// Triage makes one daily run: it judges the Inbox's new mail that arrived since a day before
// since, does what the judge chose, and files the summary (docs/specs/mailbox-cleanup.md,
// "Triage"). Everything that changes mail goes through the tools' own code, so their limits, log
// and undo hold. The error says why the run stopped early; the result covers what was done.
func (h *Handler) Triage(ctx context.Context, mailbox, password string, since time.Time, judge Judge) (TriageResult, error) {
	s := &session{mailbox: mailbox, password: password}
	var out TriageResult
	err := h.triage(ctx, s, since, judge, &out)
	if err != nil {
		out.Problem = problem(err)
	}
	return out, err
}

func problem(err error) string {
	var status *imap.Error
	switch {
	case errors.Is(err, errNoAnswer):
		return ProblemClaude
	case errors.Is(err, pbmail.ErrRefused):
		return ProblemRefused
	case errors.As(err, &status) && status.Code == imap.ResponseCodeOverQuota:
		return ProblemFull
	case errors.Is(err, pbmail.ErrUnreachable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ProblemMail
	}
	return ProblemInternal
}

// decision is what a run will do with one message.
type decision struct {
	uid imap.UID
	msg TriageMessage
	Verdict
}

func (h *Handler) triage(ctx context.Context, s *session, since time.Time, judge Judge, out *TriageResult) error {
	st, err := h.readInstructions(ctx, s)
	if err != nil {
		return err
	}
	if st.inForce.text == "" {
		out.Problem = ProblemNoInstructions
		return nil
	}
	var folders []pbmail.Folder
	var today dayCount
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		h.prepare(c, s)
		var err error
		if folders, _, err = c.FolderTree(); err != nil {
			return err
		}
		now := h.now()
		entries, err := h.readLog(c, dayStart(now), dayStart(now).AddDate(0, 0, 1))
		today = countDay(entries, roleFolder(folders, pbmail.RoleJunk))
		return err
	})
	if err != nil {
		return err
	}
	offered := h.fileable(folders)

	// First, so that what the owner took back counts as a correction in this run already.
	if err := h.noteMovedBack(ctx, s); err != nil {
		return err
	}
	items, answered, err := h.newMail(ctx, s, since.Add(-triageBefore))
	if err != nil {
		return err
	}
	// Mail answered from an app that does not flag it would otherwise be read again every day.
	if err := h.markLeft(ctx, s, answered); err != nil {
		return err
	}
	entries, err := h.logFrom(ctx, s, h.now().AddDate(0, 0, -precedentDays))
	if err != nil {
		return err
	}
	past := newHistory(entries, folders)
	unsubscribed := map[string]bool{}
	for _, e := range entries {
		if e.Action == actUnsubscribed {
			unsubscribed[address(e.Sender)] = true
		}
	}

	var decisions []decision
	if len(items) > 0 {
		known, err := h.writtenTo(ctx, s)
		if err != nil {
			return err
		}
		req := TriageRequest{Instructions: st.inForce.text, Folders: offered}
		for _, it := range items {
			it.msg.WrittenTo, it.msg.Earlier = known[address(it.msg.Sender)], past.before(it.msg.Sender, h.now().Add(time.Second))
			decisions = append(decisions, decision{uid: it.uid, msg: it.msg})
			req.Messages = append(req.Messages, it.msg)
		}
		limited, cancel := context.WithTimeout(ctx, judgeTimeout)
		verdicts := judge(limited, req)
		cancel()
		if len(verdicts) != len(decisions) {
			return errors.New("the judge did not answer every message")
		}
		for i := range decisions {
			decisions[i].Verdict = settleVerdict(verdicts[i], decisions[i].msg, offered)
		}
		// Before the old mail and the summary, so that the run can be made again as a whole.
		if outage(decisions) {
			out.Unjudged = len(decisions)
			return errNoAnswer
		}
		judged := decisions[:0]
		for _, d := range decisions {
			if !d.Judged && !(d.Unusable && h.now().Sub(d.msg.Received) > giveUpAfter) {
				out.Unjudged++
				continue
			}
			// A sender may go on mailing for some days after an unsubscribe.
			if a := address(d.msg.Sender); d.Unsubscribe {
				d.Unsubscribe, unsubscribed[a] = !unsubscribed[a], true
			}
			judged = append(judged, d)
		}
		decisions = judged
		if out.Unjudged > 0 {
			out.Problem = ProblemClaude
		}
	}

	rules, unread := expiries(st.inForce.text, offered)
	left, err := h.carryOut(ctx, s, decisions, today, out)
	if err == nil {
		err = h.expire(ctx, s, rules, out)
	}
	// What was done is summed up even when the run stopped part way.
	if _, serr := h.fileSummary(ctx, s, summaryArgs{Note: triageNote(*out, left, unread)}); err == nil {
		err = serr
	}
	return err
}

// outage reports whether Claude could not be asked about any of a run's messages.
func outage(decisions []decision) bool {
	return !slices.ContainsFunc(decisions, func(d decision) bool { return !d.Unreachable })
}

type newItem struct {
	uid imap.UID
	msg TriageMessage
}

// newMail reads what a judge is shown of the Inbox's mail that arrived since since and has not
// been judged as it is now, oldest first. Flagged and answered mail, mail the owner moved back and
// the server's own is left out. answered is what turned out to be answered on being read.
func (h *Handler) newMail(ctx context.Context, s *session, since time.Time) (out []newItem, answered []decision, err error) {
	var uids []imap.UID
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		stays := []imap.Flag{imap.FlagFlagged, imap.FlagAnswered, kwKept, kwMoved, kwSummary, kwNotice, kwTriaged}
		unjudged, err := c.Find("INBOX", &imap.SearchCriteria{Since: since.AddDate(0, 0, -1), NotFlag: append(slices.Clone(stays), kwTriagedUnread)})
		if err != nil {
			return err
		}
		read, err := c.Find("INBOX", &imap.SearchCriteria{Since: since.AddDate(0, 0, -1), Flag: []imap.Flag{kwTriagedUnread, imap.FlagSeen}, NotFlag: stays})
		if err != nil {
			return err
		}
		dates, err := c.Dated("INBOX", append(unjudged, read...))
		for uid, d := range dates {
			if !d.Before(since) {
				uids = append(uids, uid)
			}
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(uids)
	for part := range slices.Chunk(uids, maxUIDs) {
		if len(out) >= maxTriage {
			break
		}
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			items, err := h.replayItems(c, "INBOX", part)
			for _, uid := range part {
				it, ok := items[uid]
				switch {
				case !ok:
				case it.guarded:
					answered = append(answered, decision{uid: uid}) // read or not, it is settled
				case len(out) < maxTriage:
					out = append(out, newItem{uid, it.msg})
				}
			}
			return err
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return out, answered, nil
}

// noteMovedBack logs and marks what the owner moved back since anything last looked, as a summary
// would.
func (h *Handler) noteMovedBack(ctx context.Context, s *session) error {
	_, err := h.logged(ctx, s, func(ctx context.Context) (any, error) {
		return nil, h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			back, uids, err := h.scanMovedBack(c, h.now())
			if err != nil || len(back) == 0 {
				return err
			}
			if err := h.appendLog(c, s, back); err != nil {
				return err
			}
			return c.SetFlag("INBOX", uids, kwKept, true)
		})
	})
	return err
}

// carryOut unsubscribes, moves and marks as decided, as far as today's limits reach, and returns
// the decisions that left mail in the Inbox. What the limits stop is not marked, so the next run
// judges it again.
func (h *Handler) carryOut(ctx context.Context, s *session, decisions []decision, today dayCount, out *TriageResult) ([]decision, error) {
	var left []decision
	moves := map[Choice][]decision{}
	for _, d := range decisions {
		if d.Action == Keep {
			left = append(left, d)
			continue
		}
		junk := 0
		if d.Action == Junk {
			junk = 1
		}
		if today.check(h.cfg.DailyLimit, 1, junk, 0) != nil {
			out.Problem = ProblemLimit
			continue
		}
		today.actions++
		today.junk += junk
		if d.Unsubscribe && today.check(h.cfg.DailyLimit, 1, 0, 0) == nil {
			today.actions++
		} else {
			d.Unsubscribe = false
		}
		moves[d.Choice] = append(moves[d.Choice], d)
	}
	// Marked first: should the run stop later, what was judged is not judged again.
	if err := h.markLeft(ctx, s, left); err != nil {
		return left, err
	}
	out.Kept += len(left)
	for _, choice := range slices.SortedFunc(maps.Keys(moves), func(a, b Choice) int { return cmp.Compare(a.String(), b.String()) }) {
		to := cmp.Or(choice.Folder, string(choice.Action))
		for part := range slices.Chunk(moves[choice], triageBatch) {
			if err := ctx.Err(); err != nil {
				return left, err
			}
			reasons := map[imap.UID]string{}
			for _, d := range part {
				reasons[d.uid] = triageReason(d.Reason)
				if !d.Unsubscribe {
					continue
				}
				// Before the move, while the message is known to be where it was judged. A sender's
				// refusal is logged and in the summary; it does not stop the move.
				if err := ctx.Err(); err != nil {
					return left, err
				}
				res, err := h.logged(ctx, s, func(ctx context.Context) (any, error) {
					return h.doUnsubscribe(ctx, s, unsubscribeArgs{Folder: "INBOX", UID: d.uid}, true)
				})
				if m, _ := res.(map[string]any); err == nil && m["result"] == "unsubscribed" {
					out.Unsubscribed++
				}
				if stops(err) {
					return left, err
				}
			}
			if err := h.triageMove(ctx, s, "INBOX", to, reasons, out); err != nil {
				return left, err
			}
		}
	}
	return left, nil
}

// stops reports whether an error ends the run: one that is not the tool's own refusal, or a full
// mailbox, in which nothing more can be logged or moved.
func stops(err error) bool {
	_, refusal := errors.AsType[userError](err)
	return err != nil && (!refusal || problem(err) == ProblemFull)
}

// triageReason is a judge's reason as the log and summary may hold it.
func triageReason(v string) string {
	if r, err := checkReason(oneLine(v)); err == nil {
		return r
	}
	return noReason
}

// triageMove moves the messages of reasons, each logged with its own.
func (h *Handler) triageMove(ctx context.Context, s *session, from, to string, reasons map[imap.UID]string, out *TriageResult) error {
	in := moveArgs{Folder: from, UIDs: slices.Sorted(maps.Keys(reasons)), To: to}
	var results []moveOut
	_, err := h.logged(ctx, s, func(ctx context.Context) (any, error) {
		res, err := h.doMove(ctx, s, in, reasons)
		results = res["results"]
		return nil, err
	})
	if err != nil {
		if stops(err) {
			return err
		}
		// Another cleanup may have used up the limit since it was read.
		log.Printf("mailbox=%s triage: a move of %d messages was refused: %v", s.mailbox, len(reasons), err)
		out.Problem = ProblemInternal
		if strings.Contains(err.Error(), "limit") || strings.Contains(err.Error(), "actions are left") {
			out.Problem = ProblemLimit
		}
		return nil
	}
	for _, r := range results {
		switch {
		case r.Result == "moved":
			out.Moved++
		case r.Result == "failed" && strings.Contains(strings.ToLower(r.Reason), "quota"):
			out.Problem = ProblemFull
		case r.Result == "failed":
			out.Problem = cmp.Or(out.Problem, ProblemMail)
		}
	}
	return nil
}

// markLeft marks mail as judged and left, by whether it had been read when it was judged.
func (h *Handler) markLeft(ctx context.Context, s *session, left []decision) error {
	if len(left) == 0 {
		return nil
	}
	marks := map[imap.Flag][]imap.UID{}
	for _, d := range left {
		kw := kwTriaged
		if d.msg.Unread {
			kw = kwTriagedUnread
		}
		marks[kw] = append(marks[kw], d.uid)
	}
	return h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		for kw, uids := range marks {
			if err := c.SetFlag("INBOX", uids, kw, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// expiry is an instruction to clear old mail out of a folder.
type expiry struct {
	folder string
	days   int
}

// The two forms of a line that asks for old mail to be cleared out of a folder. The server carries
// it out itself, since a judge sees the Inbox only.
var expiryLines = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^[\t\pZ]*(?:(?:[-*•+]|[0-9]+[.)])[\t\pZ]*)?move (?:mail|messages) older than (?P<days>[0-9]{1,4}) days from (?:the )?(?P<folder>.+?)(?: folder)? to trash\b(?P<rest>.*)$`),
	regexp.MustCompile(`(?i)^[\t\pZ]*(?:(?:[-*•+]|[0-9]+[.)])[\t\pZ]*)?in (?:the )?(?P<folder>.+?)(?: folder)?, move (?:mail|messages) older than (?P<days>[0-9]{1,4}) days to trash\b(?P<rest>.*)$`),
}

// harmless are the only sentences that may follow the order on such a line. Whatever else is there
// may be a condition the server cannot read, so the line is then not carried out.
var harmless = regexp.MustCompile(`(?i)^(?:|this is the (?:one|only) exception to working in the inbox only|(?:never|do not|don['’]t) (?:move |trash |touch )?(?:flagged|starred)(?: (?:ones|mail|messages|emails))?(?: there| from there)?|(?:flagged|starred) (?:ones|mail|messages|emails) stay)$`)

func plainRest(rest string) bool {
	rest = strings.TrimSpace(rest)
	if rest != "" && !strings.HasPrefix(rest, ".") {
		return false
	}
	for sentence := range strings.SplitSeq(rest, ".") {
		if !harmless.MatchString(strings.TrimSpace(sentence)) {
			return false
		}
	}
	return true
}

var bullet = regexp.MustCompile(`^(?:[-*•+]|[0-9]+[.)])[\t\pZ]`)

// standsAlone reports whether line i is an item of a list that is not indented, with no text of its
// own below it, and with only that list between it and the last heading, or the start.
// In any other place, the lines around it may set a condition.
func standsAlone(lines []string, i int) bool {
	blank := func(line string) bool { return strings.TrimSpace(line) == "" }
	indented := func(line string) bool { return line != strings.TrimLeftFunc(line, unicode.IsSpace) }
	if !bullet.MatchString(lines[i]) {
		return false
	}
	below := lines[i+1:]
	if len(below) > 0 && !blank(below[0]) && !bullet.MatchString(below[0]) && !strings.HasPrefix(below[0], "#") {
		return false
	}
	if next := slices.IndexFunc(below, func(line string) bool { return !blank(line) }); next >= 0 && indented(below[next]) {
		return false
	}
	for i--; i >= 0 && !strings.HasPrefix(lines[i], "#"); i-- {
		if !blank(lines[i]) && !indented(lines[i]) && !bullet.MatchString(lines[i]) {
			return false
		}
	}
	// Indented text that comes before the first item belongs to none.
	first := slices.IndexFunc(lines[i+1:], func(line string) bool { return !blank(line) })
	return !indented(lines[i+1+first])
}

// expiries reads the instructions' lines about old mail that name one of folders. skipped counts
// lines of that form that are not carried out: another folder, or more to them than the form.
func expiries(instructions string, folders []string) (out []expiry, skipped int) {
	lines := strings.Split(strings.ReplaceAll(instructions, "\r\n", "\n"), "\n")
	for i, line := range lines {
		for _, re := range expiryLines {
			m := re.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			folder := strings.Trim(m[re.SubexpIndex("folder")], `"'“”`)
			days, err := strconv.Atoi(m[re.SubexpIndex("days")])
			if err == nil && days > 0 && slices.Contains(folders, folder) && plainRest(m[re.SubexpIndex("rest")]) && standsAlone(lines, i) {
				out = append(out, expiry{folder, days})
			} else {
				skipped++
			}
			break
		}
	}
	return out, skipped
}

// expire moves a folder's old mail to Trash, at most maxUIDs a run, oldest first. Flagged and
// answered mail stays, and mail the owner put back.
func (h *Handler) expire(ctx context.Context, s *session, rules []expiry, out *TriageResult) error {
	for _, r := range rules {
		cutoff := h.now().AddDate(0, 0, -r.days)
		reasons := map[imap.UID]string{}
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
			uids, err := c.Find(r.folder, &imap.SearchCriteria{Before: cutoff.AddDate(0, 0, 1), NotFlag: []imap.Flag{imap.FlagFlagged, imap.FlagAnswered, kwKept, kwExpired}})
			if err != nil {
				return err
			}
			dates, err := c.Dated(r.folder, uids)
			if err != nil {
				return err
			}
			old := slices.DeleteFunc(slices.Collect(maps.Keys(dates)), func(u imap.UID) bool { return !dates[u].Before(cutoff) })
			slices.SortFunc(old, func(a, b imap.UID) int { return cmp.Or(dates[a].Compare(dates[b]), cmp.Compare(a, b)) })
			for _, u := range old[:min(len(old), maxUIDs)] {
				reasons[u] = fmt.Sprintf("older than %d days, by the instructions", r.days)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(reasons) == 0 {
			continue
		}
		for part := range slices.Chunk(slices.Sorted(maps.Keys(reasons)), triageBatch) {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch := map[imap.UID]string{}
			for _, u := range part {
				batch[u] = reasons[u]
			}
			if err := h.triageMove(ctx, s, r.folder, string(Trash), batch, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// triageNote is the summary's note: the counts, the instructions' lines about old mail that were
// not carried out, and the new mail that was left.
func triageNote(r TriageResult, left []decision, skipped int) string {
	var b strings.Builder
	// The total comes first: "0 left in the Inbox" would read as an empty Inbox.
	switch n := r.Moved + r.Kept; n {
	case 0:
		b.WriteString("Daily triage: no messages sorted.")
	case 1:
		fmt.Fprintf(&b, "Daily triage: 1 message sorted: %d moved, %d kept.", r.Moved, r.Kept)
	default:
		fmt.Fprintf(&b, "Daily triage: %d messages sorted: %d moved, %d kept.", n, r.Moved, r.Kept)
	}
	if r.Unjudged > 0 {
		fmt.Fprintf(&b, " Claude gave no answer for %d, which the next run tries again.", r.Unjudged)
	}
	if r.Problem == ProblemLimit {
		b.WriteString(" The daily limit was reached; the rest waits for the next run.")
	}
	if skipped > 0 {
		fmt.Fprintf(&b, " %d lines of the instructions about old mail in a folder were not carried out: the folder is missing, or the line sets a condition.", skipped)
	}
	const more = "\n- and %d more"
	size := utf8.RuneCountInString(b.String())
	for i, d := range left {
		line := "\n- " + oneLine(d.msg.Sender+": "+d.msg.Subject)
		// A note may hold no web address, and a subject can.
		if hasLink(line) {
			line = "\n- " + oneLine(d.msg.Sender)
		}
		if hasLink(line) {
			line = "\n- a sender whose name is a web address"
		}
		size += utf8.RuneCountInString(line)
		if size > maxNote-len(more)-10 {
			fmt.Fprintf(&b, more, len(left)-i)
			break
		}
		b.WriteString(line)
	}
	return b.String()
}
