package mailmcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/slots"
)

// The server's keywords (spec, "Tags").
const (
	kwMoved        imap.Flag = "$MailMCPMoved"
	kwKept         imap.Flag = "$MailMCPKept"
	kwLog          imap.Flag = "$MailMCPLog"
	kwSummary      imap.Flag = "$MailMCPSummary"
	kwInstructions imap.Flag = "$MailMCPInstructions"
	kwNotice       imap.Flag = "$MailMCPNotice"
	// The two kinds of notice.
	kwSuggested imap.Flag = "$MailMCPSuggested"
	kwChanged   imap.Flag = "$MailMCPChanged"
	kwFromJunk  imap.Flag = "$MailMCPFromJunk"
	// kwExpired marks mail triage cleared out of a folder for its age. Found in such a folder, the
	// owner put it back.
	kwExpired imap.Flag = "$TriageExpired"
)

// msgOwnFolder answers a request for the server's folder or one of its own messages.
const msgOwnFolder = "That folder belongs to the server. Use activity or get_instructions."

// maxUIDs is how many messages one call may name.
const maxUIDs = 50

// maxFolderArg is the longest folder name a call may name, in characters: far past any real
// one, short enough that nothing done with it grows large.
const maxFolderArg = 1000

// checkFolders refuses a call naming a folder longer than maxFolderArg.
func checkFolders(names ...string) error {
	for _, n := range names {
		if utf8.RuneCountInString(n) > maxFolderArg {
			return userError(fmt.Sprintf("A folder name can be at most %d characters. Use a name list_folders gives.", maxFolderArg))
		}
	}
	return nil
}

// checkFolderArgs refuses a call naming a folder too long (checkFolders), then one naming the
// server's own folder.
func (h *Handler) checkFolderArgs(names ...string) error {
	if err := checkFolders(names...); err != nil {
		return err
	}
	for _, n := range names {
		if h.ownFolder(n) {
			return userError(msgOwnFolder)
		}
	}
	return nil
}

type folderOut struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Unread uint32 `json:"unread"`
	Total  uint32 `json:"total"`
}

func (h *Handler) listFolders(ctx context.Context, s *session, _ noArgs) (any, error) {
	var folders []pbmail.Folder
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		var err error
		folders, err = c.Folders()
		return err
	})
	if err != nil {
		return nil, err
	}
	out := []folderOut{}
	for _, f := range folders {
		if !f.Selectable || h.ownFolder(f.Name) {
			continue
		}
		role := string(f.Role)
		if role == "" {
			role = "none"
		}
		out = append(out, folderOut{Name: f.Name, Role: role, Unread: f.Unread, Total: f.Total})
	}
	return map[string]any{"folders": out}, nil
}

// ownFolder reports whether name is the server's folder or a folder inside it.
func (h *Handler) ownFolder(name string) bool {
	if name == h.cfg.Folder {
		return true
	}
	for _, sep := range []string{"/", "."} {
		if strings.HasPrefix(name, h.cfg.Folder+sep) {
			return true
		}
	}
	return false
}

