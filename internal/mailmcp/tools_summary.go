package mailmcp

import (
	"context"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"

	pbmail "github.com/kspears/postbox/internal/mail"
)

const (
	maxNote        = 2000
	summarySubject = "Cleanup summary"
	// msgHasLink refuses text the summary would show with a web address in it; %s names the
	// text.
	msgHasLink       = "%s cannot contain a web address. Name a sender's domain as @example.com."
	msgNothingToFile = "Nothing changed. No summary filed."
)

type summaryArgs struct {
	Note string `json:"note" jsonschema:"a short note for the owner, at most 2,000 characters, with no web address"`
}

// movedBackOut names a message the owner moved back. Its sender and subject are left out: the
// answer is the server's own and is not wrapped, so nothing a sender wrote goes in it. Claude
// reads the message itself with read_conversation, which wraps it.
type movedBackOut struct {
	Folder string   `json:"folder"`
	UID    imap.UID `json:"uid"`
}

func (h *Handler) fileSummary(ctx context.Context, s *session, in summaryArgs) (any, error) {
	if utf8.RuneCountInString(in.Note) > maxNote {
		return nil, userError(fmt.Sprintf("The note can be at most %d characters.", maxNote))
	}
	if hasLink(in.Note) {
		return nil, userError(fmt.Sprintf(msgHasLink, "The note"))
	}
	return h.logged(ctx, s, func(ctx context.Context) (any, error) { return h.doSummary(ctx, s, in.Note) })
}

func (h *Handler) doSummary(ctx context.Context, s *session, note string) (any, error) {
	now := h.now()
	out := struct {
		Filed     bool           `json:"filed"`
		MovedBack []movedBackOut `json:"moved_back"`
		Message   string         `json:"message,omitempty"`
	}{MovedBack: []movedBackOut{}}

	var trash, junk string
	var cover []entry
	started := false
	filed := newEntry(now, actSummaryFiled)
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		folders, _, err := c.FolderTree()
		if err != nil {
			return err
		}
		trash, junk = roleFolder(folders, pbmail.RoleTrash), roleFolder(folders, pbmail.RoleJunk)

		// Mail the owner moved back that nothing has marked yet.
		back, backUIDs, err := h.scanMovedBack(c, now)
		if err != nil {
			return err
		}
		since, found, err := h.lastSummary(c, now)
		if err != nil {
			return err
		}
		entries, err := h.readLog(c, since, now.Add(24*time.Hour))
		if err != nil {
			return err
		}
		settled, err := h.confirmSummaries(c, entries)
		if err != nil {
			// Settling is retried by the next summary; this one may repeat what an unsettled
			// one covered.
			log.Printf("mailbox=%s could not look for unsettled summaries: %v", s.mailbox, err)
		}
		// A summary just settled is where this one starts, not the window's start.
		found = found || len(settled) > 0
		cover = append(covered(entries), back...)
		if len(cover) == 0 {
			if err := h.appendLog(c, s, settled); err != nil {
				// The next summary settles them again.
				log.Printf("mailbox=%s could not log %d settled summaries: %v", s.mailbox, len(settled), err)
			}
			return nil
		}
		if err := h.appendLog(c, s, slices.Concat(settled, back, []entry{filed})); err != nil {
			return userError(msgNoLog)
		}
		started = true
		if len(backUIDs) > 0 {
			// Should this fail, the next move or summary finds the message again.
			c.SetFlag("INBOX", backUIDs, kwKept, true)
		}
		body := buildSummary(note, cover, trash, junk)
		if !found {
			// After the note, which is indented, so the first blank line ends it.
			body = strings.Replace(body, "\n\n", "\n\n"+msgSummaryWindow+"\n\n", 1)
		}
		msg := plainMessage(s.mailbox, "Mail cleanup", summarySubject, body, now)
		filed.ToFolder = "INBOX"
		filed.ToUID, filed.ToUIDValidity, err = c.AppendMessage("INBOX", msg, []imap.Flag{kwSummary}, now)
		return err
	})
	if err != nil && !started {
		return nil, err
	}
	if started {
		filed.settle(err)
		h.finishLog(ctx, s, []entry{filed})
		if err != nil {
			return nil, err
		}
		out.Filed = true
		for _, e := range cover {
			if e.Action == actMovedBack {
				out.MovedBack = append(out.MovedBack, movedBackOut{Folder: e.FromFolder, UID: e.FromUID})
			}
		}
	} else {
		out.Message = msgNothingToFile
	}

	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		return h.tidy(c, now, filed.ToUID, trash)
	})
	if err != nil && !out.Filed {
		return nil, err
	}
	if err != nil {
		// The summary is filed and its moved_back list must reach Claude; the next call
		// tidies again.
		log.Printf("mailbox=%s could not tidy old summaries and logs: %v", s.mailbox, err)
	}
	return out, nil
}

// hostLike matches a host name: labels of letters, digits and hyphens joined by dots, the last
// all letters or punycode. hostAt matches one at the start of a string.
const hostPattern = `[\p{L}\p{N}-]+(?:\.[\p{L}\p{N}-]+)*\.(?:\p{L}{2,}|xn--[a-z0-9-]+)`

