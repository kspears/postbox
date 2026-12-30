package mail

import (
	"bufio"
	"bytes"
	"io"
	"net/textproto"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
)

// FolderState is what the mail server reports about a folder when it is selected.
type FolderState struct {
	UIDValidity uint32
	// CanDelete is false when \Deleted is not among the folder's permanent flags: the login
	// may not remove mail from it, and a move out of it would be refused.
	CanDelete bool
	// CanTag is false when the folder cannot keep new keywords.
	CanTag bool
}

// FolderState selects folder and reports its state.
func (c *Conn) FolderState(folder string) (FolderState, error) {
	data, err := c.Client.Select(folder, nil).Wait()
	if err != nil {
		return FolderState{}, err
	}
	return FolderState{
		UIDValidity: data.UIDValidity,
		CanDelete:   slices.Contains(data.PermanentFlags, imap.FlagDeleted),
		CanTag:      slices.Contains(data.PermanentFlags, imap.FlagWildcard),
	}, nil
}

// WithFlag returns the UIDs in folder carrying flag whose internal date falls on or after
// since's day and before until's day, as the mail server counts days. A zero time leaves that
// end open.
func (c *Conn) WithFlag(folder string, flag imap.Flag, since, until time.Time) ([]imap.UID, error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	data, err := c.Client.UIDSearch(&imap.SearchCriteria{Flag: []imap.Flag{flag}, Since: since, Before: until}, nil).Wait()
	if err != nil {
		return nil, err
	}
	return data.AllUIDs(), nil
}

// Find returns the UIDs in folder that match criteria, leaving out messages marked \Deleted: a
// mail app that copies and expunges has moved those already. The mail server compares dates by whole
// days in its own time zone, so a caller that needs an exact time leaves a day either side and
// checks Dated.
func (c *Conn) Find(folder string, criteria *imap.SearchCriteria) ([]imap.UID, error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	live := *criteria
	live.NotFlag = append(slices.Clone(criteria.NotFlag), imap.FlagDeleted)
	data, err := c.Client.UIDSearch(&live, nil).Wait()
	if err != nil {
		return nil, err
	}
	return data.AllUIDs(), nil
}

// Texts returns the undecoded body text of each of uids in folder, without marking them read.
// A UID that is gone is left out.
func (c *Conn) Texts(folder string, uids []imap.UID) (map[imap.UID][]byte, error) {
	out := map[imap.UID][]byte{}
	if len(uids) == 0 {
		return out, nil
	}
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	text := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierText, Peek: true}
	msgs, err := c.Client.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{text}}).Collect()
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		out[m.UID] = m.FindBodySection(text)
	}
	return out, nil
}

// AppendMessage stores msg in folder with flags and the given internal date, and returns its
// UID and the folder's UID validity. The mail server must report the UID (UIDPLUS).
func (c *Conn) AppendMessage(folder string, msg []byte, flags []imap.Flag, date time.Time) (imap.UID, uint32, error) {
	cmd := c.Append(folder, int64(len(msg)), &imap.AppendOptions{Flags: flags, Time: date})
	if _, err := io.Copy(cmd, bytes.NewReader(msg)); err != nil {
		cmd.Close()
		return 0, 0, err
	}
	if err := cmd.Close(); err != nil {
		return 0, 0, err
	}
	data, err := cmd.Wait()
	if err != nil {
		return 0, 0, err
	}
	return data.UID, data.UIDValidity, nil
}

// EnsureFolder creates the folder name unless it exists, and subscribes to it unless
// it is subscribed. An existing folder is subscribed too, so one made before a subscribe went
// through still shows in mail apps that list subscribed folders only. A name listed only as the
// parent of a subfolder (\NonExistent or \Noselect) does not exist, and is created.
func (c *Conn) EnsureFolder(name string) error {
	list, err := c.Client.List("", name, &imap.ListOptions{ReturnSubscribed: true}).Collect()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(d *imap.ListData) bool { return d.Mailbox == name })
	exists := i >= 0 && !slices.ContainsFunc(list[i].Attrs, func(a imap.MailboxAttr) bool {
		return a == imap.MailboxAttrNonExistent || a == imap.MailboxAttrNoSelect
	})
	if exists {
		if slices.Contains(list[i].Attrs, imap.MailboxAttrSubscribed) {
			return nil
		}
		return c.Client.Subscribe(name).Wait()
	}
	if err := c.Client.Create(name, nil).Wait(); err != nil && !isAlreadyExists(err) {
		return err
	}
	return c.Client.Subscribe(name).Wait()
}

