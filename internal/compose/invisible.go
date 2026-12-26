package compose

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DropInvisible returns s without what a person cannot see and a sender can spell a message to a
// model with: format characters, variation selectors, tag characters and the others Unicode has a
// font draw nothing for. White space, which can spell one too, says no more than what it looks like
// (see LayOut), and a character drawn as a gap counts as white space.
//
// An invisible character that an emoji needs stays, only where it can change what is drawn (see
// kept). So none stands beside another, but for a variation selector and the joiner after it, and
// the tags of a flag. The joiners and non-joiners of Persian, Arabic and Indic text go like any
// other: the letters stay, and what a font draws alike with one or without leaves room to spell in.
func DropInvisible(s string) string { return LayOut(DropUndrawn(s)) }

// DropUndrawn is DropInvisible for a text to lay out later: each run of white space keeps its
// length, in plain spaces, tabs and "\n". A byte that is not UTF-8 is written as U+FFFD, as such
// bytes could make a character once what stands between them goes.
func DropUndrawn(s string) string {
	s = plainSpace.Replace(strings.Map(func(r rune) rune { return r }, s))
	if !strings.ContainsFunc(s, invisible) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		keep := n
		if invisible(r) {
			keep = kept(b.String(), s[i:])
		}
		b.WriteString(s[i : i+keep])
		i += max(n, keep) // the tags of a flag are kept together
	}
	return b.String()
}

// invisible reports a character DropUndrawn may take out. The format characters that are drawn,
// such as the Arabic number sign, are not among them. A form feed is: Postbox's reader draws it in
// no width.
func invisible(r rune) bool {
	return r == '\uFFFC' || r == '\f' ||
		!seen(r) && !unicode.IsSpace(r) && !unicode.Is(unicode.Prepended_Concatenation_Mark, r)
}

// plainSpace writes each kind of line break as "\n", and as a space each character drawn as a gap:
// the control characters but tab and form feed, the spaces of other widths but the Ogham one, which
// has a line through it, the Hangul fillers, the blank Braille pattern and the blanks of the Khitan
// script, of hieroglyphs and of music.
var plainSpace = func() *strings.Replacer {
	pairs := []string{"\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n"}
	for r := range rune(0x3165) {
		switch {
		case strings.ContainsRune("\t\n\r\f \u1680", r):
		case unicode.In(r, unicode.Cc, unicode.Zs), r == '\u2800', r == '\u3164':
			pairs = append(pairs, string(r), " ")
		}
	}
	for _, r := range "\uFFA0\U00016FE4\U00013441\U00013442\U0001D159" {
		pairs = append(pairs, string(r), " ")
	}
	return strings.NewReplacer(pairs...)
}()

const (
	tabWidth  = 8
	maxIndent = 40
)

var gapRun = regexp.MustCompile(`[ \t]*\t[ \t]*|  +`)

// LayOut writes the white space of s so that it says no more than what a person sees of it in plain
// text: how far a line is indented, up to maxIndent, and whether a gap in it is wide, three spaces
// for a tab or for more spaces than two. White space at the end of a line goes, and so does a blank
// line after another.
func LayOut(s string) string {
	if !strings.ContainsAny(s, "\t\n") && !strings.Contains(s, "  ") {
		return strings.TrimRight(s, " ")
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, " \t")
		text := strings.TrimLeft(l, " \t")
		indent := 0
		for _, c := range l[:len(l)-len(text)] {
			if indent++; c == '\t' {
				indent = (indent + tabWidth - 1) / tabWidth * tabWidth
			}
		}
		lines[i] = strings.Repeat(" ", min(indent, maxIndent)) + gapRun.ReplaceAllStringFunc(text, func(gap string) string {
			if gap == "  " {
				return " "
			}
			return "   "
		})
	}
	return blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
}

const (
	zwj      = '\u200D'
	emojiVar = '\uFE0F' // asks for the character before it as an emoji
)

