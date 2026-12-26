package mailmcp

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kspears/postbox/internal/compose"
)

// redact masks secrets in mail text before it leaves the server: one-time codes, card numbers,
// US social security numbers, long account-style numbers, and the tokens links carry. It is best
// effort, meant to catch what a person would not want sent to a model by accident; the owner
// still reads the original in their mail app. It applies to what the model reads only: the
// mailbox, the log and drafts keep the original text, but for a subject too long for the log,
// which keeps the cut of its redacted text (see logSubject).
//
// It runs in three steps, each of which can only hide more than the one before, so it never
// shows what origin/main's redaction hid in the same text, but for two kinds of number:
//
//  1. origin/main's rules, exactly, on the text as written.
//  2. The number, card, SSN and code rules again, reading any Unicode space separator (a
//     no-break space, say) as a space, over what step 1 wrote. It never reopens a mark: digits
//     after "••" are a mark's, and no rule joins them to more.
//  3. hideQueries, which only removes.
//
// The two kinds, a phone number beside a short number and a decimal fraction (see exempt), are
// masked like any long number and put back at the end, but for one in a link, where its space
// would end the link early for what reads this output. Every rule then decides as if they were
// masked, so showing one shows nothing else.
//
// Text keeps its own space characters.
func redact(s string) string { return redactBy(s, mainRules) }

// dropInvisible is what the model reads of s, a text already redacted: without the characters a
// person cannot see, and with white space that says only what it looks like. cut says s is the start
// of a longer text.
func dropInvisible(s string, cut bool) string { return layOut(redactAgain(s, cut)) }

// layOut is s with its white space as compose.LayOut writes it, and none at its ends. It comes after
// redaction, as numbers a wide gap holds apart could be masked as one once it is narrower.
func layOut(s string) string { return strings.TrimSpace(compose.LayOut(s)) }

// redactAgain is s, a text already redacted, without the characters a person cannot see. One of
// those can part a number, a code or a link from the rest of it, so what is left is redacted again.
// This only hides more: taking them out first instead would show a code beside what they part it
// from ("1234", then "50" after a point, reads as an amount). Where only white space changes, as in
// much ordinary mail, nothing is redacted again: that would mask more than before.
//
// In a cut text, taking characters out can bring a link to the end, so it goes, and those taken out
// near the end can bring a number close enough to it for what followed to matter, so the text is then
// redacted as redactCut does. A cut body shows no digit already (see redactCutBody).
func redactAgain(s string, cut bool) string {
	visible := compose.DropUndrawn(s)
	if withoutSpaces(visible) == withoutSpaces(s) {
		return visible
	}
	rules := againRules
	if strings.Count(visible, "[code]") > strings.Count(s, "[code]") {
		rules = mainRules // one is the sender's own word in brackets, not a mark
	}
	end := s[reachStart(s):]
	switch {
	case !cut:
		visible = redactBy(visible, rules)
	case strings.ContainsAny(visible, "0123456789") && withoutSpaces(compose.DropUndrawn(end)) != withoutSpaces(end):
		visible = redactCutBy(visible, rules)
	default:
		visible = dropLinkAtEnd(strings.TrimSpace(redactBy(visible, rules)))
	}
	// A digit masked now can leave a variation selector that was part of its keycap.
	return compose.DropUndrawn(visible)
}

// withoutSpaces is s without its spaces, tabs and line breaks. Those left in are taken out or
// written as spaces only by DropUndrawn.
func withoutSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) && !strings.ContainsRune("\f\v\u0085", r) {
			return -1
		}
		return r
	}, s)
}

// redactBy is redact with rules in place of mainRules.
func redactBy(s string, rules numberRules) string {
	if s == "" {
		return s
	}
	s = reURL.ReplaceAllStringFunc(s, redactURL)
	mayExempt := strings.IndexByte(s, mainRules.exemptEnd) < 0 && strings.IndexByte(s, spaceRules.exemptEnd) < 0
	s, first := redactNumbers(s, rules, mayExempt)
	s, second := redactNumbers(s, spaceRules, mayExempt)
	s, numbers := exemptEdits(s, first, second)
	runs := linkRuns(s)
	return applyEdits(s, append(hideQueries(s, runs), outside(numbers, runs)...))
}

