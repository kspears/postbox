# Patched copy of go-imap

This directory is github.com/emersion/go-imap/v2 v2.0.0-beta.10, copied whole from the Go module
cache: verbatim except `imapclient/fetch.go` and `internal/imapwire/decoder.go`. `go.mod` at the
repository root points the module at it:

    replace github.com/emersion/go-imap/v2 => ./third_party/go-imap

## Why

An answer the library cannot parse ends the connection, so one message whose BODYSTRUCTURE it did
not understand failed the FETCH of a whole list. Three answers that dovecot 2.4.5 gives for received
mail did that:

- A `message/global` part. The library reads an envelope and a nested structure for it, as RFC 9051
  has it; dovecot describes it as a basic part, without them.
- A parameter with an empty name, in a Content-Type or Content-Disposition. The library took the
  empty name for none read yet, and so its value for the name.
- A THREAD answer for replies about 1,000 deep. The library stopped at 1,000 nested lists; dovecot
  itself stops nesting there, but gives up to 1,003 (measured with chains of up to 9,000 replies).

## The patch

In `imapclient/fetch.go`:

- `readBodyType1part` reads an envelope only where a list follows the size. In a basic part a string
  or NIL does. Both forms are accepted, for `message/rfc822` too.
- `readBodyFldParam` remembers that it has read a name apart from the name itself.
- `handleFetch` leaves an ENVELOPE or BODYSTRUCTURE it cannot parse nil, skips the rest of the value
  and goes on. A failed read, or a value whose end cannot be told, still ends the connection.

In `internal/imapwire/decoder.go`, for these: `PeekSpecial`, a count of open parentheses
(`Parens`), and `DiscardValueFrom`, which skips a value up to its last one. Strings are skipped as
strings, so nothing a sender writes in one is read as part of the answer. `maxListDepth` is 2000.

To see it, compare with the module cache:

    diff -r "$(go env GOMODCACHE)/github.com/emersion/go-imap/v2@v2.0.0-beta.10" third_party/go-imap

v2.0.0-beta.10 is the latest release, and upstream's v2 branch has the same `fetch.go` (checked
2026-12-24).

## What this means for upkeep

- The `replace` names no version, so it applies to every go-imap version: a bump in `go.mod`
  changes nothing until this copy is replaced.
- govulncheck looks the module up by its replace path, so it no longer checks go-imap, and
  Dependabot ignores it. go-imap advisories must be checked by hand (the Go vulnerability database
  and the upstream repository's security advisories).

## Tests

`internal/mail/goimap_test.go` reads such answers, and structures that cannot be parsed, from a
scripted server. On the real dovecot, `e2e/tests/hostile.spec.ts` and
`internal/mailmcp/mcpstack/structure_test.go` use webmail and the MCP tools with such mail in the
Inbox. All fail without the `replace`.

## Removing it

When an upstream release reads all three: delete this directory, the `replace` line in
`go.mod` and the go-imap entry under `ignore` in `.github/dependabot.yml`, then bump go-imap and run
`go mod tidy`. `TestUnparsedStructure` then fails unless the release also keeps one message that
cannot be parsed from failing the others, which is worth keeping the copy for.