// kept is how many bytes at the start of s, which starts with an invisible character and follows
// before, stay:
//
//   - an emoji variation selector after a character drawn as text without it, or in a keycap;
//   - a zero-width joiner between two emoji Unicode joins into one;
//   - the tags of the flags of England, Scotland and Wales.
func kept(before, s string) int {
	r, n := utf8.DecodeRuneInString(s)
	next, _ := utf8.DecodeRuneInString(s[n:])
	prev, _ := utf8.DecodeLastRuneInString(before)
	switch {
	case r == emojiVar && (unicode.Is(textEmoji, prev) || next == '\u20E3' && strings.ContainsRune("0123456789#*", prev)),
		r == zwj && joinsEmoji(before, next):
		return n
	case prev == '🏴':
		for _, flag := range []string{"gbeng", "gbsct", "gbwls"} {
			if tagged := unseenMark(flag + "\x7F"); strings.HasPrefix(s, tagged) {
				return len(tagged)
			}
		}
	}
	return 0
}

// joinsEmoji reports whether a joiner between before and next makes one emoji of two.
func joinsEmoji(before string, next rune) bool {
	first := emojiJoins[next]
	if first == "" {
		return false
	}
	// A variation selector or a skin tone can stand after the first.
	prev, n := utf8.DecodeLastRuneInString(before)
	if prev == emojiVar || prev >= '🏻' && prev <= '🏿' {
		prev, _ = utf8.DecodeLastRuneInString(before[:len(before)-n])
	}
	return strings.ContainsRune(first, prev)
}

// textEmoji are the emoji drawn as text without a variation selector (Emoji and not
// Emoji_Presentation in Unicode 17), but for the keycap characters.
var textEmoji = &unicode.RangeTable{
	R16: []unicode.Range16{
		{0xA9, 0xA9, 1}, {0xAE, 0xAE, 1}, {0x203C, 0x203C, 1}, {0x2049, 0x2049, 1}, {0x2122, 0x2122, 1},
		{0x2139, 0x2139, 1}, {0x2194, 0x2199, 1}, {0x21A9, 0x21AA, 1}, {0x2328, 0x2328, 1},
		{0x23CF, 0x23CF, 1}, {0x23ED, 0x23EF, 1}, {0x23F1, 0x23F2, 1}, {0x23F8, 0x23FA, 1},
		{0x24C2, 0x24C2, 1}, {0x25AA, 0x25AB, 1}, {0x25B6, 0x25B6, 1}, {0x25C0, 0x25C0, 1},
		{0x25FB, 0x25FC, 1}, {0x2600, 0x2604, 1}, {0x260E, 0x260E, 1}, {0x2611, 0x2611, 1},
		{0x2618, 0x2618, 1}, {0x261D, 0x261D, 1}, {0x2620, 0x2620, 1}, {0x2622, 0x2623, 1},
		{0x2626, 0x2626, 1}, {0x262A, 0x262A, 1}, {0x262E, 0x262F, 1}, {0x2638, 0x263A, 1},
		{0x2640, 0x2640, 1}, {0x2642, 0x2642, 1}, {0x265F, 0x2660, 1}, {0x2663, 0x2663, 1},
		{0x2665, 0x2666, 1}, {0x2668, 0x2668, 1}, {0x267B, 0x267B, 1}, {0x267E, 0x267E, 1},
		{0x2692, 0x2692, 1}, {0x2694, 0x2697, 1}, {0x2699, 0x2699, 1}, {0x269B, 0x269C, 1},
		{0x26A0, 0x26A0, 1}, {0x26A7, 0x26A7, 1}, {0x26B0, 0x26B1, 1}, {0x26C8, 0x26C8, 1},
		{0x26CF, 0x26CF, 1}, {0x26D1, 0x26D1, 1}, {0x26D3, 0x26D3, 1}, {0x26E9, 0x26E9, 1},
		{0x26F0, 0x26F1, 1}, {0x26F4, 0x26F4, 1}, {0x26F7, 0x26F9, 1}, {0x2702, 0x2702, 1},
		{0x2708, 0x2709, 1}, {0x270C, 0x270D, 1}, {0x270F, 0x270F, 1}, {0x2712, 0x2712, 1},
		{0x2714, 0x2714, 1}, {0x2716, 0x2716, 1}, {0x271D, 0x271D, 1}, {0x2721, 0x2721, 1},
		{0x2733, 0x2734, 1}, {0x2744, 0x2744, 1}, {0x2747, 0x2747, 1}, {0x2763, 0x2764, 1},
		{0x27A1, 0x27A1, 1}, {0x2934, 0x2935, 1}, {0x2B05, 0x2B07, 1}, {0x3030, 0x3030, 1},
		{0x303D, 0x303D, 1}, {0x3297, 0x3297, 1}, {0x3299, 0x3299, 1},
	},
	R32: []unicode.Range32{
		{0x1F170, 0x1F171, 1}, {0x1F17E, 0x1F17F, 1}, {0x1F202, 0x1F202, 1}, {0x1F237, 0x1F237, 1},
		{0x1F321, 0x1F321, 1}, {0x1F324, 0x1F32C, 1}, {0x1F336, 0x1F336, 1}, {0x1F37D, 0x1F37D, 1},
		{0x1F396, 0x1F397, 1}, {0x1F399, 0x1F39B, 1}, {0x1F39E, 0x1F39F, 1}, {0x1F3CB, 0x1F3CE, 1},
		{0x1F3D4, 0x1F3DF, 1}, {0x1F3F3, 0x1F3F3, 1}, {0x1F3F5, 0x1F3F5, 1}, {0x1F3F7, 0x1F3F7, 1},
		{0x1F43F, 0x1F43F, 1}, {0x1F441, 0x1F441, 1}, {0x1F4FD, 0x1F4FD, 1}, {0x1F549, 0x1F54A, 1},
		{0x1F56F, 0x1F570, 1}, {0x1F573, 0x1F579, 1}, {0x1F587, 0x1F587, 1}, {0x1F58A, 0x1F58D, 1},
		{0x1F590, 0x1F590, 1}, {0x1F5A5, 0x1F5A5, 1}, {0x1F5A8, 0x1F5A8, 1}, {0x1F5B1, 0x1F5B2, 1},
		{0x1F5BC, 0x1F5BC, 1}, {0x1F5C2, 0x1F5C4, 1}, {0x1F5D1, 0x1F5D3, 1}, {0x1F5DC, 0x1F5DE, 1},
		{0x1F5E1, 0x1F5E1, 1}, {0x1F5E3, 0x1F5E3, 1}, {0x1F5E8, 0x1F5E8, 1}, {0x1F5EF, 0x1F5EF, 1},
		{0x1F5F3, 0x1F5F3, 1}, {0x1F5FA, 0x1F5FA, 1}, {0x1F6CB, 0x1F6CB, 1}, {0x1F6CD, 0x1F6CF, 1},
		{0x1F6E0, 0x1F6E5, 1}, {0x1F6E9, 0x1F6E9, 1}, {0x1F6F0, 0x1F6F0, 1}, {0x1F6F3, 0x1F6F3, 1},
	},
	LatinOffset: 2,
}