// edit replaces s[from:to] with text.
type edit struct {
	from, to int
	text     string
}

// exemptEdits gives the marks of the exempt numbers their "]" and returns the edits that put
// the numbers back: first are those of mainRules, second those of spaceRules, each in order.
func exemptEdits(s string, first, second []string) (string, []edit) {
	if len(first)+len(second) == 0 {
		return s, nil
	}
	b := []byte(s)
	var edits []edit
	mark := 0
	for i, c := range b {
		from := &first
		switch c {
		case '[':
			mark = i
			continue
		case mainRules.exemptEnd:
		case spaceRules.exemptEnd:
			from = &second
		default:
			continue
		}
		b[i] = ']'
		edits = append(edits, edit{mark, i + 1, (*from)[0]})
		*from = (*from)[1:]
	}
	return string(b), edits
}

// applyEdits makes edits, which do not overlap, in s.
func applyEdits(s string, edits []edit) string {
	slices.SortFunc(edits, func(a, b edit) int { return a.from - b.from })
	var b strings.Builder
	last := 0
	for _, e := range edits {
		b.WriteString(s[last:e.from])
		b.WriteString(e.text)
		last = e.to
	}
	b.WriteString(s[last:])
	return b.String()
}

// outside returns the edits that start in none of runs. Both are in order.
func outside(edits []edit, runs [][2]int) []edit {
	return slices.DeleteFunc(edits, func(e edit) bool {
		for len(runs) > 0 && runs[0][1] <= e.from {
			runs = runs[1:]
		}
		return len(runs) > 0 && runs[0][0] <= e.from
	})
}

// numberRules are the patterns the number, card, SSN and code rules find with.
type numberRules struct {
	date, digits, code, notSecret, notSecretAll *regexp.Regexp
	// codeWord finds a word that names a one-time code.
	codeWord *regexp.Regexp
	// wholeWords masks only a number that is whole words of the text, with no letter or digit
	// of any script glued to either end, and keeps its last four digits in the mark only when
	// they are a group of their own. So the step writes no word the text did not show, and
	// leaves no part of a word behind.
	wholeWords bool
	// redacted says the text is redacted already: the word of a [code] mark in it names no code.
	redacted bool
	// exemptEnd ends the mark of an exempt number in place of "]" until exemptEdits. It is a
	// byte valid UTF-8 never holds, and no rule of redactNumbers tells it from "]". Text that
	// holds one of these bytes has nothing exempt.
	exemptEnd byte
}

// keepMasks masks what s, a redacted text with hidden text taken out of it, shows of the numbers
// that are masked in was, the text before both. The hidden text can name a code or part a number
// from the next word, and without it no rule may find the number.
//
// Numbers are matched by value, as their places are not known: one stays only if every time was
// has it, it is shown there. A mark keeps its last four digits only if was gets the same mark. A
// link was shows as it stands is kept whole: with a number of it masked it would lead nowhere.
func keepMasks(s, was string) string {
	masked := redact(was)
	// Without what links hide: a number in a link's query says nothing of one in the text. Only
	// after the redaction, which a query's end can decide ("?a=(3 0.123451206").
	was = reURL.ReplaceAllStringFunc(was, redactURL)
	was = applyEdits(was, hideQueries(was, linkRuns(was)))
	marks, links := count(reLastFour, masked), count(reURL, masked)
	masked = reLastFour.ReplaceAllString(masked, "[]")
	shown := func(re *regexp.Regexp) func(string) bool {
		all, left := count(re, was), count(re, masked)
		return func(v string) bool { return all[v] > 0 && left[v] >= all[v] }
	}
	runShown, partShown := shown(reNumberRun), shown(reDigits)
	mask := func(run string) string {
		if run[0] == '[' {
			if marks[run] > 0 {
				return run
			}
			return reLastFour.ReplaceAllString(run, "[$1]")
		}
		if runShown(run) {
			return run
		}
		return reMasked.ReplaceAllString(reDigits.ReplaceAllStringFunc(run, func(part string) string {
			if partShown(part) {
				return part
			}
			return "[number]"
		}), "[number]")
	}
	return reLinkOrRun.ReplaceAllStringFunc(s, func(v string) string {
		if links[v] > 0 {
			return v
		}
		return reMarkOrRun.ReplaceAllStringFunc(v, mask)
	})
}

