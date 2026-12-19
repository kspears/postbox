package mailmcp

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// redact masks secrets in mail text before it leaves the server: one-time codes, card numbers,
// US social security numbers, long account-style numbers, and the tokens links carry. It is best
// effort, meant to catch what a person would not want sent to a model by accident; the owner
// still reads the original in their mail app. It applies to what the model reads only: the
// mailbox, the log and drafts keep the original text.
func redact(s string) string {
	if s == "" {
		return s
	}
	s = redactLinks(s)
	s, dates := setDatesAside(s)
	s = reSSN.ReplaceAllString(s, "[ssn]")
	s = reDigits.ReplaceAllStringFunc(s, redactNumber)
	s = redactCodes(s)
	return putDatesBack(s, dates)
}

// datePlaceholder stands in for a date while the number and code rules run. It has no digits,
// so a date cannot join the numbers around it into one long run.
const datePlaceholder = "\uE000"

// setDatesAside replaces each date, and the time after it, with datePlaceholder, returning the
// dates in order. Text that already holds the placeholder is left as it is, and so is a date
// that a dash joins to more digits ("5544-2012-01-15-9876"), which is likely part of a longer
// number. Dates are safe to set aside because a four-digit year and a colon close them off
// from any longer number; a phone or ZIP+4 code is not set aside the same way, as its pattern
// also matches the front of a longer account number.
func setDatesAside(s string) (string, []string) {
	if strings.Contains(s, datePlaceholder) {
		return s, nil
	}
	var b strings.Builder
	var dates []string
	last := 0
	for _, m := range reDate.FindAllStringIndex(s, -1) {
		if joinedBefore(s[:m[0]]) || joinedAfter(s[m[1]:]) {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(datePlaceholder)
		dates = append(dates, s[m[0]:m[1]])
		last = m[1]
	}
	if dates == nil {
		return s, nil
	}
	b.WriteString(s[last:])
	return b.String(), dates
}

// joinedBefore reports whether s ends in a digit and a dash; joinedAfter, whether s starts
// with a dash and a digit.
func joinedBefore(s string) bool {
	n := len(s)
	return n >= 2 && s[n-1] == '-' && isDigit(s[n-2])
}

func joinedAfter(s string) bool {
	return len(s) >= 2 && s[0] == '-' && isDigit(s[1])
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// putDatesBack undoes setDatesAside. No rule in between writes the placeholder, so each one
// it finds is a date set aside.
func putDatesBack(s string, dates []string) string {
	if len(dates) == 0 {
		return s
	}
	parts := strings.Split(s, datePlaceholder)
	var b strings.Builder
	for i, p := range parts {
		if i > 0 && i <= len(dates) {
			b.WriteString(dates[i-1])
		}
		b.WriteString(p)
	}
	return b.String()
}

var (
	// reURL finds a link, as origin/main did: it ends at white space, "<", ">", a quote, a
	// parenthesis or a bracket (redactLinks runs a query on past the last four).
	reURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'()\[\]]+`)
	reSSN = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	// reDate finds a date with a four-digit year, written year first (2026-12-11) or day or month
	// first (11-12-2026), and the time after it, if any (07:15, 7:15:37.123).
	reDate = regexp.MustCompile(`\b(?:` + year + `-` + month + `-` + day + `|` + day + `-` + day + `-` + year + `)` +
		`(?:[\p{Zs}T](?:[01]?\d|2[0-4]):[0-5]\d(?::[0-5]\d(?:\.\d+)?)?)?\b`)
	// reDigits finds runs of digits, single spaces or dashes between them allowed, that could be
	// a card or an account number. A space is any Unicode space separator (\p{Zs}), such as a
	// no-break space, in this rule and the code and not-a-secret rules.
	reDigits = regexp.MustCompile(`\b\d(?:[\p{Zs}-]?\d){8,22}\b`)
	// reCode finds a short number that could be a one-time code: 4 to 8 digits, or two groups of
	// 3 or 4 digits split by a space or a dash.
	reCode = regexp.MustCompile(`\b(?:\d{4,8}|\d{3,4}[\p{Zs}-]\d{3,4})\b`)
	// reNotSecret finds written forms of numbers that are not secrets: a North American phone
	// number with separators, the area code in parentheses or not; a ZIP+4 code; and an amount,
	// led by a currency sign or written with thousands or one or two decimals. Codes joined by
	// a comma or a dot ("12345678,23456789") are none of these.
	reNotSecret = regexp.MustCompile(notSecret)
	// reNotSecretAll matches a whole string that reNotSecret would find.
	reNotSecretAll = regexp.MustCompile(`^(?:` + notSecret + `)$`)
	// reCodeWord finds a word that names a one-time code.
	reCodeWord = regexp.MustCompile(`(?i)\b(?:code|codes|otp|passcode|pin|verification|verify|one[- ]time|2fa|mfa|two[- ]factor|security|sign[- ]in|login|log[- ]in|authenticat\w*)\b`)
)

// The parts of reDate. A year is one isYear keeps; a day-first date may put the month first.
const (
	year  = `(?:19|20)\d{2}`
	month = `(?:0?[1-9]|1[0-2])`
	day   = `(?:0?[1-9]|[12]\d|3[01])`
)

const notSecret = `(?:\b(?:1[\p{Zs}.-])?\d{3}[\p{Zs}.-]|\(\d{3}\)\p{Zs}?)\d{3}[\p{Zs}.-]\d{4}\b` +
	`|\b\d{5}-\d{4}\b` +
	`|[$€£¥]\d+(?:,\d{3})*(?:\.\d{1,2})?\b` +
	`|\b\d{1,3}(?:,\d{3})+(?:\.\d{1,2})?\b` +
	`|\b\d+\.\d{1,2}\b`

// codeWindow is how many characters either side of a short number a code word may stand.
const codeWindow = 40

// redactCodes masks short numbers that stand near a code word, such as "Your code is 123456"
// or "482 913 is your verification code". Phone numbers, ZIP+4 codes and amounts stay.
//
// The code words, kept numbers and short numbers are each found in order and do not overlap,
// so one pass over all three decides every number: the work grows with the text's length.
func redactCodes(s string) string {
	words := reCodeWord.FindAllStringIndex(s, -1)
	if len(words) == 0 {
		return s
	}
	keep := reNotSecret.FindAllStringIndex(s, -1)
	var b strings.Builder
	last := 0
	for _, m := range reCode.FindAllStringIndex(s, -1) {
		// Words ending too far before this number end too far before every later one.
		for len(words) > 0 && words[0][1] < m[0]-codeWindow {
			words = words[1:]
		}
		for len(keep) > 0 && keep[0][1] <= m[0] {
			keep = keep[1:]
		}
		near := len(words) > 0 && words[0][0] <= m[1]+codeWindow
		kept := len(keep) > 0 && keep[0][0] < m[1]
		if !near || kept || isYear(s[m[0]:m[1]]) || strings.HasSuffix(s[:m[0]], "••") {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString("[code]")
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// isYear reports whether v is a plausible year, which "valid until 2027" should keep.
func isYear(v string) bool {
	return len(v) == 4 && (strings.HasPrefix(v, "19") || strings.HasPrefix(v, "20"))
}

// redactNumber masks a long number: a card number when it passes the Luhn check, otherwise any
// number of 9 digits or more, keeping the last 4 so a person can still tell accounts apart.
func redactNumber(v string) string {
	digits := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, v)
	if reNotSecretAll.MatchString(v) {
		return v
	}
	last4 := digits[len(digits)-4:]
	if len(digits) >= 13 && len(digits) <= 19 && luhn(digits) {
		return "[card ••" + last4 + "]"
	}
	if len(digits) >= 9 {
		return "[number ••" + last4 + "]"
	}
	return v
}

func luhn(digits string) bool {
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// redactLinks redacts the links in s: each match of reURL as redactURL does, and a link's
// query or fragment runs on to the next white space, "<" or ">", through any bracket,
// parenthesis or quote, and is hidden whole ("?user[token]=…"); a closing bracket, parenthesis
// or quote it does not open, and sentence punctuation, at its very end are given back to the
// text. When a bracket, parenthesis or quote ended the match before the first "?" or "#" of
// that run ("…/a(1)?token=…"), the match is redacted as it is alone, the text up to the "?" or
// "#" stays as it is, and the rest is hidden as a query, unless another link starts first.
func redactLinks(s string) string {
	var b strings.Builder
	last := 0
	matches := reURL.FindAllStringIndex(s, -1)
	for n, m := range matches {
		if m[0] < last {
			continue // inside the query of the link before
		}
		b.WriteString(s[last:m[0]])
		match := s[m[0]:m[1]]
		end := len(s) // where the run of the link's characters ends
		if i := strings.IndexAny(s[m[0]:], " \t\n\f\r<>"); i >= 0 {
			end = m[0] + i
		}
		last = m[1]
		q := strings.IndexAny(s[m[0]:end], "?#")
		if q < 0 || q > len(match) && n+1 < len(matches) && matches[n+1][0] < m[0]+q {
			b.WriteString(redactURL(match))
			continue
		}
		query, trail := splitTrail(s[m[0]+q : end])
		if query == "" { // the "?" ends a sentence, and what follows it is not the link's
			b.WriteString(redactURL(match) + s[m[1]:end])
			last = end
			continue
		}
		if q >= len(match) {
			b.WriteString(redactURL(match) + s[m[1]:m[0]+q])
		} else {
			b.WriteString(redactLink(match[:q]))
		}
		b.WriteString("?[…]" + trail)
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// redactURL drops a link's query and fragment, where sign-in, reset and tracking tokens live,
// and masks path segments that look like tokens. The scheme, host and the rest of the path stay,
// so the link still says where it goes. A further http:// or https:// in it is a link joined
// on with nothing between ("a.test/x,https://user:pw@b.test/y"): that link's user name and
// password are masked too.
func redactURL(u string) string {
	// Trailing punctuation belongs to the sentence, not the link.
	trail := ""
	for len(u) > 0 && strings.ContainsRune(".,;:!?", rune(u[len(u)-1])) {
		trail = u[len(u)-1:] + trail
		u = u[:len(u)-1]
	}
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		return redactLink(u[:i]) + "?[…]" + trail
	}
	return redactLink(u) + trail
}

// redactLink is redactURL for a link with no query or fragment and nothing after it.
func redactLink(u string) string {
	scheme, rest, _ := strings.Cut(u, "://")
	host, path, hasPath := strings.Cut(rest, "/")
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = "[…]" + host[i:] // a user name and password
	}
	if hasPath {
		segs := strings.Split(path, "/")
		for i, seg := range segs {
			before := host
			if i >= 2 {
				before = segs[i-2]
			}
			// Before a query, a segment's trailing punctuation may be the sentence's
			// ("…/Tok3n.?"), as redactURL takes it, or the token's.
			word := strings.TrimRight(seg, ".,;:!?")
			switch {
			case looksLikeToken(seg):
				segs[i] = "[token]"
			case looksLikeToken(word):
				segs[i] = "[token]" + seg[len(word):]
			case i >= 1 && segs[i-1] == "" && endsInScheme(before):
				if j := strings.LastIndexByte(seg, '@'); j >= 0 {
					segs[i] = "[…]" + seg[j:] // a joined link's user name and password
				}
			}
		}
		path = "/" + strings.Join(segs, "/")
	}
	return scheme + "://" + host + path
}

// endsInScheme reports whether s ends in "http:" or "https:", in any case: the "//" after it
// starts a link's authority.
func endsInScheme(s string) bool {
	s = strings.ToLower(s)
	return strings.HasSuffix(s, "http:") || strings.HasSuffix(s, "https:")
}

// splitTrail splits off the end of a query that belongs to the sentence, not the link:
// trailing punctuation, and a closing bracket, parenthesis or quote the query does not open.
func splitTrail(u string) (link, trail string) {
	var count [256]int
	for i := range len(u) {
		count[u[i]]++
	}
	end := len(u)
	for ; end > 0; end-- {
		c := u[end-1]
		unopened := c == ')' && count['('] < count[')'] || c == ']' && count['['] < count[']'] ||
			(c == '\'' || c == '"') && count[c]%2 == 1
		if !unopened && !strings.ContainsRune(".,;:!?", rune(c)) {
			break
		}
		count[c]--
	}
	return u[:end], u[end:]
}

// looksLikeToken reports whether a path segment is long and either mixes letters with digits or,
// with no separators in it, mixes upper and lower case throughout, as random tokens do and
// words, slugs and most CamelCase titles do not.
func looksLikeToken(seg string) bool {
	if utf8.RuneCountInString(seg) < 20 {
		return false
	}
	separated := strings.ContainsAny(seg, "-_.~")
	var upper, lower, digits int
	for _, r := range seg {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case unicode.IsUpper(r):
			upper++
		case unicode.IsLetter(r):
			lower++
		}
	}
	letters := upper + lower
	return letters > 0 && (digits >= 3 || !separated && upper*4 >= letters && lower*4 >= letters)
}
