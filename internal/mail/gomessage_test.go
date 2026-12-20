package mail

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	gmail "github.com/emersion/go-message/mail"
)

// The parsing below is go-message v0.18.2's mail/header.go, renamed and with isMultibyte inlined
// as utf8.RuneSelf but otherwise as written, with
// the original consumeComment that builds the comment one byte at a time in quadratic time
// (Copyright (c) 2016 emersion, MIT licence; third_party/go-message/LICENSE). The repository
// carries a copy of go-message whose consumeComment runs in linear time
// (third_party/go-message/POSTBOX.md); these tests check that the copy is the one built and
// that it gives the same results.
type refParser struct {
	s string
}

func (p *refParser) len() int {
	return len(p.s)
}

func (p *refParser) empty() bool {
	return p.len() == 0
}

func (p *refParser) peek() byte {
	return p.s[0]
}

func (p *refParser) consume(c byte) bool {
	if p.empty() || p.peek() != c {
		return false
	}
	p.s = p.s[1:]
	return true
}

func (p *refParser) skipSpace() {
	p.s = strings.TrimLeft(p.s, " \t")
}

func (p *refParser) skipCFWS() bool {
	p.skipSpace()

	for {
		if !p.consume('(') {
			break
		}

		if _, ok := p.consumeComment(); !ok {
			return false
		}

		p.skipSpace()
	}

	return true
}

func (p *refParser) consumeComment() (string, bool) {
	// '(' already consumed.
	depth := 1

	var comment string
	for {
		if p.empty() || depth == 0 {
			break
		}

		if p.peek() == '\\' && p.len() > 1 {
			p.s = p.s[1:]
		} else if p.peek() == '(' {
			depth++
		} else if p.peek() == ')' {
			depth--
		}

		if depth > 0 {
			comment += p.s[:1]
		}

		p.s = p.s[1:]
	}

	return comment, depth == 0
}

func (p *refParser) parseAtomText(dot bool) (string, error) {
	i := 0
	for {
		r, size := utf8.DecodeRuneInString(p.s[i:])
		if size == 1 && r == utf8.RuneError {
			return "", fmt.Errorf("mail: invalid UTF-8 in atom-text: %q", p.s)
		} else if size == 0 || !refIsAtext(r, dot) {
			break
		}
		i += size
	}
	if i == 0 {
		return "", errors.New("mail: invalid string")
	}

	var atom string
	atom, p.s = p.s[:i], p.s[i:]
	return atom, nil
}

func refIsAtext(r rune, dot bool) bool {
	switch r {
	case '.':
		return dot
	case '(', ')', '[', ']', ';', '@', '\\', ',':
		return false
	case '<', '>', '"', ':':
		return false
	}
	return refIsVchar(r)
}

func refIsVchar(r rune) bool {
	return '!' <= r && r <= '~' || r >= utf8.RuneSelf
}

func (p *refParser) parseNoFoldLiteral() (string, error) {
	if !p.consume('[') {
		return "", errors.New("mail: missing '[' in no-fold-literal")
	}

	i := 0
	for {
		r, size := utf8.DecodeRuneInString(p.s[i:])
		if size == 1 && r == utf8.RuneError {
			return "", fmt.Errorf("mail: invalid UTF-8 in no-fold-literal: %q", p.s)
		} else if size == 0 || !refIsDtext(r) {
			break
		}
		i += size
	}
	var lit string
	lit, p.s = p.s[:i], p.s[i:]

	if !p.consume(']') {
		return "", errors.New("mail: missing ']' in no-fold-literal")
	}
	return "[" + lit + "]", nil
}

func refIsDtext(r rune) bool {
	switch r {
	case '[', ']', '\\':
		return false
	}
	return refIsVchar(r)
}

func (p *refParser) parseMsgID() (string, error) {
	if !p.skipCFWS() {
		return "", errors.New("mail: malformed parenthetical comment")
	}

	if !p.consume('<') {
		return "", errors.New("mail: missing '<' in msg-id")
	}

	left, err := p.parseAtomText(true)
	if err != nil {
		return "", err
	}

	if !p.consume('@') {
		return "", errors.New("mail: missing '@' in msg-id")
	}

	var right string
	if !p.empty() && p.peek() == '[' {
		right, err = p.parseNoFoldLiteral()
	} else {
		right, err = p.parseAtomText(true)
	}
	if err != nil {
		return "", err
	}

	if !p.consume('>') {
		return "", errors.New("mail: missing '>' in msg-id")
	}

	if !p.skipCFWS() {
		return "", errors.New("mail: malformed parenthetical comment")
	}

	return left + "@" + right, nil
}