// count counts what re finds in s, by its text.
func count(re *regexp.Regexp, s string) map[string]int {
	n := map[string]int{}
	for _, v := range re.FindAllString(s, -1) {
		n[v]++
	}
	return n
}

// redactNumbers masks SSNs, long numbers and codes near a code word in s by rules r, with the
// dates r finds set aside so they join no number. With mayExempt it returns the exempt numbers,
// whose marks end in r.exemptEnd, in order.
func redactNumbers(s string, r numberRules, mayExempt bool) (string, []string) {
	s, dates := setDatesAside(s, r.date)
	s = reSSN.ReplaceAllString(s, "[ssn]")
	s, exempted := replaceNumbers(s, r, mayExempt)
	s = redactCodes(s, r)
	return putDatesBack(s, dates), exempted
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
func setDatesAside(s string, reDate *regexp.Regexp) (string, []string) {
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
	reURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'()\[\]]+`)
	// reLink finds where hideQueries takes a link to start, as reURL does; reRun, the run of a
	// link that starts a string, to white space, "<" or ">" outside a mark with a space inside;
	// reUser, a "//" authority's user name and password.
	reLink = regexp.MustCompile(`(?i)\bhttps?://`)
	reRun  = regexp.MustCompile(`^(?:\[(?:card|number) ••\d{4}\]|[^\s<>])*`)
	reUser = regexp.MustCompile(`//[^/]*@`)
	reSSN  = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
)

// mainRules are origin/main's: a space is U+0020. spaceRules are the same with any Unicode space
// separator (\p{Zs}) where those have a space.
var (
	mainRules  = newNumberRules(" ", false, 0xfe)
	spaceRules = newNumberRules(`\p{Zs}`, true, 0xff)
)

// againRules are mainRules for a text redacted already (see redactAgain).
var againRules = func() numberRules {
	r := mainRules
	r.redacted = true
	return r
}()

// newNumberRules builds the rules with sp as the class of characters that count as a space.
//
//   - date finds a date with a four-digit year, written year first (2026-12-11) or day or month
//     first (11-12-2026), and the time after it, if any (07:15, 7:15:37.123).
//   - digits finds runs of digits, single spaces or dashes between them allowed, that could be a
//     card or an account number.
//   - code finds a short number that could be a one-time code: 4 to 8 digits, or two groups of 3
//     or 4 digits split by a space or a dash.
//   - notSecret finds written forms of numbers that are not secrets: a North American phone
//     number with separators, the area code in parentheses or not; a ZIP+4 code; and an amount,
//     led by a currency sign or written with thousands or one or two decimals. Codes joined by a
//     comma or a dot ("12345678,23456789") are none of these. notSecretAll matches a whole
//     string that notSecret would find.
//   - codeWord finds a word that names a one-time code; sp separates the parts of a compound
//     word ("one time").
func newNumberRules(sp string, wholeWords bool, exemptEnd byte) numberRules {
	notSecret := `(?:\b(?:1[` + sp + `.-])?\d{3}[` + sp + `.-]|\(\d{3}\)[` + sp + `]?)\d{3}[` + sp + `.-]\d{4}\b` +
		`|\b\d{5}-\d{4}\b` +
		`|[$€£¥]\d+(?:,\d{3})*(?:\.\d{1,2})?\b` +
		`|\b\d{1,3}(?:,\d{3})+(?:\.\d{1,2})?\b` +
		`|\b\d+\.\d{1,2}\b`
	return numberRules{
		date: regexp.MustCompile(`\b(?:` + year + `-` + month + `-` + day + `|` + day + `-` + day + `-` + year + `)` +
			`(?:[` + sp + `T](?:[01]?\d|2[0-4]):[0-5]\d(?::[0-5]\d(?:\.\d+)?)?)?\b`),
		digits:       regexp.MustCompile(`\b\d(?:[` + sp + `-]?\d){8,22}\b`),
		code:         regexp.MustCompile(`\b(?:\d{4,8}|\d{3,4}[` + sp + `-]\d{3,4})\b`),
		notSecret:    regexp.MustCompile(notSecret),
		notSecretAll: regexp.MustCompile(`^(?:` + notSecret + `)$`),
		codeWord: regexp.MustCompile(`(?i)\b(?:code|codes|otp|passcode|pin|verification|verify|one[-` + sp + `]time|2fa|mfa|` +
			`two[-` + sp + `]factor|security|sign[-` + sp + `]in|login|log[-` + sp + `]in|authenticat\w*)\b`),
		wholeWords: wholeWords,
		redacted:   wholeWords,
		exemptEnd:  exemptEnd,
	}
}

// The parts of a date rule. A year is one isYear keeps; a day-first date may put the month first.
const (
	year  = `(?:19|20)\d{2}`
	month = `(?:0?[1-9]|1[0-2])`
	day   = `(?:0?[1-9]|[12]\d|3[01])`
)

// codeWindow is how many characters either side of a short number a code word may stand.
const codeWindow = 40

// redactCodes masks short numbers that stand near a code word, such as "Your code is 123456"
// or "482 913 is your verification code". Phone numbers, ZIP+4 codes and amounts stay.
//
// The code words, kept numbers and short numbers are each found in order and do not overlap,
// so one pass over all three decides every number: the work grows with the text's length.
func redactCodes(s string, r numberRules) string {
	words := r.codeWord.FindAllStringIndex(s, -1)
	if r.redacted {
		// The word of a [code] mark an earlier step wrote names no code; any other word in
		// brackets is the sender's and does.
		words = slices.DeleteFunc(words, func(w []int) bool {
			return w[0] > 0 && w[1] < len(s) && s[w[0]-1:w[1]+1] == "[code]"
		})
	}
	if len(words) == 0 {
		return s
	}
	keep := r.notSecret.FindAllStringIndex(s, -1)
	var b strings.Builder
	last := 0
	for _, m := range r.code.FindAllStringIndex(s, -1) {
		// Words ending too far before this number end too far before every later one.
		for len(words) > 0 && words[0][1] < m[0]-codeWindow {
			words = words[1:]
		}
		for len(keep) > 0 && keep[0][1] <= m[0] {
			keep = keep[1:]
		}
		near := len(words) > 0 && words[0][0] <= m[1]+codeWindow
		kept := len(keep) > 0 && keep[0][0] < m[1]
		if !near || kept || isYear(s[m[0]:m[1]]) || strings.HasSuffix(s[:m[0]], "••") || r.wholeWords && glued(s, m[0], m[1]) {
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

// replaceNumbers replaces each run r.digits finds in s with redactNumber's mark. With mayExempt it
// returns the exempt ones, whose marks end in r.exemptEnd, in order.
func replaceNumbers(s string, r numberRules, mayExempt bool) (string, []string) {
	var b strings.Builder
	var exempted []string
	last := 0
	for _, m := range r.digits.FindAllStringIndex(s, -1) {
		v := s[m[0]:m[1]]
		show := true
		if r.wholeWords {
			if glued(s, m[0], m[1]) {
				continue
			}
			show = strings.IndexFunc(v[len(v)-4:], func(c rune) bool { return !unicode.IsDigit(c) }) < 0 && !isDigit(v[len(v)-5])
		}
		mark := redactNumber(v, r.notSecretAll, show)
		if mayExempt && mark != v && exempt(s[:m[0]], v, s[m[1]:], r.notSecretAll) {
			mark = mark[:len(mark)-1] + string([]byte{r.exemptEnd})
			exempted = append(exempted, v)
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(mark)
		last = m[1]
	}
	if last == 0 {
		return s, nil
	}
	b.WriteString(s[last:])
	return b.String(), exempted
}

// exempt reports whether v, a run a digits rule found between before and after, is shown though
// it is long: a dashed phone number beside a short number (see besidePhone), when no more
// digits run on from it, or the digits after the decimal point of a number standing on its own
// ("0.123456789 SOL"). Inside a path or an identifier ("signup/1718880.123456789") those are
// masked, and a card number always is, with a point after its first digits too.
func exempt(before, v, after string, notSecretAll *regexp.Regexp) bool {
	return !card(digitsOf(v)) && (allDigits(v) && fraction(before) && numberEnds(after) && !card(wholePart(before)+v) ||
		besidePhone(v, notSecretAll) && !runsOn(before, after))
}

// glued reports whether a letter or number of any script touches s[i:j] on either side.
func glued(s string, i, j int) bool {
	before, _ := utf8.DecodeLastRuneInString(s[:i])
	after, _ := utf8.DecodeRuneInString(s[j:])
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
	return i > 0 && word(before) || j < len(s) && word(after)
}

// fraction reports whether before ends in the start of a decimal number that stands on its own:
// a whole number of at most 3 digits and a decimal point, with its sign, currency sign and
// opening parenthesis, if any, after a space or at the start of the text. "id-42." and "pay$1."
// inside a path are not.
func fraction(before string) bool {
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
	space := strings.TrimRightFunc(lead, unicode.IsSpace)
	// "10 2.123456789" may be one number written in groups.
	return space != lead && (lead != whole || !endsInDigit(space))
}

// wholePart is the digits before the decimal point before, which fraction accepts, ends in.
func wholePart(before string) string {
	before = before[:len(before)-1]
	return before[len(strings.TrimRight(before, "0123456789")):]
}

// numberEnds reports whether after, the text after a decimal number, shows the number to end
// there: up to 3 marks of sentence punctuation, then the end of the text or a run of at most 8
// spaces that no other number (a date set aside and a masked SSN included) follows, past up
// to 3 signs or parentheses. The limits keep what decides within redactCut's reach.
func numberEnds(after string) bool {
	rest := strings.TrimLeft(after, `.,;:!?)%'"`)
	if len(after)-len(rest) > 3 {
		return false
	}
	next := strings.TrimLeftFunc(rest, unicode.IsSpace)
	if next == "" && rest == "" {
		return true
	}
	return next != rest && utf8.RuneCountInString(rest[:len(rest)-len(next)]) <= 8 &&
		!startsNumber(next)
}

// startsNumber reports whether s starts with a number, a date set aside or a masked SSN, past up
// to 3 signs, quotes, parentheses and spaces, or with more than 3 of those.
func startsNumber(s string) bool {
	lead := func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("($€£¥+-–—~≈#\"'", r) }
	for range 3 {
		if r, n := utf8.DecodeRuneInString(s); n > 0 && lead(r) {
			s = s[n:]
		}
	}
	r, _ := utf8.DecodeRuneInString(s)
	return s != "" && (lead(r) || isDigit(s[0])) || strings.HasPrefix(s, datePlaceholder) || strings.HasPrefix(s, "[ssn]")
}

// runsOn reports whether the text between before and after is part of a longer number or word:
// a letter or digit touches it, or one character of any kind, or a run of spaces, stands between
// it and a digit ("24,567", or a run too long for one match) or a number masked already. More
// than 8 spaces count as one that does.
func runsOn(before, after string) bool {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
	space := func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) }
	b, n := utf8.DecodeLastRuneInString(before)
	a, m := utf8.DecodeRuneInString(after)
	if word(a) || word(b) {
		return true
	}
	// left is before less what may join, and right is after less it.
	left, right := before[:len(before)-n], after[m:]
	if space(b) {
		left = strings.TrimRightFunc(before, space)
	}
	if space(a) {
		right = strings.TrimLeftFunc(after, space)
	}
	return utf8.RuneCountInString(before[len(left):]) > 8 || utf8.RuneCountInString(after[:len(after)-len(right)]) > 8 ||
		endsInDigit(left) || endsInMark(left) || right != "" && (isDigit(right[0]) || right[0] == '[')
}

// endsInMark reports whether s ends in a mark, one of an exempt number of step 1 included.
func endsInMark(s string) bool {
	return s != "" && (s[len(s)-1] == ']' || s[len(s)-1] == mainRules.exemptEnd)
}

func endsInDigit(s string) bool { return s != "" && isDigit(s[len(s)-1]) }

// redactNumber masks a long number: a card number when it passes the Luhn check, otherwise any
// number of 9 digits or more, keeping the last 4 so a person can still tell accounts apart
// unless show is false (see numberRules.wholeWords).
func redactNumber(v string, notSecretAll *regexp.Regexp, show bool) string {
	digits := digitsOf(v)
	if notSecretAll.MatchString(v) {
		return v
	}
	last4 := " ••" + digits[len(digits)-4:]
	if !show {
		last4 = ""
	}
	if card(digits) {
		return "[card" + last4 + "]"
	}
	if len(digits) >= 9 {
		return "[number" + last4 + "]"
	}
	return v
}

// besidePhone reports whether v, a run a digits rule found, is a dashed phone number or ZIP+4
// code followed by a number of at most 3 digits ("555-123-4567 24 hours"), or such a number
// followed by a dashed phone number ("Press 1 555-123-4567"). A short number before a ZIP+4
// code reads as an account number.
func besidePhone(v string, notSecretAll *regexp.Regexp) bool {
	// dashed is a phone number or ZIP+4 code written with dashes alone: groups split by spaces
	// ("123 456 7890 1234", "923 015 907-9634") could as well be an account number.
	dashed := func(v string) bool {
		return allDigits(strings.ReplaceAll(v, "-", "")) && strings.Contains(v, "-") && notSecretAll.MatchString(v)
	}
	short := func(v string) bool { return len(v) <= 3 && allDigits(v) }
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

// digitsOf returns v's digits alone.
func digitsOf(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, v)
}

// allDigits reports whether v is ASCII digits only.
func allDigits(v string) bool { return strings.Trim(v, "0123456789") == "" }

// card reports whether digits, digits only, could be a card number.
func card(digits string) bool { return len(digits) >= 13 && len(digits) <= 19 && luhn(digits) }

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

// linkRuns finds the runs of the links in s: each goes from its http:// or https:// to the next
// white space, "<" or ">", taking in a mark the number rules wrote with a space inside
// ("[card ••1111]") so none is left half. It reads each run once.
func linkRuns(s string) [][2]int {
	var runs [][2]int
	last := 0
	for _, st := range reLink.FindAllStringIndex(s, -1) {
		if st[0] < last {
			continue // in the run of the link before
		}
		last = st[0] + len(reRun.FindString(s[st[0]:]))
		runs = append(runs, [2]int{st[0], last})
	}
	return runs
}

// hideQueries returns the edits that remove from s, redact's output so far, what the query of a
// link, whose runs are given, can still show. From the first "?" or "#" of the run to its end
// becomes "?[…]", but for a closing bracket, parenthesis or quote the hidden part does not open,
// and sentence punctuation, at the very end; a "query" of only those stays. Before that, each
// "//" authority that still shows a user name ("//user:pw@host", where a token mark took the
// scheme before it) becomes "//[…]@". It only deletes text or puts a fixed mark in its place.
func hideQueries(s string, runs [][2]int) []edit {
	var edits []edit
	for _, r := range runs {
		head, query := s[r[0]:r[1]], ""
		if q := strings.IndexAny(head, "?#"); q >= 0 {
			head, query = head[:q], head[q:]
		}
		for _, u := range reUser.FindAllStringIndex(head, -1) {
			edits = append(edits, edit{r[0] + u[0], r[0] + u[1], "//[…]@"})
		}
		if hidden, _ := splitTrail(query); hidden != "" {
			from := r[0] + len(head)
			edits = append(edits, edit{from, from + len(hidden), "?[…]"})
		}
	}
	return edits
}

// redactURL drops a link's query and fragment, where sign-in, reset and tracking tokens live,
// and masks path segments that look like tokens. The scheme, host and the rest of the path stay,
// so the link still says where it goes.
func redactURL(u string) string {
	// Trailing punctuation belongs to the sentence, not the link. Its start is found by index:
	// moving it one mark at a time copied what was moved each time, quadratic in its length.
	end := len(u)
	for end > 0 && strings.IndexByte(".,;:!?", u[end-1]) >= 0 {
		end--
	}
	u, trail := u[:end], u[end:]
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

// cutReach is how far before the cut redactCut makes its second redaction, counted over the
// text with every span step 1 shortens to a fixed mark counted as nothing (see reachStart).
// redactCut keeps what the redaction of the whole cut text and of the text before that point
// agree on from the start. The code rules read a code of up to 11 bytes, codeWindow (40) bytes
// of step 1's output after it and a code word of up to 12 bytes, and a step 1 code mark decided
// up to 53 bytes on, and a rune for glued: 175, rounded up to 192. A card, account or SSN run
// reaches 89 bytes and a rune. Links, dates, long numbers and SSNs, which step 1 writes as
// something shorter than their text whatever their length (a link's query as "?[…]", a date as
// one placeholder character, 45 bytes of digits as "[number ••1234]"), count as nothing, so a
// code word past the cut cannot reach across them to a number the second redaction decided.
//
// One limit stays, and a sender can build it: origin/main sets no date aside in text that holds
// the placeholder U+E000 anywhere (setDatesAside), so when only what follows the cut holds it,
// the whole text's redaction on origin/main reads every date as digits, and the cut text, which
// does set its dates aside, shows what that hides: a date with its time masked as a long number
// ("2026-12-11 07:15:37" shows; origin/main writes "[number ••1107]:15:37"), and a number a space
// or dash joins to such a date ("Ref 482913 2026-12-11 07:15:37" shows 482913). A card, SSN, long
// number or code by its word stays masked, but where origin/main's mark runs on into a date its
// last four come from the date ("card 4539 1488 0343 6467 2026-12-11": [card ••6467] here,
// [number ••2612]-11 on origin/main). Reading the placeholder in the cut text's place would end
// every cut text at its first date. TestRedactCutPlaceholderAfterCut pins the difference.
const cutReach = 192

// shortened are the patterns of what step 1 or step 2 can write shorter than its text: links,
// dates, long numbers and SSNs. reachStart counts their spans as nothing.
var shortened = []*regexp.Regexp{reURL, mainRules.date, spaceRules.date, mainRules.digits, spaceRules.digits, reSSN}

// reachStart is where redactCut's second redaction ends: the rune start cutReach bytes before
// the end of text, with the spans of shortened counted as nothing. A span that reaches the end
// may go on past the cut, so the end is taken to be its start.
func reachStart(text string) int {
	var spans [][]int
	for _, re := range shortened {
		spans = append(spans, re.FindAllStringIndex(text, -1)...)
	}
	slices.SortFunc(spans, func(a, b []int) int { return a[0] - b[0] })
	// Merge them, so each byte is in at most one.
	var merged [][]int
	for _, sp := range spans {
		if n := len(merged); n > 0 && sp[0] <= merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], sp[1])
			continue
		}
		merged = append(merged, []int{sp[0], sp[1]})
	}
	end := len(text)
	if n := len(merged); n > 0 && merged[n-1][1] == end {
		end = merged[n-1][0]
		merged = merged[:n-1]
	}
	pos, counted := end, 0
	for pos > 0 && counted < cutReach {
		if n := len(merged); n > 0 && merged[n-1][1] == pos {
			pos = merged[n-1][0]
			merged = merged[:n-1]
			continue
		}
		pos--
		counted++
	}
	for pos > 0 && !utf8.RuneStart(text[pos]) {
		pos--
	}
	return pos
}

