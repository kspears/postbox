package mailmcp

// This file is redact.go as it was before redact was split into steps (#48), word for
// word but for its names, each led by "main" (redact is mainRedact), and for the two kinds of
// number #44 stopped masking (mainRedactNumbers and what it calls). It is the reference FuzzRedact
// checks redact against: nothing it hides may show. The tests call it origin/main.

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
func mainRedact(s string) string {
	if s == "" {
		return s
	}
	s = mainReURL.ReplaceAllStringFunc(s, mainRedactURL)
	s, dates := mainSetDatesAside(s)
	s = mainReSSN.ReplaceAllString(s, "[ssn]")
	s = mainRedactNumbers(s)
	s = mainRedactCodes(s)
	return mainPutDatesBack(s, dates)
}

// datePlaceholder stands in for a date while the number and code rules run. It has no digits,
// so a date cannot join the numbers around it into one long run.
const mainDatePlaceholder = "\uE000"

// setDatesAside replaces each date, and the time after it, with datePlaceholder, returning the
// dates in order. Text that already holds the placeholder is left as it is, and so is a date
// that a dash joins to more digits ("5544-2012-01-15-9876"), which is likely part of a longer
// number. Dates are safe to set aside because a four-digit year and a colon close them off
// from any longer number; a phone or ZIP+4 code is not set aside the same way, as its pattern
// also matches the front of a longer account number.
func mainSetDatesAside(s string) (string, []string) {
	if strings.Contains(s, mainDatePlaceholder) {
		return s, nil
	}
	var b strings.Builder
	var dates []string
	last := 0
	for _, m := range mainReDate.FindAllStringIndex(s, -1) {
		if mainJoinedBefore(s[:m[0]]) || mainJoinedAfter(s[m[1]:]) {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(mainDatePlaceholder)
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
func mainJoinedBefore(s string) bool {
	n := len(s)
	return n >= 2 && s[n-1] == '-' && mainIsDigit(s[n-2])
}

func mainJoinedAfter(s string) bool {
	return len(s) >= 2 && s[0] == '-' && mainIsDigit(s[1])
}

func mainIsDigit(c byte) bool { return c >= '0' && c <= '9' }

// putDatesBack undoes setDatesAside. No rule in between writes the placeholder, so each one
// it finds is a date set aside.
func mainPutDatesBack(s string, dates []string) string {
	if len(dates) == 0 {
		return s
	}
	parts := strings.Split(s, mainDatePlaceholder)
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
	mainReURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'()\[\]]+`)
	mainReSSN = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	// reDate finds a date with a four-digit year, written year first (2026-12-11) or day or month
	// first (11-12-2026), and the time after it, if any (07:15, 7:15:37.123).
	mainReDate = regexp.MustCompile(`\b(?:` + mainYear + `-` + mainMonth + `-` + mainDay + `|` + mainDay + `-` + mainDay + `-` + mainYear + `)` +
		`(?:[ T](?:[01]?\d|2[0-4]):[0-5]\d(?::[0-5]\d(?:\.\d+)?)?)?\b`)
	// reDigits finds runs of digits, single spaces or dashes between them allowed, that could be
	// a card or an account number.
	mainReDigits = regexp.MustCompile(`\b\d(?:[ -]?\d){8,22}\b`)
	// reCode finds a short number that could be a one-time code: 4 to 8 digits, or two groups of
	// 3 or 4 digits split by a space or a dash.
	mainReCode = regexp.MustCompile(`\b(?:\d{4,8}|\d{3,4}[ -]\d{3,4})\b`)
	// reNotSecret finds written forms of numbers that are not secrets: a North American phone
	// number with separators, the area code in parentheses or not; a ZIP+4 code; and an amount,
	// led by a currency sign or written with thousands or one or two decimals. Codes joined by
	// a comma or a dot ("12345678,23456789") are none of these.
	mainReNotSecret = regexp.MustCompile(mainNotSecret)
	// reNotSecretAll matches a whole string that reNotSecret would find.
	mainReNotSecretAll = regexp.MustCompile(`^(?:` + mainNotSecret + `)$`)
	// reCodeWord finds a word that names a one-time code.
	mainReCodeWord = regexp.MustCompile(`(?i)\b(?:code|codes|otp|passcode|pin|verification|verify|one[- ]time|2fa|mfa|two[- ]factor|security|sign[- ]in|login|log[- ]in|authenticat\w*)\b`)
)

// The parts of reDate. A year is one isYear keeps; a day-first date may put the month first.
const (
	mainYear  = `(?:19|20)\d{2}`
	mainMonth = `(?:0?[1-9]|1[0-2])`
	mainDay   = `(?:0?[1-9]|[12]\d|3[01])`
)

const mainNotSecret = `(?:\b(?:1[ .-])?\d{3}[ .-]|\(\d{3}\) ?)\d{3}[ .-]\d{4}\b` +
	`|\b\d{5}-\d{4}\b` +
	`|[$€£¥]\d+(?:,\d{3})*(?:\.\d{1,2})?\b` +
	`|\b\d{1,3}(?:,\d{3})+(?:\.\d{1,2})?\b` +
	`|\b\d+\.\d{1,2}\b`

// codeWindow is how many characters either side of a short number a code word may stand.
const mainCodeWindow = 40

// redactCodes masks short numbers that stand near a code word, such as "Your code is 123456"
// or "482 913 is your verification code". Phone numbers, ZIP+4 codes and amounts stay.
func mainRedactCodes(s string) string {
	words := mainReCodeWord.FindAllStringIndex(s, -1)
	if len(words) == 0 {
		return s
	}
	near := func(start, end int) bool {
		for _, w := range words {
			if w[1] >= start-mainCodeWindow && w[0] <= end+mainCodeWindow {
				return true
			}
		}
		return false
	}
	keep := mainReNotSecret.FindAllStringIndex(s, -1)
	var b strings.Builder
	last := 0
	for _, m := range mainReCode.FindAllStringIndex(s, -1) {
		overlaps := func(k []int) bool { return k[0] < m[1] && k[1] > m[0] }
		if !near(m[0], m[1]) || slices.ContainsFunc(keep, overlaps) ||
			mainIsYear(s[m[0]:m[1]]) || strings.HasSuffix(s[:m[0]], "••") {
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
func mainIsYear(v string) bool {
	return len(v) == 4 && (strings.HasPrefix(v, "19") || strings.HasPrefix(v, "20"))
}

// redactNumbers masks each long number reDigits finds, but for the two kinds #44 lets through.
func mainRedactNumbers(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range mainReDigits.FindAllStringIndex(s, -1) {
		v := s[m[0]:m[1]]
		before, after := s[:m[0]], s[m[1]:]
		if !mainCard(mainDigitsOf(v)) && (mainAllDigits(v) && mainFraction(before) && mainNumberEnds(after) ||
			mainBesidePhone(v, mainReNotSecretAll) && !mainRunsOn(before, after)) {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(mainRedactNumber(v))
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func mainFraction(before string) bool {
	if !strings.HasSuffix(before, ".") {
		return false
	}
	before = before[:len(before)-1]
	whole := strings.TrimRight(before, "0123456789")
	if n := len(before) - len(whole); n == 0 || n > 3 {
		return false // no digit before the point, or so many ("12345.") it is likely an identifier
	}
	const signs = "+-~≈"
	whole = strings.TrimRight(whole, signs)
	lead := strings.TrimRight(strings.TrimRight(strings.TrimRight(whole, "$€£¥"), signs), "(")
	if lead == "" {
		return true
	}
	r, n := utf8.DecodeLastRuneInString(lead)
	// "10 2.123456789" may be one number written in groups.
	return unicode.IsSpace(r) && (lead != whole || !mainEndsInDigit(lead[:len(lead)-n]))
}

func mainNumberEnds(after string) bool {
	after = strings.TrimLeft(after, `.,;:!?)%'"`)
	if after == "" {
		return true
	}
	r, n := utf8.DecodeRuneInString(after)
	rest := after[n:]
	return unicode.IsSpace(r) && (rest == "" || !mainIsDigit(rest[0])) &&
		!strings.HasPrefix(rest, mainDatePlaceholder) && !strings.HasPrefix(rest, "[ssn]")
}

func mainRunsOn(before, after string) bool {
	joins := func(r rune) bool { return r == '-' || unicode.Is(unicode.Zs, r) }
	b, n := utf8.DecodeLastRuneInString(before)
	a, m := utf8.DecodeRuneInString(after)
	return joins(b) && mainEndsInDigit(before[:len(before)-n]) || joins(a) && len(after) > m && mainIsDigit(after[m])
}

func mainEndsInDigit(s string) bool { return s != "" && mainIsDigit(s[len(s)-1]) }

func mainBesidePhone(v string, notSecretAll *regexp.Regexp) bool {
	// dashed is a phone number or ZIP+4 code written with dashes alone: groups split by spaces
	// ("123 456 7890 1234", "923 015 907-9634") could as well be an account number.
	dashed := func(v string) bool {
		return mainAllDigits(strings.ReplaceAll(v, "-", "")) && strings.Contains(v, "-") && notSecretAll.MatchString(v)
	}
	short := func(v string) bool { return len(v) <= 3 && mainAllDigits(v) }
	for i, c := range v {
		if c == '-' || unicode.IsDigit(c) {
			continue // not a space, of the kind the rule reads
		}
		before, after := v[:i], v[i+utf8.RuneLen(c):]
		if dashed(before) && short(after) || short(before) && dashed(after) && strings.Count(after, "-") >= 2 {
			return true
		}
	}
	return false
}

func mainAllDigits(v string) bool { return strings.Trim(v, "0123456789") == "" }

func mainCard(digits string) bool { return len(digits) >= 13 && len(digits) <= 19 && mainLuhn(digits) }

func mainDigitsOf(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, v)
}

// redactNumber masks a long number: a card number when it passes the Luhn check, otherwise any
// number of 9 digits or more, keeping the last 4 so a person can still tell accounts apart.
func mainRedactNumber(v string) string {
	digits := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, v)
	if mainReNotSecretAll.MatchString(v) {
		return v
	}
	last4 := digits[len(digits)-4:]
	if len(digits) >= 13 && len(digits) <= 19 && mainLuhn(digits) {
		return "[card ••" + last4 + "]"
	}
	if len(digits) >= 9 {
		return "[number ••" + last4 + "]"
	}
	return v
}

func mainLuhn(digits string) bool {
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
func mainRedactURL(u string) string {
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
			if mainLooksLikeToken(seg) {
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
func mainLooksLikeToken(seg string) bool {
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