var (
	hostLike = regexp.MustCompile(hostPattern)
	hostAt   = regexp.MustCompile(`^(?:` + hostPattern + `)`)
)

// maxLabel is the longest a DNS label can be, so the longest top-level domain there can be.
const maxLabel = 63

// ipv4 matches a dotted IPv4 address.
// One at the end of a sentence, followed by a full stop, counts too.
var ipv4 = regexp.MustCompile(`(?:^|[^0-9.])[0-9]{1,3}(?:\.[0-9]{1,3}){3}(?:$|[^0-9.]|\.(?:$|[^0-9]))`)

// hasLink reports whether text Claude writes, which a summary shows the owner, holds a web
// address: a scheme, an IPv4 address, or a host name in a real top-level domain such as
// example.com/login, which mail apps make a link. The domain of an email address does not
// count unless a path follows it: a reason often names the sender. A host name before an "@"
// passes as an address's local part (first.last@) only when a host name follows the "@".
// Compatibility forms such as a fullwidth dot, and invisible format characters, are read as a
// mail app would show them. The work grows with v's length.
func hasLink(v string) bool {
	v = strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Cf, r):
			return -1
		case r == '\u3002': // ideographic full stop, a dot in host names
			return '.'
		}
		return r
	}, strings.ToLower(norm.NFKC.String(v))) // lower after folding: \u212d folds to "C"
	if strings.Contains(v, "://") || ipv4.MatchString(v) {
		return true
	}
	var w lastWord
	for _, m := range hostLike.FindAllStringIndex(v, -1) {
		host := v[m[0]:m[1]]
		if strings.HasPrefix(host, "www.") {
			return true // mail apps link www. whatever the top-level domain
		}
		label := host[strings.LastIndexByte(host, '.')+1:]
		if utf8.RuneCountInString(label) > maxLabel {
			continue
		}
		tld, err := idna.ToASCII(label)
		if err != nil {
			continue
		}
		if _, icann := publicsuffix.PublicSuffix(tld); !icann {
			continue // invoice.pdf, node.js
		}
		// user:password@host is a link's user name and password, not an email address.
		after := m[0] > 0 && v[m[0]-1] == '@' && !w.userinfo(v, m[0]-1)
		before := m[1] < len(v) && v[m[1]] == '@' && hostAt.MatchString(v[m[1]+1:])
		path := m[1] < len(v) && v[m[1]] == '/'
		if !(after || before) || path {
			return true
		}
	}
	return false
}

// lastWord follows the last word of v[:end] as end moves forward, so each character is read
// once however many hosts hasLink looks at.
type lastWord struct {
	end, start, colon int // the word is v[start:end]; colon is its first colon, -1 when none
	space             bool
}

// userinfo reports whether the last word of v[:end], lower case, reads as a link's user name
// and password: it holds a colon that does not follow a header name, as in from:news@. end
// must not move back between calls.
func (w *lastWord) userinfo(v string, end int) bool {
	if w.end == 0 {
		w.colon = -1
	}
	for i, r := range v[w.end:end] {
		i += w.end
		switch {
		case unicode.IsSpace(r):
			w.space = true
		case w.space || i == 0:
			w.start, w.colon, w.space = i, -1, false
		}
		if r == ':' && w.colon < 0 {
			w.colon = i
		}
	}
	w.end = end
	return w.colon >= 0 && !headerNames[v[w.start:w.colon]]
}

var headerNames = map[string]bool{
	"from": true, "to": true, "cc": true, "bcc": true, "sender": true, "reply-to": true,
	"re": true, "fw": true, "fwd": true,
}

// summaryWindow is the most a summary covers: the log it reads all runs in one command's time.
const (
	summaryWindow    = 7 * 24 * time.Hour
	msgSummaryWindow = "This summary covers at most the last 7 days; ask Claude for activity to see earlier changes."
)