// refMessageID and refMsgIDList are Header.MessageID and Header.MsgIDList over the reference
// parser, given the field's value as Header.Get returns it.
func refMessageID(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	p := refParser{v}
	return p.parseMsgID()
}

func refMsgIDList(v string) ([]string, error) {
	if v == "" {
		return nil, nil
	}
	p := refParser{v}
	var l []string
	for !p.empty() {
		msgID, err := p.parseMsgID()
		if err != nil {
			return l, err
		}
		l = append(l, msgID)
	}
	return l, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// checkMsgIDParse fails when the library's MessageID or MsgIDList differs from the reference
// for value v, in the ids, the list or the error.
func checkMsgIDParse(t *testing.T, v string) {
	t.Helper()
	var h gmail.Header
	h.Set("Message-Id", v)
	h.Set("In-Reply-To", v)
	v = h.Get("Message-Id") // as the library stores it
	id, err := h.MessageID()
	if rid, rerr := refMessageID(v); id != rid || errText(err) != errText(rerr) {
		t.Errorf("MessageID(%q) = %q, %v; reference %q, %v", v, id, err, rid, rerr)
	}
	list, err := h.MsgIDList("In-Reply-To")
	if rlist, rerr := refMsgIDList(v); !slices.Equal(list, rlist) || errText(err) != errText(rerr) {
		t.Errorf("MsgIDList(%q) = %q, %v; reference %q, %v", v, list, err, rlist, rerr)
	}
}

var msgIDParseSeeds = []string{
	"<a@b.example>",
	"<a@b.example> (comment)",
	"(c) <a@b.example> (d)",
	"<a@b.example> (unclosed",
	"<a@b.example> ((nested) (twice))",
	"<a@b.example> (a \\) b \\( c \\\\)",
	"<a@b.example> (ends in \\",
	"<a@b.example> (\\",
	"(",
	")",
	"<a@b.example> <c@d.example> (x) <e@[1.2.3.4]>",
	"<a@[lit]> (x)",
	"<a@b.example>> trailing",
	"<a.b@c> \t (x)\t<d@e>",
	"<\xff@b>",
	"(\xff) <a@b>",
	"<a@b> (\xe3\x80\x80)",
	"<a@b> ()",
	"<a@b> (())",
	"<a@b> ) <c@d>",
	"",
	"   ",
	"no brackets@all",
}

// The library's MessageID and MsgIDList give what go-message v0.18.2 gives, on the seeds and on
// 20,000 generated values.
func TestMsgIDParseMatchesUpstream(t *testing.T) {
	for _, v := range msgIDParseSeeds {
		checkMsgIDParse(t, v)
	}
	pieces := []string{"<", ">", "@", "(", ")", "\\", " ", "\t", "a", "b.example", "[", "]", ".", "x y",
		"<a@b.example>", "(c)", "\\(", "\\)", "\xff", "é", ",", ";", "\"", ":"}
	r := rand.New(rand.NewPCG(17, 19))
	for range 20_000 {
		var b strings.Builder
		for range 1 + r.IntN(20) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		checkMsgIDParse(t, b.String())
	}
}

func FuzzMsgIDParse(f *testing.F) {
	for _, v := range msgIDParseSeeds {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if len(v) > 8<<10 { // the reference takes time in the square of a comment's length
			return
		}
		checkMsgIDParse(t, v)
	})
}

// A Message-ID with a comment of 480 KiB, and the fields of ten attached messages each carrying
// a 60 KiB comment in Message-ID and In-Reply-To, parse in time linear in their length.
// go-message v0.18.2 takes some 9 s for the first and 1 s for each 60 KiB field.
func TestMsgIDParseCost(t *testing.T) {
	long := "<a@b.example> (" + strings.Repeat("a", 480<<10) + ")"
	nested := strings.Repeat("(", 240<<10) + strings.Repeat(")", 240<<10) + " <a@b.example>"
	slashes := "<a@b.example> (" + strings.Repeat(`\`, 480<<10) + ")"
	att := func(n int) string { return fmt.Sprintf("<inner%d@example.org> (%s)", n, strings.Repeat("c", 60<<10)) }
	start := time.Now()
	for _, v := range []string{long, nested, slashes} {
		var h gmail.Header
		h.Set("Message-Id", v)
		if _, err := h.MessageID(); err != nil {
			t.Fatal(err)
		}
	}
	for n := range 10 {
		var h gmail.Header
		h.Set("Message-Id", att(n))
		h.Set("In-Reply-To", strings.Replace(att(n), "inner", "p", 1))
		if _, err := h.MessageID(); err != nil {
			t.Fatal(err)
		}
		if _, err := h.MsgIDList("In-Reply-To"); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("parsing took %v", took)
	}
}
