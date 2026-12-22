package mailmcp

import "strings"

// authResult is one result in an Authentication-Results header (RFC 8601): a method, its
// result, and the properties reported with it, such as header.d.
type authResult struct {
	method, result string
	props          map[string]string
}

// parseAuthResults reads an Authentication-Results header value into its results. Comments
// are dropped and quoted strings kept whole, so text inside another property's value, such as
// an smtp.mailfrom address, is never read as a result of its own.
func parseAuthResults(v string) []authResult {
	parts := splitOutsideQuotes(stripComments(v), ';')
	var out []authResult
	for _, part := range parts[1:] { // the first is the authserv-id
		fields := strings.Fields(tightenEquals(part))
		fields = joinQuoted(fields)
		if len(fields) == 0 {
			continue
		}
		method, result, ok := strings.Cut(fields[0], "=")
		if !ok {
			continue
		}
		r := authResult{method: strings.ToLower(method), result: strings.ToLower(unquote(result)), props: map[string]string{}}
		for _, f := range fields[1:] {
			if k, v, ok := strings.Cut(f, "="); ok {
				r.props[strings.ToLower(k)] = unquote(v)
			}
		}
		out = append(out, r)
	}
	return out
}

// dkimPass reports whether results hold a dkim=pass for the signature with domain d, selector
// s and signature value b: its header.d must equal d and, where it gives them, its header.s
// must equal s and its header.b must begin b (RFC 6008), so that a pass for one signature is
// not credited to another with the same domain and selector.
func dkimPass(results []authResult, d, s, b string) bool {
	for _, r := range results {
		if r.method != "dkim" || r.result != "pass" {
			continue
		}
		hd, ok := r.props["header.d"]
		if !ok || !strings.EqualFold(hd, d) {
			continue
		}
		if hs, ok := r.props["header.s"]; ok && !strings.EqualFold(hs, s) {
			continue
		}
		if hb, ok := r.props["header.b"]; ok && (hb == "" || !strings.HasPrefix(b, hb)) {
			continue
		}
		return true
	}
	return false
}

// stripComments replaces each comment, nested ones included, with a space; text inside quoted
// strings is kept.
func stripComments(v string) string {
	var b strings.Builder
	depth, quoted, escaped := 0, false, false
	for _, r := range v {
		switch {
		case escaped:
			escaped = false
			if depth == 0 {
				b.WriteRune(r)
			}
			continue
		case r == '\\' && (quoted || depth > 0):
			escaped = true
			if depth == 0 {
				b.WriteRune(r)
			}
			continue
		case quoted:
			if r == '"' {
				quoted = false
			}
			b.WriteRune(r)
			continue
		case r == '"' && depth == 0:
			quoted = true
		case r == '(':
			depth++
			continue
		case r == ')' && depth > 0:
			depth--
			if depth == 0 {
				b.WriteByte(' ')
			}
			continue
		}
		if depth == 0 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// splitOutsideQuotes splits v at sep where it is not inside a quoted string.
func splitOutsideQuotes(v string, sep rune) []string {
	var out []string
	start, quoted, escaped := 0, false, false
	for i, r := range v {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quoted:
			escaped = true
		case r == '"':
			quoted = !quoted
		case r == sep && !quoted:
			out = append(out, v[start:i])
			start = i + 1
		}
	}
	return append(out, v[start:])
}

// tightenEquals removes the folding white space CFWS allows around "=" outside quotes, so
// that each method=result and property=value is one field.
func tightenEquals(v string) string {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
	var b strings.Builder
	quoted, afterEq := false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !quoted && isSpace(c) {
			j := i
			for j < len(v) && isSpace(v[j]) {
				j++
			}
			if afterEq || j < len(v) && v[j] == '=' {
				i = j - 1
				continue
			}
		}
		if c == '"' {
			quoted = !quoted
		}
		afterEq = !quoted && c == '='
		b.WriteByte(c)
	}
	return b.String()
}

// joinQuoted rejoins fields that strings.Fields split inside a quoted string.
// It counts each field's quotes once and builds each joined field once, so the work grows with
// the fields' length, not with its square.
func joinQuoted(fields []string) []string {
	var out []string
	for i := 0; i < len(fields); i++ {
		odd := strings.Count(fields[i], `"`)%2 == 1
		if !odd || i+1 == len(fields) {
			out = append(out, fields[i])
			continue
		}
		var b strings.Builder
		b.WriteString(fields[i])
		for odd && i+1 < len(fields) {
			i++
			b.WriteByte(' ')
			b.WriteString(fields[i])
			odd = odd != (strings.Count(fields[i], `"`)%2 == 1)
		}
		out = append(out, b.String())
	}
	return out
}

func unquote(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return strings.ReplaceAll(v[1:len(v)-1], `\"`, `"`)
	}
	return v
}