// FolderTree lists the folders, without their counts, and the hierarchy delimiter.
func (c *Conn) FolderTree() ([]Folder, string, error) {
	return c.folderTree()
}

// Dated returns the internal date of each of uids in folder. A UID that is gone is left out.
func (c *Conn) Dated(folder string, uids []imap.UID) (map[imap.UID]time.Time, error) {
	out := map[imap.UID]time.Time{}
	if len(uids) == 0 {
		return out, nil
	}
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	msgs, err := c.Client.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		out[m.UID] = m.InternalDate
	}
	return out, nil
}

// Headers returns the named header fields of each of uids in folder, in the order the message
// gives them, without marking anything read. A UID that is gone is left out, and so is one whose
// header is longer than maxFilteredHeader (see headlines), or whose fields named pass
// maxEnvelopeBytes: a field past the cut, a second List-Unsubscribe say, would go unseen. So is
// one whose fields do not parse.
func (c *Conn) Headers(folder string, uids []imap.UID, names ...string) (map[imap.UID]textproto.MIMEHeader, error) {
	out := map[imap.UID]textproto.MIMEHeader{}
	if len(uids) == 0 {
		return out, nil
	}
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	err := c.fields(uids, names, func(uid imap.UID, h textproto.MIMEHeader) { out[uid] = h })
	if err != nil {
		return nil, err
	}
	return out, nil
}

// fields reads the named header fields of uids in the open folder as Headers describes, and
// calls each for every message that gives them. The messages are read in batches of at most
// maxBatch messages and envelopeBudget bytes of fields, each a message's header length up to
// maxEnvelopeBytes, under that much of headerReading's weight, so thousands of messages never
// have their fields held at once.
func (c *Conn) fields(uids []imap.UID, names []string, each func(imap.UID, textproto.MIMEHeader)) error {
	uids = slices.Compact(slices.Sorted(slices.Values(uids)))
	stamps, err := c.stamps(uids, true)
	if err != nil {
		return err
	}
	var safe []imap.UID
	for _, uid := range uids {
		if s, ok := stamps[uid]; ok && s.header <= maxFilteredHeader {
			safe = append(safe, uid)
		}
	}
	cost := func(uid imap.UID) int64 { return min(stamps[uid].header, maxEnvelopeBytes) }
	var batch []imap.UID
	var weight int64
	for i, uid := range safe {
		batch = append(batch, uid)
		weight += cost(uid)
		if i+1 < len(safe) && len(batch) < maxBatch && weight+cost(safe[i+1]) <= envelopeBudget {
			continue
		}
		if err := c.fieldBatch(batch, weight, names, each); err != nil {
			return err
		}
		batch, weight = batch[:0], 0
	}
	return nil
}

// fieldBatch reads the named fields of one batch, weight bytes of header reading, for fields.
func (c *Conn) fieldBatch(batch []imap.UID, weight int64, names []string, each func(imap.UID, textproto.MIMEHeader)) error {
	release, err := c.weigh(weight)
	if err != nil {
		return err
	}
	defer release()
	section := headerPart(0, maxEnvelopeBytes, names...)
	msgs, err := c.Client.Fetch(imap.UIDSetNum(batch...), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return err
	}
	for _, m := range msgs {
		raw := m.FindBodySection(section)
		if len(raw) >= maxEnvelopeBytes {
			continue
		}
		// A parse error leaves no fields: the parser stops at a malformed line and gives the
		// fields above it, which may be forged with the sender's own below.
		h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw))).ReadMIMEHeader()
		if err != nil {
			continue
		}
		each(m.UID, h)
	}
	return nil
}