// longestMark is the length in bytes of the longest mark redaction writes, "[number ••1234]".
const longestMark = len("[number ••1234]")

// dropMarkCut is s without a mark cut short at its end: a "[" within longestMark of the end with
// no "]" after it.
func dropMarkCut(s string) string {
	if i := strings.LastIndexByte(s, '['); i >= 0 && i >= len(s)-longestMark && !strings.Contains(s[i:], "]") {
		return s[:i]
	}
	return s
}

// redactCut redacts text, which is the start of a longer text when cut. The end of a cut text
// was judged without what followed it, which could have made it a code, a card number or part
// of a link, so redactCut keeps only the start of the redaction that what followed could not
// change. The caller marks the cut.
//
// The whole text's redaction decides everything before reachStart as the longer text's would.
// To find where that part ends in it without mapping offsets, the text before reachStart is
// redacted too, and what the two redactions share from the start is kept: where they first
// differ, a decision could have gone either way. After it, the plain run that follows is kept
// too (see plainRun): no rule hides its characters, and they hold no digits a rule could hide.
// Then, from that start:
//
//   - a link whose run reaches the end goes, from its http: a path segment or user name cut short
//     cannot be judged. Nothing before the link goes with it.
//   - a "[" within longestMark of the end with no "]" after it starts a mark cut short; the text
//     ends before it.
//   - white space at the end goes.
func redactCut(text string, cut bool) string {
	if !cut {
		return redact(text)
	}
	return redactCutBy(text, mainRules)
}

