# Patched copy of go-message

This directory is github.com/emersion/go-message v0.18.2, copied whole from the Go module
cache: verbatim except `consumeComment` in `mail/header.go`. `go.mod` at the repository root points the module at it:

    replace github.com/emersion/go-message => ./third_party/go-message

## Why

`consumeComment` in `mail/header.go` built a comment one byte at a time with
`comment += p.s[:1]`, which copies the comment so far on every byte: time in the square of
the comment's length. `Header.MessageID` and `Header.MsgIDList` reach it through `skipCFWS`
for every comment around a message identifier, and go-imap calls them on the Message-ID and
In-Reply-To of every ENVELOPE, including the envelope of each attached message inside
BODYSTRUCTURE. A sender can write those fields: one comment of 480 KiB took 8.8 to 12.7 s, and
with an email attaching ten messages, each with 60 KiB comments in both fields, a folder
listing took 29 s and search and read went past their 30 s limit.

The change builds the comment in a `strings.Builder`. It returns the same comment, the same
`ok` and leaves the same input. The other parsing go-imap and Postbox call on sender-written
header text in this module (`parseAtomText`, `parseNoFoldLiteral`, `Header.Text`,
`textproto.ReadHeader`; addresses and dates are parsed by `net/mail`) was measured at 30, 120
and 480 KiB and grows linearly.

Upstream master and the latest release, v0.18.2, still have the quadratic line (checked
2026-12-19).

## The patch

```diff
--- a/mail/header.go
+++ b/mail/header.go
@@ -70,7 +70,7 @@
 	// '(' already consumed.
 	depth := 1
 
-	var comment string
+	var comment strings.Builder
 	for {
 		if p.empty() || depth == 0 {
 			break
@@ -85,13 +85,13 @@
 		}
 
 		if depth > 0 {
-			comment += p.s[:1]
+			comment.WriteByte(p.s[0])
 		}
 
 		p.s = p.s[1:]
 	}
 
-	return comment, depth == 0
+	return comment.String(), depth == 0
 }
 
 func (p *headerParser) parseAtomText(dot bool) (string, error) {
```

## What this means for upkeep

- The `replace` names no version, so it applies to every go-message version: a bump in
  `go.mod` changes nothing until this copy is replaced.
- govulncheck looks the module up by its replace path, so it no longer checks go-message, and
  Dependabot ignores it. go-message advisories must be checked by hand (the Go vulnerability
  database and the upstream repository's security advisories).

## Not fixed here

go-message's multipart reader nests in time that grows with the square of the depth: a message
2,000 parts deep took 0.58 s to read, 8,000 deep 9.6 s. Only webmail's reply, forward and opened
draft take a message's parts apart, through `compose.Parse`, which goes 100 levels down and no
further.

## Tests

`internal/mail/gomessage_test.go` keeps the original parsing (renamed, with `isMultibyte` inlined, otherwise as written) and checks that the
built `MessageID` and `MsgIDList` give the same ids and errors (on seeds, 20,000 generated
values and `FuzzMsgIDParse`) and parse a 480 KiB comment in linear time.
`TestAttachedEnvelopeCommentsLinear` in `internal/mail/headline_test.go` lists a message whose
BODYSTRUCTURE attaches ten messages with 60 KiB comments. Both cost tests fail without the
`replace`.

## Removing it

When an upstream release parses comments in linear time: delete this directory, the
`replace` line in `go.mod` and the go-message entry under `ignore` in
`.github/dependabot.yml`, the `COPY third_party/` line in the `Dockerfile`, then bump
go-message and run `go mod tidy`. The tests above stay; they then test the release.
