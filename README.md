# Postbox

A web mail client in one container. Postbox talks IMAP and SMTP submission to the mail server
you already run and keeps no copy of your mail.

Status: feature-complete for its first release, not yet released. Postbox signs in with the
mail password or a passkey, shows conversations with search and keyboard shortcuts, organises
mail across folders, and writes plain or rich messages with attachments, identities and an undo
window for sending. The specification is [docs/specs/postbox.md](docs/specs/postbox.md).

## Configuration

Postbox is configured with environment variables and exits at start-up with an error naming
the variable when a required one is missing or malformed.

| Variable | Required | Meaning |
| --- | --- | --- |
| `POSTBOX_IMAP_ADDR` | yes | IMAP server, `host:port`. |
| `POSTBOX_SMTP_ADDR` | yes | Submission server, `host:port`. |
| `POSTBOX_PUBLIC_URL` | yes | The `https://` URL users open, with no path. `http://` is accepted only for `localhost` and names under `.localhost`. |
| `POSTBOX_STATE` | no | State directory. Default `/data/postbox`. |
| `POSTBOX_LISTEN` | no | HTTP listen address. Default `:8080`. |
| `POSTBOX_CLIENT_IP_HEADER` | no | Request header that carries the real client IP, set by the reverse proxy. Requires `POSTBOX_TRUSTED_PROXY`. |
| `POSTBOX_TRUSTED_PROXY` | with the header | The reverse proxy's IP address (one address, not a network). The header is believed only on connections from it. |
| `POSTBOX_CA_FILE` | no | PEM file of extra certificate authorities trusted for the mail server. |
| `POSTBOX_PASSKEY_KEY` | no | 32 random bytes in base64 (`openssl rand -base64 32`). Lets passkeys without the PRF extension (1Password, Bitwarden) sign in by encrypting their stored passwords with it. Keep it secret and apart from the state directory; changing it breaks those passkeys until they are added again. |
| `POSTBOX_ACCOUNT_API_URL` | no | Base URL of mailstack's account API (`mailctl serve` with `MAILCTL_API_LISTEN`), such as `http://admin:8081`. Turns on the "App passwords" and "Change password" sections of Settings; unset, neither is shown. |
| `POSTBOX_ACCOUNT_API_KEY` | with the URL | The account API's shared key, the same text as mailctl's `MAILCTL_API_KEY_FILE` holds. Keep it secret. |

Postbox speaks plain HTTP; put a reverse proxy that terminates TLS in front of it. When
`POSTBOX_CLIENT_IP_HEADER` is set, the header is believed only on connections from
`POSTBOX_TRUSTED_PROXY`; from any other peer Postbox uses the connection's own address.

Postbox never signs in with a password of the form of an app password (16 lower-case letters
in four hyphenated groups, `abcd-efgh-ijkl-mnop`): it is a failed attempt, without asking the
mail server. An account password of that form must be changed by an admin.

`GET /healthz` returns `200` with the body `ok` while the process is up.

## Deployment

The image is `ghcr.io/kspears/postbox`, for linux/amd64 and linux/arm64, published from each
version tag once the full check passes. GitHub creates the package private; make it public in
its package settings for others to pull it. The image runs as an unprivileged user.

```yaml
services:
  postbox:
    image: ghcr.io/kspears/postbox:1.0
    restart: unless-stopped
    environment:
      POSTBOX_IMAP_ADDR: mail.example.com:993
      POSTBOX_SMTP_ADDR: mail.example.com:465
      POSTBOX_PUBLIC_URL: https://webmail.example.com
      POSTBOX_CLIENT_IP_HEADER: X-Forwarded-For
      POSTBOX_TRUSTED_PROXY: 172.20.0.2   # the proxy's fixed address on the shared network
      POSTBOX_PASSKEY_KEY: ${POSTBOX_PASSKEY_KEY}   # optional; see below
    volumes:
      - postbox:/data/postbox
    # Port 8080, on a network shared only with the reverse proxy: see below.
    networks: [proxy]

volumes:
  postbox:

networks:
  proxy:
```

**The reverse proxy** must serve Postbox at the root of `POSTBOX_PUBLIC_URL` over HTTPS and
not buffer responses on `/api/events`, which is a stream of server-sent events. Postbox reads
the client's address from the last entry of the header named by `POSTBOX_CLIENT_IP_HEADER`,
the one the proxy nearest Postbox adds; behind a CDN, have that proxy set the header to the real
address. Postbox believes the header only from `POSTBOX_TRUSTED_PROXY`, so give the proxy a
fixed address on the shared network (Postbox will not start with the header set and no proxy
address); a container that reaches port 8080 directly is then counted at its own address.

**The mail server** needs IMAP over implicit TLS (port 993, not STARTTLS on 143) and
submission over implicit TLS on 465 or STARTTLS on another port, with a certificate Postbox
trusts (add `POSTBOX_CA_FILE` for a private authority), and IMAP `THREAD` and `SORT`, which
Dovecot has.
Postbox works best when the mail server:

- marks the special folders (`\Archive`, `\Trash`, `\Drafts`, `\Sent`, `\Junk`); without
  them Postbox falls back to common folder names,
