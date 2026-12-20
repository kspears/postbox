package mail

import (
	"strings"
	"unicode/utf8"
)

// readMessageID and readMsgIDList read a Message-ID and an In-Reply-To or References value as
// go-message v0.18.2's Header.MessageID and Header.MsgIDList do, and give the same results, in
// time linear in the value, on the header fields Postbox reads itself. They were written while
// go-message still built each comment a byte at a time, in the square of its length; the
// repository's copy of go-message is now linear too (third_party/go-message/POSTBOX.md), and
// these stay so that the fields' reading does not depend on that patch. A comment is skipped;
// the rest follows go-message's parser step by step.

// readMessageID is the message identifier of v, without angle brackets, or "" when v does not
// hold one.
func readMessageID(v string) string {
	id, _, ok := parseMsgID(v)
	if !ok {
		return ""
	}
	return id
}

// readMsgIDList is the list of message identifiers in v, up to the first malformed one.
func readMsgIDList(v string) []string {
	var l []string
	for v != "" {
		id, rest, ok := parseMsgID(v)
		if !ok {
			return l
		}
		l = append(l, id)
		v = rest
	}
	return l
}

// parseMsgID reads one msg-id with the CFWS around it from the start of s.
func parseMsgID(s string) (id, rest string, ok bool) {
	if s, ok = skipCFWS(s); !ok || !strings.HasPrefix(s, "<") {
		return "", "", false
	}
	left, s, ok := atomText(s[1:])
	if !ok || !strings.HasPrefix(s, "@") {
		return "", "", false
	}
	s = s[1:]
	var right string
	if strings.HasPrefix(s, "[") {
		right, s, ok = noFoldLiteral(s)
	} else {
		right, s, ok = atomText(s)
	}
	if !ok || !strings.HasPrefix(s, ">") {
		return "", "", false
	}
	if s, ok = skipCFWS(s[1:]); !ok {
		return "", "", false
	}
	return left + "@" + right, s, true
}

// skipCFWS skips spaces, tabs and comments; ok is false for a comment left open.
func skipCFWS(s string) (string, bool) {
	s = strings.TrimLeft(s, " \t")
	for strings.HasPrefix(s, "(") {
		s = s[1:]
		depth := 1
		for s != "" && depth > 0 {
			switch {
			case s[0] == '\\' && len(s) > 1:
				s = s[1:]
			case s[0] == '(':
				depth++
			case s[0] == ')':
				depth--
			}
			s = s[1:]
		}
		if depth > 0 {
			return s, false
		}
		s = strings.TrimLeft(s, " \t")
	}
	return s, true
}

// atomText reads a dot-atom-text from the start of s.
func atomText(s string) (atom, rest string, ok bool) {
	i := 0
	for {
		r, size := utf8.DecodeRuneInString(s[i:])
		if size == 1 && r == utf8.RuneError {
			return "", "", false
		}
		if size == 0 || !isAtext(r) {
			break
		}
		i += size
	}
	if i == 0 {
		return "", "", false
	}
	return s[:i], s[i:], true
}

func isAtext(r rune) bool {
	switch r {
	case '(', ')', '[', ']', ';', '@', '\\', ',', '<', '>', '"', ':':
		return false
	}
	return '!' <= r && r <= '~' || r >= utf8.RuneSelf
}

// noFoldLiteral reads a "[…]" domain literal from the start of s.
func noFoldLiteral(s string) (lit, rest string, ok bool) {
	i := 1
	for {
		r, size := utf8.DecodeRuneInString(s[i:])
		if size == 1 && r == utf8.RuneError {
			return "", "", false
		}
		if size == 0 || r == '[' || r == ']' || r == '\\' || !('!' <= r && r <= '~' || r >= utf8.RuneSelf) {
			break
		}
		i += size
	}
	if !strings.HasPrefix(s[i:], "]") {
		return "", "", false
	}
	return s[:i+1], s[i+1:], true
}