// convOut is a conversation in a result (spec, "Tools").
type convOut struct {
	Folder        string          `json:"folder,omitempty"`
	ID            imap.UID        `json:"id"`
	UIDs          []imap.UID      `json:"uids"`
	Subject       string          `json:"subject"`
	Participants  []pbmail.Person `json:"participants"`
	Snippet       string          `json:"snippet"`
	Date          string          `json:"date"`
	Count         int             `json:"count"`
	Unread        bool            `json:"unread"`
	Flagged       bool            `json:"flagged"`
	Attachments   bool            `json:"attachments"`
	Replied       bool            `json:"replied"`
	KeptUIDs      []imap.UID      `json:"kept_uids"`
	ServerMessage string          `json:"server_message,omitempty"`
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Caps on the header values a sender writes, in characters, and on how many people and
// attachments one list shows, so a message cannot fill a result or the activity log. A cut
// value ends in cutMark; a cut list ends in an entry saying how many more there were.
const (
	maxHeaderSubject = 300
	maxName          = 200 // a person's name, an attachment's name or type
	maxEmail         = 320
	maxMessageID     = 250
	maxPeople        = 20
	maxAttachments   = 50
	cutMark          = pbmail.CutMark
)

// clip is v cut to at most limit characters as clipCut does, on one line and without the characters a
// person cannot see. They go after the cut, so taking them out brings nothing past it into view.
func clip(v string, limit int) string {
	shown, cut := clipCut(v, false, limit, ""), utf8.RuneCountInString(v) > limit
	return clipCut(plainLine(shown), cut, limit, cutMark)
}

// singleSpaced is v on one line with one space between words, as a browser draws a header or a name.
func singleSpaced(v string) string { return strings.Join(strings.Fields(v), " ") }

// plainLine is v on one line without the characters a person cannot see.
func plainLine(v string) string { return singleSpaced(compose.DropInvisible(v)) }

// clipEmail is clip for a text with an email address. With a character taken out of it or a space
// changed it would be another address, which a draft could then go to, so such a text starts with
// cutMark, which save_draft refuses.
func clipEmail(v string, limit int) string {
	if readsOtherwise(v) {
		v = cutMark + v
	}
	return clip(v, limit)
}

// readsOtherwise reports whether clip changes v, other than by cutting it.
func readsOtherwise(v string) bool { return plainLine(v) != v }

// peopleOut is a list of people for a result: the first maxPeople, each cut, and then one
// with no address saying how many more there were.
func peopleOut(ps []pbmail.Person, left int) []pbmail.Person {
	// A list ending in a person named cutMark with no address goes on past what was read, so
	// how many more there are is not known.
	cut := len(ps) > 0 && ps[len(ps)-1] == pbmail.Person{Name: cutMark}
	if cut {
		ps = ps[:len(ps)-1]
	}
	out := make([]pbmail.Person, 0, min(len(ps), maxPeople+1))
	for _, p := range ps[:min(len(ps), maxPeople)] {
		out = append(out, pbmail.Person{Name: clip(p.Name, maxName), Email: clipEmail(p.Email, maxEmail)})
	}
	switch more := len(ps) - len(out) + left; {
	case cut:
		out = append(out, pbmail.Person{Name: cutMark + " more"})
	case more > 0:
		out = append(out, pbmail.Person{Name: fmt.Sprintf("%s %d more", cutMark, more)})
	}
	return out
}

// subjectOut is a subject for a result: redacted, then cut. A subject is at most 32 KiB, as
// the mail package reads header fields (maxEnvelopeBytes), which bounds what redact reads here.
// cut says the mail package cut it at that limit and ended it in cutMark, so its end is
// redacted as redactCut does.
func subjectOut(v string, cut bool) string {
	if cut {
		v = strings.TrimSuffix(v, cutMark)
	}
	return redactedOut(v, cut, maxHeaderSubject, cutMark)
}

// maxSnippet is the most characters of a snippet in a result. The mail package reads
// snippetRead, so that maxSnippet characters survive redactCut: the comparison it makes can end
// up to twice cutReach bytes before the cut, and a byte is at most a character.
const (
	maxSnippet  = 160
	snippetRead = maxSnippet + 2*cutReach
)

// snippetOut is a snippet for a result: redacted, at most maxSnippet characters, and ending in
// "…" when cut says the mail package read only the start of the text.
func snippetOut(v string, cut bool) string {
	return redactedOut(v, cut, maxSnippet, "…")
}

// redactedOut is a text a sender wrote, for a result: redacted, on one line, without the characters a
// person cannot see, and cut as clipCut does. Without them, and with one space for each gap, a number
// can come together, or near the word that names it a code, so the text is redacted once more as it
// will read. That is done on all of it, as a cut before then could leave a number and lose its word,
// and shows nothing past where the text as sent reaches limit, or the first redaction ends it.
func redactedOut(v string, cut bool, limit int, mark string) string {
	asRead := func(s string) string { return singleSpaced(compose.DropUndrawn(s)) }
	masked := redact(v)
	s := masked
	if cut {
		s = redactCut(v, true)
	}
	if all := asRead(masked); all != masked {
		end := sharedStart(all, asRead(clipCut(s, false, limit, "")))
		if cut {
			s = redactCutAt(all, end)
		} else if s = redact(all); end < len(all) {
			s, cut = dropMarkCut(s[:sharedStart(s, redact(all[:end]))]), true
		}
	}
	return clipCut(plainLine(s), cut, limit, mark)
}

// clipCut cuts v to at most limit characters, on a character boundary, ending it in mark when
// anything was cut or cut says v is already the start of something longer. The mark follows the
// last word, and a redaction mark the limit would split goes whole. Every display cut goes through
// it (see clip and redactedOut).
func clipCut(v string, cut bool, limit int, mark string) string {
	n := 0
	for i := range v {
		if n == limit {
			// The limit can split the tags of a flag, or take the emoji after a joiner.
			return strings.TrimRightFunc(compose.DropInvisible(dropMarkCut(v[:i])), unicode.IsSpace) + mark
		}
		n++
	}
	if cut {
		return strings.TrimRightFunc(v, unicode.IsSpace) + mark
	}
	return v
}

// maxNameRedacted is how much of an attachment's name is redacted before it is cut to maxName:
// redact runs in the server's own process, and a name past 1,024 bytes is no file name.
const maxNameRedacted = 1024

// firstBytes is v cut to at most n bytes, at a character boundary.
func firstBytes(v string, n int) string {
	if len(v) <= n {
		return v
	}
	for n > 0 && !utf8.RuneStart(v[n]) {
		n--
	}
	return v[:n]
}

// isKept reports whether move will refuse a message (spec, "Kept messages").
func isKept(folder string, flags []imap.Flag) bool {
	return slices.Contains(flags, kwKept) || slices.Contains(flags, kwMoved) && strings.EqualFold(folder, "INBOX")
}

// conversationOut builds a conversation for a result. answered holds the Message-IDs a message
// in Sent answers.
func conversationOut(folder string, c pbmail.Conversation, answered map[string]bool) convOut {
	out := convOut{
		ID: c.ID, UIDs: c.UIDs, Subject: subjectOut(c.Subject, c.SubjectCut), Participants: peopleOut(c.Participants, 0), Snippet: snippetOut(c.Snippet, c.SnippetCut),
		Date: rfc3339(c.Date), Count: c.Count, Unread: c.Unread, Flagged: c.Flagged,
		Attachments: c.Attachments, KeptUIDs: []imap.UID{},
	}
	for _, uid := range c.UIDs {
		flags := c.Flags[uid]
		if slices.Contains(flags, imap.FlagAnswered) {
			out.Replied = true
		}
		if isKept(folder, flags) {
			out.KeptUIDs = append(out.KeptUIDs, uid)
		}
		switch {
		case slices.Contains(flags, kwSummary):
			out.ServerMessage = "summary"
		case slices.Contains(flags, kwNotice):
			out.ServerMessage = "notice"
		}
	}
	for _, id := range c.MessageIDs {
		if answered[id] {
			out.Replied = true
		}
	}
	return out
}

// answeredIn finds which of convs' messages a message in Sent answers. In Sent itself it finds
// none: the owner's own mail is not a reply to itself.
func answeredIn(c *pbmail.Conn, folder string, convs []pbmail.Conversation) (map[string]bool, error) {
	sent, err := c.SentFolder()
	if err != nil || sent == "" || sent == folder {
		return map[string]bool{}, err
	}
	var ids []string
	for _, conv := range convs {
		if !anyAnswered(conv) {
			ids = append(ids, conv.MessageIDs...)
		}
	}
	return c.AnsweredIn(sent, ids)
}

// anyAnswered reports whether a message of conv carries \Answered, which already makes it replied.
func anyAnswered(conv pbmail.Conversation) bool {
	for _, flags := range conv.Flags {
		if slices.Contains(flags, imap.FlagAnswered) {
			return true
		}
	}
	return false
}

type listArgs struct {
	Folder string `json:"folder" jsonschema:"the folder's full name, as list_folders gives it"`
	Before string `json:"before,omitempty" jsonschema:"the next cursor from the previous page; leave out for the first page"`
}

func (h *Handler) listConversations(ctx context.Context, s *session, in listArgs) (any, error) {
	if err := h.checkFolderArgs(in.Folder); err != nil {
		return nil, err
	}
	before, err := parseCursor(in.Before)
	if err != nil {
		return nil, err
	}
	var out struct {
		Conversations []convOut `json:"conversations"`
		Next          string    `json:"next,omitempty"`
	}
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		convs, next, err := c.ConversationsBefore(in.Folder, before)
		if err != nil {
			return folderError(err, in.Folder)
		}
		answered, err := answeredIn(c, in.Folder, convs)
		if err != nil {
			return err
		}
		out.Conversations = make([]convOut, 0, len(convs))
		for _, conv := range convs {
			out.Conversations = append(out.Conversations, conversationOut(in.Folder, conv, answered))
		}
		if next != nil {
			out.Next = fmt.Sprintf("%d.%d", next.Date.Unix(), next.UID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return wrapped{out}, nil
}

// maxCursor is the longest cursor read; one this server gives is at most 31 characters.
const maxCursor = 40

func parseCursor(v string) (*pbmail.Cursor, error) {
	if v == "" {
		return nil, nil
	}
	if len(v) > maxCursor {
		return nil, userError(fmt.Sprintf("A cursor can be at most %d characters. Use the next value from the previous page.", maxCursor))
	}
	bad := userError("That cursor is not one this server gave. Use the next value from the previous page.")
	secs, uid, ok := strings.Cut(v, ".")
	if !ok {
		return nil, bad
	}
	s, err1 := strconv.ParseInt(secs, 10, 64)
	u, err2 := strconv.ParseUint(uid, 10, 32)
	if err1 != nil || err2 != nil {
		return nil, bad
	}
	return &pbmail.Cursor{Date: time.Unix(s, 0), UID: imap.UID(u)}, nil
}

// folderError turns the server's refusal to open a folder into text for the caller.
func folderError(err error, folder string) error {
	if pbmail.IsMissingFolder(err) {
		return userError(fmt.Sprintf("No folder named %s.", folder))
	}
	return err
}

type searchArgs struct {
	Query  string `json:"query" jsonschema:"words to find; every word must match"`
	In     string `json:"in,omitempty" jsonschema:"the folder to search from; default the Inbox. Junk or Trash search only that folder; any other searches every folder but Junk and Trash"`
	Offset int    `json:"offset,omitempty" jsonschema:"the next value from the previous page"`
}

func (h *Handler) search(ctx context.Context, s *session, in searchArgs) (any, error) {
	from := in.In
	if from == "" {
		from = "INBOX"
	}
	if err := h.checkFolderArgs(from); err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(in.Query) > pbmail.MaxSearchQuery {
		return nil, userError(fmt.Sprintf("The query can be at most %d characters.", pbmail.MaxSearchQuery))
	}
	res, err := h.pool.SearchExcluding(ctx, s.account(), from, in.Query, in.Offset, h.ownFolder)
	if err != nil {
		return nil, err
	}
	var out struct {
		Messages []convOut `json:"messages"`
		Next     int       `json:"next,omitempty"`
	}
	out.Next = res.Next
	out.Messages = make([]convOut, 0, len(res.Messages))
	err = h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		convs := make([]pbmail.Conversation, len(res.Messages))
		for i, f := range res.Messages {
			convs[i] = f.Conversation
		}
		answered, err := answeredIn(c, "", convs)
		if err != nil {
			return err
		}
		for _, f := range res.Messages {
			o := conversationOut(f.Folder, f.Conversation, answered)
			o.Folder = f.Folder
			out.Messages = append(out.Messages, o)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return wrapped{out}, nil
}

type readArgs struct {
	Folder string   `json:"folder" jsonschema:"the folder's full name"`
	ID     imap.UID `json:"id,omitempty" jsonschema:"the conversation's id, to read the whole conversation"`
	UID    imap.UID `json:"uid,omitempty" jsonschema:"one message's uid, to read that message alone"`
	Offset int      `json:"offset,omitempty" jsonschema:"with uid: the character to start the body at, to read on after a truncated body"`
}

type attachmentOut struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size uint32 `json:"size"`
}

type messageOut struct {
	Folder         string          `json:"folder"`
	UID            imap.UID        `json:"uid"`
	From           []pbmail.Person `json:"from"`
	To             []pbmail.Person `json:"to"`
	Cc             []pbmail.Person `json:"cc"`
	Date           string          `json:"date"`
	Subject        string          `json:"subject"`
	Unread         bool            `json:"unread"`
	Flagged        bool            `json:"flagged"`
	Kept           bool            `json:"kept"`
	CanUnsubscribe bool            `json:"can_unsubscribe"`
	Attachments    []attachmentOut `json:"attachments"`
	Body           string          `json:"body"`
	Truncated      bool            `json:"truncated,omitempty"`
	BodyCut        bool            `json:"body_cut,omitempty"`
	QuoteOmitted   bool            `json:"quote_omitted,omitempty"`
	BodyOmitted    bool            `json:"body_omitted,omitempty"`
}

func (h *Handler) readConversation(ctx context.Context, s *session, in readArgs) (any, error) {
	if err := h.checkFolderArgs(in.Folder); err != nil {
		return nil, err
	}
	if (in.ID == 0) == (in.UID == 0) {
		return nil, userError("Give either id, for a conversation, or uid, for one message.")
	}
	if in.Offset != 0 && in.ID != 0 {
		return nil, userError("offset goes with uid, to read on in one message.")
	}
	var out struct {
		Messages []messageOut `json:"messages"`
		// MessagesOmitted counts the conversation's older messages left out past
		// maxConversationMessages or maxAnswerHeaders, read one at a time with uid.
		MessagesOmitted int `json:"messages_omitted,omitempty"`
	}
	var msgs []pbmail.Message
	// A conversation's place among the loads is taken before a connection is: a read waiting
	// for it holds none of its mailbox's connections, and the pool limits how long the holder
	// waits for one. It is given up once the headers are cut to the answer's budget, before the
	// unsubscribe headers are fetched and any body is converted, so a read never holds it and a
	// conversion slot at once.
	loaded := func() {}
	if in.ID != 0 {
		done, err := loads.Acquire(ctx, s.mailbox)
		if err != nil {
			return nil, err
		}
		loaded = sync.OnceFunc(done)
		defer loaded()
	}
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		var err error
		if in.ID != 0 {
			var sent string
			if sent, err = c.SentFolder(); err != nil {
				return err
			}
			msgs, out.MessagesOmitted, err = c.Conversation(in.Folder, in.ID, sent, maxConversationMessages)
		} else {
			msgs, err = c.Messages(in.Folder, []imap.UID{in.UID})
		}
		if errors.Is(err, pbmail.ErrNotFound) || err == nil && len(msgs) == 0 {
			return userError(fmt.Sprintf("Nothing with that id or uid in %s.", in.Folder))
		}
		if err != nil {
			return folderError(err, in.Folder)
		}
		out.Messages = make([]messageOut, len(msgs))
		for i, m := range msgs {
			out.Messages[i] = messageHeaders(m)
		}
		// Past maxAnswerHeaders, the folder's older messages are left out, as past
		// maxConversationMessages, before anything more is read for them.
		keep := keepHeaders(in.Folder, out.Messages)
		// The bodies need no more of a message than its folder, uid and whether it has a body;
		// the rest, uncut, is freed before the place among the loads is given up.
		var keptMsgs []pbmail.Message
		var keptOut []messageOut
		for i, k := range keep {
			m := msgs[i]
			switch {
			case k:
				keptMsgs = append(keptMsgs, pbmail.Message{Folder: m.Folder, UID: m.UID, HasBody: m.HasBody, Unreadable: m.Unreadable})
				keptOut = append(keptOut, out.Messages[i])
			case m.Folder == in.Folder:
				out.MessagesOmitted++
			}
		}
		msgs, out.Messages = keptMsgs, keptOut
		loaded()
		// The unsubscribe headers, for the conversation's own folder only: the owner's replies
		// from Sent never offer one.
		var own []imap.UID
		for _, m := range msgs {
			if m.Folder == in.Folder {
				own = append(own, m.UID)
			}
		}
		headers, err := c.Headers(in.Folder, own, unsubscribeHeaders...)
		if err != nil {
			return err
		}
		for i, m := range msgs {
			if target, _ := oneClick(headers[m.UID]); m.Folder == in.Folder && target != nil {
				out.Messages[i].CanUnsubscribe = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := h.readBodies(ctx, s, msgs, out.Messages, in); err != nil {
		return nil, err
	}
	return wrapped{out}, nil
}

// maxConversationMessages is how many of a conversation's messages, the newest, a read
// returns: a sender can thread thousands together.
const maxConversationMessages = 100

// maxLoads is how many conversations are read at once across the process, one of them at most
// for any mailbox. Reading a sender-built conversation's headers holds tens of MiB before they
// are cut to maxAnswerHeaders (the mail package reads all of them first): eight reads at once
// across two mailboxes got the container killed for memory, peaked it at 219 and 235 MiB with
// two places, and at 112 and 124 MiB with one, where an ordinary read in a third mailbox took
// about 5 s, as with two.
const maxLoads = 1

var loads = slots.Slots{Size: maxLoads}

// maxAnswerHeaders is the most bytes of message headers, as written in the result, that one
// read holds (owner's decision, 2026-12-22): every header value is capped, but a sender can
// fill a hundred messages' headers to their caps, about 170 KB each.
const maxAnswerHeaders = 1 << 20

// keepHeaders says which of msgs a read of folder keeps while every kept message's headers fit
// maxAnswerHeaders, each group from the highest uid down (a sender writes the Date, not the
// uid; list_conversations names a conversation's latest message by uid too): the folder's last
// message always, then the owner's replies from other folders (Sent), which no more than that
// one message of a sender's can push out, then the folder's other messages. The folder's messages left
// out are older than every one kept, each read alone by uid; replies left out are not counted,
// as those past the most a conversation gives are not.
func keepHeaders(folder string, msgs []messageOut) []bool {
	var own, replies []int
	for i, m := range msgs {
		if m.Folder == folder {
			own = append(own, i)
		} else {
			replies = append(replies, i)
		}
	}
	byArrival := func(a, b int) int { return cmp.Compare(msgs[b].UID, msgs[a].UID) }
	slices.SortFunc(own, byArrival)
	slices.SortFunc(replies, byArrival)
	keep := make([]bool, len(msgs))
	total := 0
	if len(own) > 0 {
		keep[own[0]], total = true, headerSize(msgs[own[0]])
		own = own[1:]
	}
	for _, group := range [][]int{replies, own} {
		for _, i := range group {
			if total += headerSize(msgs[i]); total > maxAnswerHeaders {
				total -= headerSize(msgs[i])
				break
			}
			keep[i] = true
		}
	}
	return keep
}

// headerSize is the bytes m takes in a result, as the result is written.
func headerSize(m messageOut) int {
	var n byteCount
	enc := json.NewEncoder(&n)
	enc.SetEscapeHTML(false)
	enc.Encode(m)
	return int(n)
}

// byteCount counts the bytes written to it.
type byteCount int

func (c *byteCount) Write(p []byte) (int, error) {
	*c += byteCount(len(p))
	return len(p), nil
}

// maxConversionTime is the most time one read spends in helpers (see convert): past it, the
// bodies left are omitted, as past totalLimit, so a sender's thread of bodies that are slow to
// convert holds a conversion slot and the processor for no longer.
var maxConversionTime = 20 * time.Second

// readBodies fills in the bodies of msgs, newest first, until the total of characters or of
// conversion time is spent. Each is fetched on a connection of the pool and turned into text
// once the connection is back, so a slow body never holds one.
func (h *Handler) readBodies(ctx context.Context, s *session, msgs []pbmail.Message, out []messageOut, in readArgs) error {
	total := 0
	var took time.Duration
	for i := len(msgs) - 1; i >= 0; i-- {
		m, o := msgs[i], &out[i]
		if total >= totalLimit || took >= maxConversionTime {
			o.BodyOmitted = true
			continue
		}
		if m.Unreadable {
			o.BodyCut = true
			o.Body, o.Truncated = cut(msgUnreadable, in.Offset, min(bodyLimit, totalLimit-total))
			total += len([]rune(o.Body))
			continue
		}
		if !m.HasBody {
			continue
		}
		var src pbmail.Source
		err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) (err error) {
			src, err = c.BodySource(m.Folder, m.UID, maxSourceBytes)
			if errors.Is(err, pbmail.ErrNotFound) {
				return nil
			}
			return err
		})
		if err != nil {
			return err
		}
		// In a conversation, a reply's quote of earlier messages repeats what the result
		// already holds; the oldest message keeps its quote, which may be all there is. The
		// helper returns only the page asked for, so the server never holds a whole body's text.
		// A body not read whole ends in a line saying why, which offset reaches too, and is
		// marked, so what was read never passes for the whole.
		res, err := convert(ctx, s.mailbox, job{Source: src.Text, HTML: src.HTML, Strip: in.ID != 0 && i > 0, Redact: true, Cut: src.Truncated || src.Damaged,
			Chars: min(bodyLimit, totalLimit-total), Offset: in.Offset, End: bodyEnd(src, false), Limit: maxConversionTime - took})
		if err != nil {
			return err
		}
		took += res.Took
		if res.Stopped {
			o.BodyOmitted, took = true, maxConversionTime
			continue
		}
		if res.Failed {
			o.BodyCut = true
			o.Body, o.Truncated = cut(msgConvertFailed, in.Offset, min(bodyLimit, totalLimit-total))
			total += len([]rune(o.Body))
			continue
		}
		o.Body, o.Truncated, o.BodyCut, o.QuoteOmitted = res.Text, res.Truncated, res.BodyCut, res.Quote
		total += utf8.RuneCountInString(o.Body)
	}
	return nil
}

// messageHeaders is a message for a result without its body or unsubscribe offer, every header
// value a sender writes redacted where mail text is and cut.
func messageHeaders(m pbmail.Message) messageOut {
	o := messageOut{
		Folder: m.Folder, UID: m.UID, From: peopleOut(m.From, m.FromLeft), To: peopleOut(m.To, m.ToLeft), Cc: peopleOut(m.Cc, m.CcLeft),
		Date: rfc3339(m.Date), Subject: subjectOut(m.Subject, m.SubjectCut), Unread: m.Unread, Flagged: m.Flagged,
		Kept: isKept(m.Folder, m.Flags), Attachments: []attachmentOut{},
	}
	for _, a := range m.Attachments[:min(len(m.Attachments), maxAttachments)] {
		long := len(a.Name) > maxNameRedacted
		name := redactedOut(firstBytes(a.Name, maxNameRedacted), long, maxName, cutMark)
		o.Attachments = append(o.Attachments, attachmentOut{Name: name, Type: clip(a.Type, maxName), Size: a.Size})
	}
	if n := len(m.Attachments) - maxAttachments; n > 0 {
		o.Attachments = append(o.Attachments, attachmentOut{Name: fmt.Sprintf("%s %d more", cutMark, n)})
	}
	return o
}

type flagArgs struct {
	Folder  string     `json:"folder" jsonschema:"the folder's full name"`
	UIDs    []imap.UID `json:"uids" jsonschema:"the messages, at most 50"`
	Read    *bool      `json:"read,omitempty" jsonschema:"true marks them read, false unread"`
	Flagged *bool      `json:"flagged,omitempty" jsonschema:"true flags them, false unflags them"`
}

func (h *Handler) setFlags(ctx context.Context, s *session, in flagArgs) (any, error) {
	if err := h.checkFolderArgs(in.Folder); err != nil {
		return nil, err
	}
	if len(in.UIDs) == 0 || len(in.UIDs) > maxUIDs {
		return nil, userError("Give between 1 and 50 uids.")
	}
	if in.Read == nil && in.Flagged == nil {
		return nil, userError("Give read, flagged or both.")
	}
	type change struct {
		flag imap.Flag
		on   bool
	}
	var changes []change
	if in.Read != nil {
		changes = append(changes, change{imap.FlagSeen, *in.Read})
	}
	if in.Flagged != nil {
		changes = append(changes, change{imap.FlagFlagged, *in.Flagged})
	}
	var out struct {
		Changed int        `json:"changed"`
		Skipped []imap.UID `json:"skipped,omitempty"`
		Note    string     `json:"note,omitempty"`
	}
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		msgs, err := c.Messages(in.Folder, in.UIDs)
		if err != nil {
			return folderError(err, in.Folder)
		}
		var targets []pbmail.Message
		for _, m := range msgs {
			if ownMessage(m.Flags) {
				out.Skipped = append(out.Skipped, m.UID)
			} else {
				targets = append(targets, m)
			}
		}
		changed := map[imap.UID]bool{}
		for _, ch := range changes {
			var uids []imap.UID
			for _, m := range targets {
				if slices.Contains(m.Flags, ch.flag) != ch.on {
					uids = append(uids, m.UID)
					changed[m.UID] = true
				}
			}
			if len(uids) == 0 {
				continue
			}
			if err := c.SetFlag(in.Folder, uids, ch.flag, ch.on); err != nil {
				return err
			}
		}
		out.Changed = len(changed)
		if len(out.Skipped) > 0 {
			out.Note = msgOwnFolder
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