// redactCutBy is redactCut for a cut text, with rules in place of mainRules.
func redactCutBy(text string, rules numberRules) string {
	s, s2 := redactBy(text, rules), redactBy(text[:reachStart(text)], rules)
	k := 0
	for k < len(s) && k < len(s2) && s[k] == s2[k] {
		k++
	}
	for k > 0 && k < len(s) && !utf8.RuneStart(s[k]) {
		k--
	}
	s = dropLinkAtEnd(dropMarkCut(s[:k+plainRun(s[k:])]))
	return strings.TrimRightFunc(s, unicode.IsSpace)
}

// dropLinkAtEnd is s without a link whose run reaches its end, from the link's http.
func dropLinkAtEnd(s string) string {
	if runs := linkRuns(s); len(runs) > 0 && runs[len(runs)-1][1] == len(s) {
		return s[:runs[len(runs)-1][0]]
	}
	return s
}

var (
	// reLastFour is a mark that shows a number's last four digits.
	reLastFour = regexp.MustCompile(`\[(card|number) ••\d{4}\]`)
	// reNumberRun is a run of ASCII digits, with the single separators that join a number's parts.
	reNumberRun = regexp.MustCompile(`[0-9]+(?:[.,:/ -][0-9]+)*`)
	// reMarkOrRun is a mark with its last four digits, or a run of digits.
	reMarkOrRun = regexp.MustCompile(reLastFour.String() + `|` + reNumberRun.String())
	// reLinkOrRun is a link, or outside one what reMarkOrRun finds.
	reLinkOrRun = regexp.MustCompile(`(?:` + reURL.String() + `)|` + reMarkOrRun.String())
	reDigits    = regexp.MustCompile(`[0-9]+`)
	// reMasked is a number each part of which keepMasks masked.
	reMasked = regexp.MustCompile(`\[number\](?:[.,:/ -]\[number\])+`)
)