// emojiJoins gives, for each emoji a zero-width joiner can stand before, the ones it can stand
// after: the pairs of Unicode 17's joined sequences (RGI_Emoji_ZWJ_Sequence), without the skin tones
// and variation selectors between.
var emojiJoins = func() map[rune]string {
	const people = "👨👩🧑"
	m := map[rune]string{}
	for next, first := range map[string]string{
		"⚕⚖✈❤🌾🍳🍼🎓🎤🎨🏫🏭🐰💻💼🔧🔬🚀🚒🤝🦯🦰🦱🦲🦳🦼🦽🫯": people,
		"🎄🩰": "🧑",
		"♀♂": "⛹🏃🏄🏊🏋🏌👮👯👰👱👳👷💁💂💆💇🕵🙅🙆🙇🙋🙍🙎🚣🚴🚵🚶🤦🤵🤷🤸🤹🤼🤽🤾🦸🦹🧍🧎🧏🧔🧖🧗🧘🧙🧚🧛🧜🧝🧞🧟",
		"➡":  "♀♂🏃🚶🦯🦼🦽🧎",
		"👦":  "👦👧👨👩",
		"👧":  "👧👨👩",
		"🧒":  "🧑🧒",
		"👨":  "❤💋🐰🤝🫯👨",
		"👩":  "❤💋🐰🤝🫯👨👩",
		"🧑":  "❤💋🐰🤝🫯🧑",
		"💋🩹": "❤",
		"🔥":  "❤🐦",
		"⚧🌈": "🏳",
		"☠":  "🏴",
		"↔↕": "🙂",
		"❄":  "🐻",
		"⬛":  "🐈🐦",
		"🌫":  "😶",
		"💥":  "⛓",
		"💨":  "😮",
		"💫":  "😵",
		"🗨":  "👁",
		"🟩":  "🍋",
		"🟫":  "🍄",
		"🦺":  "🐕",
		"🫲":  "🫱",
	} {
		for _, r := range next {
			m[r] = first
		}
	}
	return m
}()
