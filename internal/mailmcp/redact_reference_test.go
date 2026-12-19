package mailmcp

import (
	"regexp"
	"strings"
)

// The link redaction of origin/main before this branch, kept as the reference the branch's
// must never show more than (see FuzzRedactLinks): its link expression and redactURL, as they
// were. looksLikeToken is unchanged, so it is shared.

var referenceURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'()\[\]]+`)

func referenceRedactLinks(s string) string {
	return referenceURL.ReplaceAllStringFunc(s, referenceRedactURL)
}

func referenceRedactURL(u string) string {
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
