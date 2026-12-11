package mailmcp

import (
	"regexp"
	"slices"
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
	s = reURL.ReplaceAllStringFunc(s, redactURL)
	s = reSSN.ReplaceAllString(s, "[ssn]")
	s = reDigits.ReplaceAllStringFunc(s, redactNumber)
	s = redactCodes(s)
	return s
}

var (
	reURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'()\[\]]+`)
	reSSN = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	// reDigits finds runs of digits, single spaces or dashes between them allowed, that could be
	// a card or an account number.
	reDigits = regexp.MustCompile(`\b\d(?:[ -]?\d){8,22}\b`)
	// reCode finds a short number that could be a one-time code: 4 to 8 digits, or two groups of
	// 3 or 4 digits split by a space or a dash.
	reCode = regexp.MustCompile(`\b(?:\d{4,8}|\d{3,4}[ -]\d{3,4})\b`)
	// reNotSecret finds written forms of numbers that are not secrets: a North American phone
	// number with separators, the area code in parentheses or not; a ZIP+4 code; an amount, led
	// by a currency sign or written with thousands or one or two decimals; and an ISO date, with
	// the hour when one follows ("2026-12-11 07:15", whose digits run together into ten). Codes
	// joined by a comma or a dot ("12345678,23456789") are none of these.
	reNotSecret = regexp.MustCompile(notSecret)
	// reNotSecretAll matches a whole string that reNotSecret would find.
	reNotSecretAll = regexp.MustCompile(`^(?:` + notSecret + `)$`)
	// reCodeWord finds a word that names a one-time code.
	reCodeWord = regexp.MustCompile(`(?i)\b(?:code|codes|otp|passcode|pin|verification|verify|one[- ]time|2fa|mfa|two[- ]factor|security|sign[- ]in|login|log[- ]in|authenticat\w*)\b`)
)

const notSecret = `(?:\b(?:1[ .-])?\d{3}[ .-]|\(\d{3}\) ?)\d{3}[ .-]\d{4}\b` +
	`|\b\d{5}-\d{4}\b` +
	`|[$€£¥]\d+(?:,\d{3})*(?:\.\d{1,2})?\b` +
	`|\b\d{1,3}(?:,\d{3})+(?:\.\d{1,2})?\b` +
	`|\b\d+\.\d{1,2}\b` +
	`|\b(?:19|20)\d{2}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])(?:[ T](?:[01]\d|2[0-3]))?\b`

// codeWindow is how many characters either side of a short number a code word may stand.
const codeWindow = 40

// redactCodes masks short numbers that stand near a code word, such as "Your code is 123456"
// or "482 913 is your verification code". Phone numbers, ZIP+4 codes and amounts stay.
func redactCodes(s string) string {
	words := reCodeWord.FindAllStringIndex(s, -1)
	if len(words) == 0 {
		return s
	}
	near := func(start, end int) bool {
		for _, w := range words {
			if w[1] >= start-codeWindow && w[0] <= end+codeWindow {
				return true
			}
		}
		return false
	}
	keep := reNotSecret.FindAllStringIndex(s, -1)
	var b strings.Builder
	last := 0
	for _, m := range reCode.FindAllStringIndex(s, -1) {
		overlaps := func(k []int) bool { return k[0] < m[1] && k[1] > m[0] }
		if !near(m[0], m[1]) || slices.ContainsFunc(keep, overlaps) ||
			isYear(s[m[0]:m[1]]) || strings.HasSuffix(s[:m[0]], "••") {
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

// redactURL drops a link's query and fragment, where sign-in, reset and tracking tokens live,
// and masks path segments that look like tokens. The scheme, host and the rest of the path stay,
// so the link still says where it goes.
func redactURL(u string) string {
	// Trailing punctuation belongs to the sentence, not the link.
	trail := ""
	for len(u) > 0 && strings.ContainsRune(".,;:!?", rune(u[len(u)-1])) {
		trail = u[len(u)-1:] + trail
		u = u[:len(u)-1]
	}
	cut := false
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u, cut = u[:i], true
	}
	scheme, rest, _ := strings.Cut(u, "://")
	host, path, hasPath := strings.Cut(rest, "/")
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = "[…]" + host[i:] // a user name and password
	}
	if hasPath {
		segs := strings.Split(path, "/")
		for i, seg := range segs {
			if looksLikeToken(seg) {
				segs[i] = "[token]"
			}
		}
		path = "/" + strings.Join(segs, "/")
	}
	out := scheme + "://" + host + path
	if cut {
		out += "?[…]"
	}
	return out + trail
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
