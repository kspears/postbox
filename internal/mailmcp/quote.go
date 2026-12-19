package mailmcp

import (
	"regexp"
	"strings"
	"unicode"
)

// quoteOmitted stands in for a run of quoted lines that stripQuoted took out.
const quoteOmitted = "> [quoted text omitted]"

var (
	// reOriginal is Outlook's and older clients' line before the message replied to.
	reOriginal = regexp.MustCompile(`(?i)^-{2,}\s*original message\s*-{2,}$`)
	// reHeaderLine is a header line of the block Outlook writes above the message replied to.
	reHeaderLine = regexp.MustCompile(`(?i)^\*?(from|sent|date|to|cc|subject)\s*:`)
)

// stripQuoted takes out of a reply's text the earlier messages it quotes, which a conversation
// read already holds: each run of lines starting ">" becomes one line saying so, the
// "On <date>, <person> wrote:" line before a trailing run goes with it, and everything from
// Outlook's "-----Original Message-----" or "From: … Sent: … Subject: …" block on is cut. It
// reports whether it took anything out.
func stripQuoted(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	if i := outlookCut(lines); i > 0 {
		lines = lines[:i]
	}
	var out []string
	stripped := len(lines) < len(strings.Split(text, "\n"))
	for i := 0; i < len(lines); i++ {
		if !isQuoted(lines[i]) {
			out = append(out, lines[i])
			continue
		}
		// A run of quoted lines, with any blank lines inside it.
		j := i
		for j+1 < len(lines) && (isQuoted(lines[j+1]) || strings.TrimSpace(lines[j+1]) == "" && j+2 < len(lines) && isQuoted(lines[j+2])) {
			j++
		}
		out = append(out, quoteOmitted)
		stripped = true
		i = j
	}
	if !stripped {
		return text, false
	}
	// A trailing quote and the attribution line or lines above it go.
	end := len(out)
	for end > 0 && strings.TrimSpace(out[end-1]) == "" {
		end--
	}
	if end > 0 && out[end-1] == quoteOmitted {
		a := end - 1
		for a > 0 && strings.TrimSpace(out[a-1]) == "" {
			a--
		}
		if a > 0 && strings.HasSuffix(strings.TrimSpace(out[a-1]), "wrote:") {
			a--
			// An attribution a client wrapped over two lines.
			if a > 0 && strings.HasPrefix(strings.TrimSpace(out[a-1]), "On ") && !strings.HasPrefix(strings.TrimSpace(out[a]), "On ") {
				a--
			}
			out = append(out[:a], quoteOmitted)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n")), true
}

// endsInQuote reports whether stripQuoted takes out the end of text: its last line that is not
// blank is quoted, or an Outlook-style block starts the message replied to.
func endsInQuote(text string) bool {
	lines := strings.Split(strings.TrimRightFunc(text, unicode.IsSpace), "\n")
	return isQuoted(lines[len(lines)-1]) || outlookCut(lines) > 0
}

func isQuoted(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), ">")
}

// outlookCut finds where the message replied to starts in Outlook's style: an "Original
// Message" line, or a block of at least three header lines, From first, holding Sent or Date
// and Subject. Above it there must be text of the reply's own, so a forward that is nothing but
// the forwarded message keeps it. 0 means none.
func outlookCut(lines []string) int {
	own := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if reOriginal.MatchString(t) && own {
			return i
		}
		if own && strings.HasPrefix(strings.ToLower(strings.TrimLeft(t, "*")), "from") && reHeaderLine.MatchString(t) {
			seen := map[string]bool{}
			for k := i; k < len(lines) && k < i+8; k++ {
				m := reHeaderLine.FindStringSubmatch(strings.TrimSpace(lines[k]))
				if m == nil {
					if strings.TrimSpace(lines[k]) == "" {
						continue
					}
					break
				}
				seen[strings.ToLower(m[1])] = true
			}
			if (seen["sent"] || seen["date"]) && seen["subject"] {
				return i
			}
		}
		if t != "" && !isQuoted(t) {
			own = true
		}
	}
	return 0
}