// lastSummary returns where to start reading the log for a summary: the newest "summary filed"
// entry, found true, or the start of summaryWindow when there is none in it. It reads the log
// a day at a time from the newest. Summary messages cannot mark the place: the owner may
// delete them.
func (h *Handler) lastSummary(c *pbmail.Conn, now time.Time) (time.Time, bool, error) {
	oldest := now.Add(-summaryWindow)
	folder, err := h.logFolder(c)
	if err != nil {
		return time.Time{}, false, err
	}
	uids, err := c.WithFlag(folder, kwLog, oldest.AddDate(0, 0, -1), time.Time{})
	if pbmail.IsMissingFolder(err) {
		return oldest, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	dates, err := c.Dated(folder, uids)
	if err != nil {
		return time.Time{}, false, err
	}
	byDay := map[time.Time][]imap.UID{}
	for u, d := range dates {
		byDay[dayStart(d)] = append(byDay[dayStart(d)], u)
	}
	days := slices.SortedFunc(maps.Keys(byDay), func(a, b time.Time) int { return b.Compare(a) })
	for _, day := range days {
		day := byDay[day]
		slices.Sort(day)
		texts, err := c.Texts(folder, day)
		if err != nil {
			return time.Time{}, false, err
		}
		bodies := make([][]byte, len(day))
		for i, u := range day {
			bodies[i] = texts[u]
		}
		var last time.Time
		for _, e := range parseLog(bodies, oldest, now.Add(24*time.Hour)) {
			if e.Action == actSummaryFiled && e.State == stateDone && e.at().After(last) {
				last = e.at()
			}
		}
		if !last.IsZero() {
			return last, true, nil
		}
	}
	return oldest, false, nil
}

// confirmSummaries settles each "summary filed" entry of log not done, left pending with its
// last log line never written or failed on a lost APPEND reply, by looking for its summary in
// the Inbox and the server's folder. A summary's internal date is its entry's time (both are
// doSummary's now, to the second), and logged actions for a mailbox run one at a time, so no
// two summaries share a second. A summary found marks the entry done in log, so the next
// summary does not repeat what that one covered, and the entry is returned to be logged. A
// summary moved to another folder or expunged is not found, and what it covered is summarized
// again.
func (h *Handler) confirmSummaries(c *pbmail.Conn, log []entry) ([]entry, error) {
	if !slices.ContainsFunc(log, unsettledSummary) {
		return nil, nil
	}
	filed := map[int64]bool{}
	for _, folder := range []string{"INBOX", h.cfg.Folder} {
		uids, err := c.WithFlag(folder, kwSummary, time.Time{}, time.Time{})
		if pbmail.IsMissingFolder(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		dates, err := c.Dated(folder, uids)
		if err != nil {
			return nil, err
		}
		for _, d := range dates {
			filed[d.Unix()] = true
		}
	}
	return settleSummaries(log, filed), nil
}

func unsettledSummary(e entry) bool {
	return e.Action == actSummaryFiled && e.State != stateDone
}

// settleSummaries marks done each "summary filed" entry not done of log whose time, in Unix
// seconds, is in filed, and returns those entries.
func settleSummaries(log []entry, filed map[int64]bool) []entry {
	var out []entry
	for i := range log {
		if unsettledSummary(log[i]) && filed[log[i].at().Unix()] {
			log[i].State, log[i].Reason = stateDone, ""
			out = append(out, log[i])
		}
	}
	return out
}

// scanMovedBack finds every Inbox message the owner moved back that is not yet marked kept,
// and makes its "moved back" entry.
func (h *Handler) scanMovedBack(c *pbmail.Conn, now time.Time) ([]entry, []imap.UID, error) {
	uids, err := c.WithFlag("INBOX", kwMoved, time.Time{}, time.Time{})
	if err != nil || len(uids) == 0 {
		return nil, nil, err
	}
	msgs, err := c.Messages("INBOX", uids)
	if err != nil {
		return nil, nil, err
	}
	var back []entry
	var backUIDs []imap.UID
	for _, m := range msgs {
		if !movedBack("INBOX", m.Flags) {
			continue
		}
		back = append(back, movedBackEntry(now, "INBOX", m))
		backUIDs = append(backUIDs, m.UID)
	}
	return back, backUIDs, nil
}

// tidy moves every earlier summary out of the Inbox to the server's folder, and to Trash every
// summary there filed more than 30 days ago and every log message more than 180 days old.
// latest is the summary just filed, or 0.
func (h *Handler) tidy(c *pbmail.Conn, now time.Time, latest imap.UID, trash string) error {
	earlier, err := c.WithFlag("INBOX", kwSummary, time.Time{}, time.Time{})
	if err != nil {
		return err
	}
	if latest == 0 && len(earlier) > 0 {
		// Nothing was filed: the newest summary stays in the Inbox.
		latest = slices.Max(earlier)
	}
	earlier = slices.DeleteFunc(earlier, func(u imap.UID) bool { return u == latest })
	if len(earlier) > 0 {
		if err := c.EnsureFolder(h.cfg.Folder); err != nil {
			return err
		}
		if _, err := c.Move("INBOX", earlier, h.cfg.Folder); err != nil {
			return err
		}
	}
	if trash == "" {
		return nil
	}
	logFolder, err := h.logFolder(c)
	if err != nil {
		return err
	}
	for _, old := range []struct {
		folder string
		flag   imap.Flag
		keep   time.Duration
	}{{h.cfg.Folder, kwSummary, summaryKeep}, {logFolder, kwLog, logKeep}} {
		cutoff := now.Add(-old.keep)
		// BEFORE counts whole days on the server; a day's margin, then the exact dates decide.
		uids, err := c.WithFlag(old.folder, old.flag, time.Time{}, cutoff.Add(24*time.Hour))
		if pbmail.IsMissingFolder(err) {
			continue
		}
		if err != nil {
			return err
		}
		if len(uids) == 0 {
			continue
		}
		dates, err := c.Dated(old.folder, uids)
		if err != nil {
			return err
		}
		var due []imap.UID
		for uid, d := range dates {
			if d.Before(cutoff) {
				due = append(due, uid)
			}
		}
		if len(due) > 0 {
			if _, err := c.Move(old.folder, due, trash); err != nil {
				return err
			}
		}
	}
	return nil
}