// redactCutBody redacts the text of a body that is cut: the start of a longer body, or a body
// too complex to convert whole. What follows the cut, or what the conversion did not reach (a
// style rule, a table's foster parenting), could change how any number in it is read, so it
// shows no ASCII digit at all: it is redacted, a link that reaches the end goes (a path segment
// or user name cut short cannot be judged), the marks' last four digits go, and every digit run
// left becomes a mark. The rules hide letters only inside links, so its words stay as redact
// leaves them.
func redactCutBody(text string) string {
	s := dropLinkAtEnd(strings.TrimRightFunc(redact(text), unicode.IsSpace))
	s = reLastFour.ReplaceAllString(s, "[$1]")
	s = reNumberRun.ReplaceAllString(s, "[number]")
	return strings.TrimRightFunc(s, unicode.IsSpace)
}

// plainRun is the length of the start of s, redacted text past where a cut text's two redactions
// agree, that no rule can change whatever follows: it ends at the first ASCII digit (the rules
// read only those), at a link's start (reLink: only a link's letters are ever hidden, as a token,
// a user name or a query), and at "[", which starts a mark, but for the line quoteOmitted, which
// stripQuoted writes. Code words in it hide nothing, as no digits follow them in it.
func plainRun(s string) int {
	link := len(s)
	if m := reLink.FindStringIndex(s); m != nil {
		link = m[0]
	}
	i := 0
	for i < link {
		switch {
		case isDigit(s[i]):
			return i
		case s[i] == '[':
			if !strings.HasPrefix(s[i:], quoteOmitted[2:]) || i < 2 || s[i-2:i] != "> " {
				return i
			}
			i += len(quoteOmitted) - 2
		default:
			i++
		}
	}
	return min(i, link)
}
