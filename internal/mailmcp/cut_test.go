package mailmcp

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// cutSecret is a piece of mail text holding a secret, and the part of it that redaction must
// never show: a card's last four digits are shown in its mark, so they are left out.
type cutSecret struct{ text, hidden string }

var cutSecrets = []cutSecret{
	{"card 4539148803436467 charged", "453914880343"},
	{"card 4539 1488 0343 6467 charged", "4539 1488 0343"},
	{"card 4539\u00a01488\u00a00343\u00a06467 charged", "4539\u00a01488\u00a00343"},
	{"SSN 212-67-4038 on file", "212-67-4038"},
	{"use 482913 as your one-time passcode", "482913"},
	{"use 571\u00a0396 as your sign-in code", "571\u00a0396"},
	// A code word as far after the code as it may stand: 40 bytes.
	{"use 615283 as the number to type in your passcode box", "615283"},
	{"use 8304\u00a07162 as the number to type in your sign-in box", "8304\u00a07162"},
	{"your verification code is 739201 thanks", "739201"},
	{"sign in at https://user:pa55wordXyz@host.example/x today", "pa55wordXyz"},
	{"reset https://host.example/r/aB3dE5fG7hI9jK1lM3nO5pQ now", "aB3dE5fG7hI9jK1lM3nO5pQ"},
	{"go https://host.example/r?token=Qz8SecretVal now", "Qz8SecretVal"},
}

var cutFiller = []string{"hello there friend,", "see you at lunch.", "the quarterly report is attached",
	"thanks again", "日本語のテキストです", "\u00a0", " ", "\u3000", "and", "regards"}

// fragments are the runs of four characters of s.
func fragments(s string) []string {
	r := []rune(s)
	var out []string
	for i := 0; i+4 <= len(r); i++ {
		out = append(out, string(r[i:i+4]))
	}
	return out
}

// For every place a text can be cut, the helper shows no four characters of a secret that
// redacting the whole text hides: what it leaves at the end was judged with enough of what
// followed. Texts are assembled from secrets and filler, plain and Unicode spaced.
func TestRedactCutEveryPosition(t *testing.T) {
	r := rand.New(rand.NewPCG(11, 12))
	for range 120 {
		var b strings.Builder
		var secrets []cutSecret
		for range 4 + r.IntN(6) {
			if r.IntN(2) == 0 {
				s := cutSecrets[r.IntN(len(cutSecrets))]
				secrets = append(secrets, s)
				b.WriteString(s.text)
			} else {
				b.WriteString(cutFiller[r.IntN(len(cutFiller))])
			}
			b.WriteString([]string{" ", "\u00a0", " ", "\n"}[r.IntN(4)])
		}
		whole := b.String()
		full := redact(whole)
		var hidden []string
		for _, s := range secrets {
			for _, f := range fragments(s.hidden) {
				if !strings.Contains(full, f) { // a code word before a spaced card can show some
					hidden = append(hidden, f)
				}
			}
		}
		for i := range len(whole) + 1 {
			if i < len(whole) && !utf8.RuneStart(whole[i]) {
				continue
			}
			out := redactCut(whole[:i], true)
			for _, f := range hidden {
				if strings.Contains(out, f) {
					t.Fatalf("cut at %d of %q:\n shows %q in %q", i, whole, f, out)
				}
			}
			if !strings.HasPrefix(redact(whole[:i]), out) {
				t.Fatalf("cut at %d of %q: %q is not the start of the redacted cut text", i, whole, out)
			}
		}
	}
}

// Uncut text is redacted whole. Cut text loses what could change with the rest, back to white
// space where there is some, and needs none: text with no spaces is cut all the same.
func TestRedactCut(t *testing.T) {
	if got := redactCut("code 482913 ok", false); got != "code [code] ok" {
		t.Errorf("uncut: %q", got)
	}
	long := strings.Repeat("word ", 60)
	got := redactCut(long+"https://user:pa55w", true)
	if strings.Contains(got, "http") || strings.Contains(got, "pa55") || len([]rune(got)) > len(long)-cutMargin+1 {
		t.Errorf("link at the end: %q", got)
	}
	if strings.HasSuffix(got, " ") || !strings.HasSuffix(got, "word") {
		t.Errorf("not back to a whole word: %q", got[len(got)-20:])
	}
	jp := strings.Repeat("日本語のテキスト", 40)
	if got := redactCut(jp, true); utf8.RuneCountInString(got) != utf8.RuneCountInString(jp)-cutMargin {
		t.Errorf("no spaces: %d of %d characters", utf8.RuneCountInString(got), utf8.RuneCountInString(jp))
	}
}

// Where text is cut before it is redacted, what shows at the end was judged with the rest
// still to come: a snippet whose code word is past its cut, an attachment name cut inside an
// SSN, a body cut inside a spaced card number.
func TestCutThenRedactSurfaces(t *testing.T) {
	pre := strings.Repeat("Hello, here is the note you asked for. ", 3)
	for _, snip := range []string{
		pre + "Enter 482913 to confirm, it is your…", // the code word is past the cut
		pre + "Enter 482913 to confirm, it is your one-time passcode for the account settings page…",
	} {
		c := conversationOut("INBOX", pbmail.Conversation{Snippet: snip}, nil)
		if strings.Contains(c.Snippet, "4829") || !strings.HasSuffix(c.Snippet, "…") || utf8.RuneCountInString(c.Snippet) > maxSnippet+1 {
			t.Errorf("snippet: %q", c.Snippet)
		}
	}
	if c := conversationOut("INBOX", pbmail.Conversation{Snippet: "Short and whole"}, nil); c.Snippet != "Short and whole" {
		t.Errorf("whole snippet: %q", c.Snippet)
	}

	// A token link that redaction shrinks brings the cut's end within the name shown.
	prefix := "https://a.test/" + strings.Repeat("Ab1", 330) + " "
	name := prefix + strings.Repeat("x", maxNameRedacted-len(prefix)-9) + " 212-67-4038.pdf"
	m := messageHeaders(pbmail.Message{Attachments: []pbmail.Attachment{{Name: name}}})
	if got := m.Attachments[0].Name; strings.Contains(got, "212-6") || !strings.HasSuffix(got, cutMark) {
		t.Errorf("attachment name ends %q", got[max(0, len(got)-40):])
	}

	body := strings.Repeat("Words of the message. ", 50) + "Charged to card 4539 1488"
	r := job{Source: body, Redact: true, Cut: true}.run()
	if strings.Contains(r.Text, "4539") || strings.Contains(r.Text, "1488") {
		t.Errorf("body ends %q", r.Text[max(0, len(r.Text)-60):])
	}
	if r := (job{Source: "Charged to card 4539 1488", Redact: true}).run(); r.Text != "Charged to card 4539 1488" {
		t.Errorf("whole body: %q", r.Text)
	}
}