- indexes message bodies for full-text search, so body search is fast,
- trusts the Postbox container's address to forward the person's own address, so the mail
  server's limits and logs see people rather than Postbox: Dovecot's `login_trusted_networks`
  for the IMAP `ID` command's `x-originating-ip`, and Postfix's `smtpd_authorized_xclient_hosts`
  for `XCLIENT` on submission. Without this, every sign-in looks like it comes from Postbox,
  and the mail server's own throttling counts everyone together.

**State.** `/data/postbox/postbox.db` holds settings, identities, collected addresses, passkeys
and sessions, never mail. Losing it signs everyone out and forgets their settings and passkeys.
It is SQLite in WAL mode: back it up with Postbox stopped, or from an atomic snapshot of the
volume, copying `postbox.db` with its `-wal` file. A copy of it alone reveals no account
password.

**Passkeys** work for passkey providers with the WebAuthn PRF extension. For providers without
it, such as Bitwarden, or that report it and then give no usable output, such as 1Password's
browser extension, set `POSTBOX_PASSKEY_KEY` (see Configuration) and keep it
away from the state volume and its backups: the two together reveal the passwords stored for
those passkeys.

**A person who lost their passkey** while "Require passkey" was on is let back in by the
operator:

```sh
docker compose exec postbox postbox passkeys clear person@example.com
```

It prints `Cleared <n> passkeys for <address>. Require passkey is off.`, ends that account's
passkey sessions, and needs only `POSTBOX_STATE`.

## Mail MCP server

The image also holds `postbox-mcp`, an MCP server that lets Claude read one mailbox per
connector, signed in with an app password. Its specification is
[docs/specs/mail-mcp.md](docs/specs/mail-mcp.md).

This release reads only. Its tools are `list_folders`, `list_conversations`, `search`,
`read_conversation` and `set_flags`, which marks mail read or flagged. Moving, drafting, the
activity log and the cleanup summary come in the next release.

### Connect a mailbox

1. In Postbox Settings, create an app password named for the connector. Tick "Can delete mail"
   now, so the connector keeps working when the tools that move mail arrive. Leave "Can send
   mail" unticked: the server has no send tool, and nothing is gained by the permission.
2. In claude.ai, add a custom connector. Its address is `https://mailmcp.thespears.com/mcp/`
   followed by the mailbox's email address, for example
   `https://mailmcp.thespears.com/mcp/kevin@example.com`. On the screen after "Continue",
   choose the API key sign-in, paste the app password as the key, and have it sent as
   `Authorization: Bearer`.
3. A second mailbox is a second connector, with its own address and app password.
4. claude.ai does not let a connector's sign-in be edited. To change the app password, remove
   the connector and add it again.

Add the connector in claude.ai, which makes it available in Claude Code and the desktop app
through the account. Do not put the app password in a local configuration file: an agent that
can read the file holds the password, and with "Can delete mail" the password can do more
against the mail server directly than this server allows. On a Team or Enterprise plan a
connector's key is shared by the whole organization, so this sign-in suits personal plans.

The server runs with these settings, beside `POSTBOX_IMAP_ADDR`, `POSTBOX_LISTEN`,
`POSTBOX_CLIENT_IP_HEADER`, `POSTBOX_TRUSTED_PROXY` and `POSTBOX_CA_FILE`, which mean what they
mean for Postbox:

| Variable | Default | Meaning |
|---|---|---|
| `POSTBOX_MCP_DAILY_LIMIT` | `200` | Counted actions allowed per mailbox per UTC day. |
| `POSTBOX_MCP_FOLDER` | `Claude` | The server's own folder in each mailbox. |
| `POSTBOX_MCP_OWN_NAME` | none | The mail server's public host name, which unsubscribe requests never go to. |

Run it with `--entrypoint postbox-mcp` and no command. The mail server must list the server's
address in dovecot's `login_trusted_networks`: the server sends a made-up address per mailbox
in place of the caller's, so one mailbox's wrong passwords slow only that mailbox's sign-ins.

Body text sent to Claude leaves out what Postbox's rendering hides from a person: the `hidden`
attribute, and `display:none`, `visibility:hidden` or a zero font size set in a style attribute
or by a style sheet rule whose selector is a plain tag, class or id, outside `@media` or under
`@media screen` or `all`. Text hidden by a more complex selector or another media query is
sent. A conversation's `snippet` is the one Postbox shows in its list, which can include text
the message hides.

## Development

Needs Go, Node, pnpm, [just](https://just.systems) and Docker.

```sh
just setup   # install dependencies
just dev     # Postbox on http://localhost:8026 with a test mail server and two mailboxes
just test    # Go unit tests
just check   # everything CI runs, including the browser tests in containers
```

`just dev` prints the seeded accounts; their password is generated on first run and kept in
`deploy/ci/.dev/password`. `reader@example.test` has a thread with a reply in Sent, messages
with remote and embedded images, and an attachment; `hostile@example.test` holds the hostile
HTML corpus from `testdata/hostile`; `organiser@example.test` has mail to archive, delete, move
and flag; `writer@example.test` is free to send from. `just dev-down` stops the stack and keeps its mail.

## Licence

AGPL-3.0. See [LICENSE](LICENSE).
