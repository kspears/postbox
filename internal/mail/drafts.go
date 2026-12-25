package mail

import (
	"bufio"
	"bytes"
	"errors"
	"net/textproto"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
)

// Raw returns a whole message as the server stores it.
func (c *Conn) Raw(folder string, uid imap.UID) ([]byte, error) {
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return nil, err
	}
	whole := &imap.FetchItemBodySection{Peek: true}
	bufs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{whole}}).Collect()
	if err != nil {
		return nil, err
	}
	if len(bufs) == 0 {
		return nil, ErrNotFound
	}
	return bufs[0].FindBodySection(whole), nil
}

// Part returns one decoded part of a message, for a forwarded attachment.
func (c *Conn) Part(folder string, uid imap.UID, part string) ([]byte, error) {
	var buf bytes.Buffer
	err := c.Attachment(folder, uid, part, func(Attachment) {}, &buf)
	return buf.Bytes(), err
}

// SaveDraft stores msg in the Drafts folder and removes the copy it replaces (replace, when not
// 0). It returns the folder and the new copy's UID.
func (c *Conn) SaveDraft(msg []byte, replace imap.UID) (string, imap.UID, error) {
	drafts, err := c.RoleFolder(RoleDrafts)
	if err != nil {
		return "", 0, err
	}
	uid, err := c.appendMessage(drafts, msg, []imap.Flag{imap.FlagDraft, imap.FlagSeen})
	if err != nil {
		return "", 0, err
	}
	return drafts, uid, c.removeReplaced(drafts, uid, replace)
}

// FindDraft looks in the Drafts folder for the copy a save stored under id, the part of its
// Message-ID before the @, in place of replace (0 for none). When it is there, FindDraft removes
// replace, as that save may not have, and returns the folder and the copy's UID; otherwise the
// UID is 0 and replace stays.
//
// It reads the Message-IDs of the drafts stored after replace rather than searching for one: a
// search goes through Dovecot's full-text index, which can miss a message.
func (c *Conn) FindDraft(id string, replace imap.UID) (string, imap.UID, error) {
	drafts, err := c.RoleFolder(RoleDrafts)
	if err != nil {
		return "", 0, err
	}
	if _, err := c.Client.Select(drafts, nil).Wait(); err != nil {
		return "", 0, err
	}
	field := &imap.FetchItemBodySection{
		Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"Message-ID"}, Peek: true,
		Partial: &imap.SectionPartial{Size: 1000},
	}
	later := imap.UIDSet{{Start: replace + 1}} // to the last
	bufs, err := c.Fetch(later, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{field}}).Collect()
	if err != nil {
		return "", 0, err
	}
	var uid imap.UID
	for _, buf := range bufs {
		if bytes.Contains(buf.FindBodySection(field), []byte("<"+id+"@")) {
			uid = max(uid, buf.UID)
		}
	}
	if uid == 0 {
		return drafts, 0, nil
	}
	return drafts, uid, c.removeReplaced(drafts, uid, replace)
}

// removeReplaced removes the draft that the copy at uid was saved in place of, if any.
func (c *Conn) removeReplaced(drafts string, uid, replace imap.UID) error {
	if replace == 0 || replace == uid {
		return nil
	}
	return c.remove(drafts, []imap.UID{replace})
}

// DiscardDraft deletes a draft for good. folder is the Drafts folder ("" to look it up).
func (c *Conn) DiscardDraft(folder string, uid imap.UID) error {
	if folder == "" {
		var err error
		if folder, err = c.RoleFolder(RoleDrafts); err != nil {
			return err
		}
	}
	return c.remove(folder, []imap.UID{uid})
}

// FileSent puts a copy of a sent message in the Sent folder, marked read.
func (c *Conn) FileSent(msg []byte) error {
	sent, err := c.RoleFolder(RoleSent)
	if err != nil {
		return err
	}
	_, err = c.appendMessage(sent, msg, []imap.Flag{imap.FlagSeen})
	return err
}

func (c *Conn) appendMessage(folder string, msg []byte, flags []imap.Flag) (imap.UID, error) {
	uid, _, err := c.AppendMessage(folder, msg, flags, time.Now())
	if err != nil || uid != 0 {
		return uid, err
	}
	// Without UIDPLUS the server does not say where the message went; find it by Message-ID.
	return c.findByMessageID(folder, msg)
}

func (c *Conn) findByMessageID(folder string, msg []byte) (imap.UID, error) {
	header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(msg))).ReadMIMEHeader()
	id := header.Get("Message-Id")
	if err != nil || id == "" {
		return 0, errors.New("the server did not say where it saved the message")
	}
	if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
		return 0, err
	}
	found, err := c.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: id}}}, nil).Wait()
	if err != nil {
		return 0, err
	}
	uids := found.AllUIDs()
	if len(uids) == 0 {
		return 0, ErrNotFound
	}
	return slices.Max(uids), nil
}
