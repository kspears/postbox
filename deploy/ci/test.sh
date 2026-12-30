#!/usr/bin/env bash
# Integration test: brings up the test stack and drives Postbox the way a browser would.
# Needs docker with compose v2 and openssl on the host. Run from anywhere:
#   deploy/ci/test.sh
set -euo pipefail

cd "$(dirname "$0")"
export COMPOSE_PROGRESS=quiet
# This script tears its stack down with its volumes at the end. Pin which stack that is, so a
# COMPOSE_PROJECT_NAME or COMPOSE_FILE left in the caller's environment (say, the dev stack's)
# can never point it at another one.
export COMPOSE_PROJECT_NAME=postbox-ci
unset COMPOSE_FILE
# Every seeded account shares it. Hex only, so it needs no quoting anywhere.
SEED_PASSWORD="ci-$(openssl rand -hex 12)"
export SEED_PASSWORD
POSTBOX_PASSKEY_KEY=$(openssl rand -base64 32)
export POSTBOX_PASSKEY_KEY
# The account API's shared key, for mailctl and Postbox.
POSTBOX_ACCOUNT_API_KEY=$(openssl rand -base64 32)
export POSTBOX_ACCOUNT_API_KEY

cleanup() {
	status=$?
	if [ "$status" -ne 0 ] || [ -n "${CI_SHOW_LOGS:-}" ]; then
		echo "--- container logs ---" >&2
		docker compose --profile tools logs --no-color --tail 200 >&2 || true
	fi
	docker rm --force postbox-ci-outage >/dev/null 2>&1 || true
	docker compose --profile tools down --volumes --remove-orphans >/dev/null 2>&1 || true
	exit "$status"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

step "build images"
docker compose --profile tools pull --ignore-buildable --quiet &
pull=$!
docker compose --profile tools build --quiet
wait "$pull" || fail "could not pull the pinned images"

step "start the stack and seed the mailboxes"
docker compose up --detach
./accounts.sh
./seed.sh
# 60 one-message conversations for the paging test: more than one page of 50. Written straight
# into the mailbox; the dovecot image has a shell with printf and nothing else.
docker compose exec -T dovecot sh -c '
	i=1
	while [ $i -le 60 ]; do
		printf "From: Sender %d <sender%d@example.org>\r\nTo: paging@example.test\r\nSubject: Paging %02d\r\nMessage-ID: <paging-%d@example.org>\r\nDate: Mon, 2 Nov 2026 %02d:%02d:00 +0000\r\n\r\nMessage %d.\r\n" $i $i $i $i $((i / 60)) $((i % 60)) $i |
			doveadm save -u paging@example.test -m INBOX || exit 1
		i=$((i + 1))
	done'

step "the seeded accounts can sign in to dovecot, and a wrong password cannot"
docker compose exec -T -e SEED_PASSWORD dovecot sh -c 'doveadm auth test alice@example.test "$SEED_PASSWORD"' >/dev/null ||
	fail "alice could not authenticate"
if docker compose exec -T dovecot doveadm auth test alice@example.test wrong-password >/dev/null 2>&1; then
	fail "a wrong password was accepted"
fi

step "postbox refuses to start without POSTBOX_IMAP_ADDR"
out=$(docker run --rm -e POSTBOX_SMTP_ADDR=postfix:465 -e POSTBOX_PUBLIC_URL=https://mail.example.test postbox:ci serve 2>&1) &&
	fail "postbox started without POSTBOX_IMAP_ADDR"
[ "$out" = "error: POSTBOX_IMAP_ADDR is required (host:port)" ] || fail "unexpected start-up error: $out"

step "postbox starts with only the three required settings, and /healthz answers ok"
docker compose up --detach postbox-minimal
# The browser image is the one container here with an HTTP client; its health test waits for
# Postbox to listen, then expects 200 and "ok" on the default port.
docker compose run --rm -T -e POSTBOX_URL=http://postbox-minimal:8080 e2e --project main --grep "health check"

step "browser tests"
docker compose run --rm -T e2e --project main --project restart-before --project passkey-before

step "criterion 4: postbox.db holds no account password, in plain text, base64 or hex"
# keyholder has a passkey and a session open by now; every account shares SEED_PASSWORD.
db=$(mktemp -d)
docker compose cp postbox:/data/postbox/. "$db" >/dev/null
[ -n "$(ls "$db")" ] || fail "no state copied from postbox"
found=
for form in \
	"$SEED_PASSWORD" \
	"$(printf %s "$SEED_PASSWORD" | base64)" \
	"$(printf %s "$SEED_PASSWORD" | base64 | tr '+/' '-_' | tr -d '=')" \
	"$(printf %s "$SEED_PASSWORD" | od -An -tx1 | tr -d ' \n')" \
	"$(printf %s "$SEED_PASSWORD" | od -An -tx1 | tr -d ' \n' | tr a-f A-F)"; do
	grep -a -r -q -F -- "$form" "$db" && found="$form"
done
find "$db" -delete
[ -z "$found" ] || fail "postbox.db contains the password as $found"
echo "postbox.db: no password found"

step "criterion 5: postbox passkeys clear lets the password in again"
out=$(docker compose exec -T postbox postbox passkeys clear guarded@example.test)
[ "$out" = "Cleared 1 passkeys for guarded@example.test. Require passkey is off." ] ||
	fail "unexpected passkeys clear output: $out"
echo "$out"
docker compose run --rm -T e2e --project passkey-after

step "criterion 2: the blocked sign-in never reached dovecot"
# The throttling test failed five times from 203.0.113.20, then was blocked. Postbox passes the
# address on with ID, so dovecot logs it as rip=. A sixth line would mean the block leaked.
logins=$(docker compose logs --no-color dovecot | grep -c 'rip=203\.0\.113\.20,' || true)
[ "$logins" = 5 ] || fail "dovecot saw $logins logins from 203.0.113.20, want 5"
echo "dovecot saw 5 logins from 203.0.113.20"

step "criteria 12 and 13: nothing reached the sink but the images the reader allowed"
# The only request the sink may have seen is the remote photo of "Pictures 1" and "Pictures 2",
# loaded after "Always load from this sender". Anything else got past the sanitiser and the
# frame's policy.
unexpected=$(docker compose logs --no-color sink | grep -E '"(GET|POST|HEAD) ' | grep -vE '"GET /remote-[12]\.png ' || true)
[ -z "$unexpected" ] || fail "the sink was asked for something it should not have been: $unexpected"
echo "sink: no unexpected requests"

step "criterion 28: the banner shows while dovecot is down and clears when it is back"
docker compose run --detach --name postbox-ci-outage -T e2e --project outage >/dev/null
state() { docker exec postbox-ci-outage test -f "/e2e/.state/$1"; }
wait_state() {
	for _ in $(seq 240); do
		state "$1" && return 0
		docker inspect -f '{{.State.Running}}' postbox-ci-outage | grep -q true || break
		sleep 0.25
	done
	docker logs postbox-ci-outage >&2 || true
	fail "the outage test did not reach $1"
}
wait_state outage-ready
docker compose stop dovecot
wait_state outage-banner
docker compose start dovecot
docker exec postbox-ci-outage touch /e2e/.state/outage-restarted
status=$(docker wait postbox-ci-outage)
docker logs postbox-ci-outage 2>&1 | tail -5
docker rm postbox-ci-outage >/dev/null
[ "$status" = 0 ] || fail "the outage test failed"

step "criterion 28: an untrusted mail-server certificate stops sign-in"
docker compose up --detach postbox-untrusted
docker compose run --rm -T -e POSTBOX_URL=http://postbox-untrusted.localhost e2e --project untrusted
docker compose logs --no-color postbox-untrusted | grep -q 'certificate' || fail "postbox-untrusted did not log the certificate error"

step "criterion 20: with no special-use folders, the Sent copy goes to \"Sent Items\""
docker compose up --detach dovecot-plain postbox-plain
for _ in $(seq 50); do
	docker compose exec -T dovecot-plain doveadm mailbox create -u writer@example.test "Sent Items" 2>/dev/null && break
	sleep 0.2
done
docker compose run --rm -T -e POSTBOX_URL=http://postbox-plain.localhost e2e --project plain

step "criterion 7: sessions survive a restart; a changed password signs the session out"
changed="changed-$(openssl rand -hex 8)"
printf '%s\n%s\n' "$changed" "$changed" | docker compose exec -T admin mailctl mailbox passwd changer@example.test >/dev/null
# Criterion 24, restart half: a message sent just before the restart is still in its undo
# window when Postbox stops, so it must stay in Drafts and never be delivered.
docker compose run --rm -T e2e --project send-before-restart
docker compose restart postbox
docker compose run --rm -T e2e --project restart-after

step "app passwords criterion 21: with mailctl stopped, Settings says so and mail still works"
docker compose stop admin
# --no-deps, or compose starts admin again as one of Postbox's dependencies.
docker compose run --rm --no-deps -T e2e --project account-down
docker compose start admin
# The next step's tests call the account API.
for _ in $(seq 50); do
	docker compose exec -T admin mailctl domain list >/dev/null 2>&1 && break
	sleep 0.2
done

step "mail MCP server (mail-mcp criteria 1 to 9, 11, 13 to 18, 20 and 25)"
# App passwords from mailctl, kept in variables and passed to the tests in the environment;
# never printed. The password is the last line of mailctl's output.
app_password() {
	docker compose exec -T admin mailctl app-password add "$1" --name "$2" ${3:+"$3"} | tail -n 1
}
MCP_FORM_PW=$(app_password mcpform@example.test stack --delete)
MCP_THROTTLE_PW=$(app_password mcpthrottle@example.test stack --delete)
MCP_SHARED_PW1=$(app_password mcpshared@example.test one --delete)
MCP_SHARED_PW2=$(app_password mcpshared@example.test two)
MCP_FOLDERS_PW=$(app_password mcpfolders@example.test stack --delete)
# The read tools work without "Can delete mail".
MCP_READ_PW=$(app_password mcpread@example.test stack)
MCP_PAGING_PW=$(app_password mcppaging@example.test stack)
# Moving needs "Can delete mail"; mcpmove also has a password without it, for criterion 14.
MCP_MOVE_PW=$(app_password mcpmove@example.test stack --delete)
MCP_MOVE_RO_PW=$(app_password mcpmove@example.test readonly)
MCP_RESTORE_PW=$(app_password mcprestore@example.test stack --delete)
MCP_KEPT_PW=$(app_password mcpkept@example.test stack --delete)
MCP_FORGE_PW=$(app_password mcpforge@example.test stack --delete)
MCP_LIMIT_PW=$(app_password mcplimit@example.test stack --delete)
MCP_DRAFT_PW=$(app_password mcpdraft@example.test stack --delete)
MCP_SUMMARY_PW=$(app_password mcpsummary@example.test stack --delete)
MCP_UNSUB_PW=$(app_password mcpunsub@example.test stack --delete)
MCP_JUNK_PW=$(app_password mcpjunk@example.test stack --delete)
MCP_REPLAY_PW=$(app_password mcpreplay@example.test stack --delete)
MCP_REPLAY_RO_PW=$(app_password mcpreplay@example.test readonly)
MCP_TRIAGE_PW=$(app_password mcptriage@example.test stack --delete)
export MCP_FORM_PW MCP_THROTTLE_PW MCP_SHARED_PW1 MCP_SHARED_PW2 MCP_FOLDERS_PW MCP_READ_PW MCP_PAGING_PW \
	MCP_MOVE_PW MCP_MOVE_RO_PW MCP_RESTORE_PW MCP_KEPT_PW MCP_FORGE_PW MCP_LIMIT_PW MCP_DRAFT_PW MCP_SUMMARY_PW MCP_UNSUB_PW MCP_JUNK_PW \
	MCP_REPLAY_PW MCP_REPLAY_RO_PW MCP_TRIAGE_PW
mcp_mail() { # mailbox subject n
	printf "From: Mover %s <mover%s@example.org>\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <%s-%s@example.org>\r\n\r\nBody.\r\n" \
		"$3" "$3" "$1" "$2" "${1%@*}" "$3" | docker compose exec -T dovecot doveadm save -u "$1" -m INBOX
}
for n in 1 2; do mcp_mail mcpmove@example.test "Move me $n" $n; done
for n in 1 2 3; do mcp_mail mcprestore@example.test "Restore $n" $n; done
mcp_mail mcpkept@example.test "Keep me" 1
mcp_mail mcpdraft@example.test "Lunch plans" 1
for n in 1 2 3; do mcp_mail mcpsummary@example.test "Summary $n" $n; done
# Criterion 24: one message meeting every unsubscribe condition, with its address at the test
# listener; one with only a mailto: address; one whose signature leaves out
# List-Unsubscribe-Post. The test stack has no spam filter, so Authentication-Results is
# written here.
mcp_unsub_mail() { # n subject list-unsubscribe signed-headers
	printf "From: Shop <news@shop.example>\r\nTo: mcpunsub@example.test\r\nSubject: %s\r\nMessage-ID: <mcpunsub-%s@shop.example>\r\nList-Unsubscribe: %s\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nDKIM-Signature: v=1; a=rsa-sha256; d=shop.example; s=s1;\r\n\th=%s; bh=x; b=y\r\nAuthentication-Results: mx.example.test; dkim=pass header.d=shop.example header.s=s1\r\n\r\nDeals.\r\n" \
		"$2" "$1" "$3" "$4" | docker compose exec -T dovecot doveadm save -u mcpunsub@example.test -m INBOX
}
mcp_unsub_mail 1 "Weekly deals" "<mailto:u@shop.example>, <https://unsub.example.test/u/one>" From:To:Subject:List-Unsubscribe:List-Unsubscribe-Post
mcp_unsub_mail 2 "Mailto only" "<mailto:u@shop.example>" From:To:Subject:List-Unsubscribe:List-Unsubscribe-Post
mcp_unsub_mail 3 "Unsigned post" "<https://unsub.example.test/u/three>" From:To:Subject:List-Unsubscribe
for n in 1 2 3 4 5; do mcp_mail mcplimit@example.test "Limit $n" $n; done
for n in 1 2 3 4 5; do mcp_mail mcpreplay@example.test "Replay $n" $n; done
for n in 1 2 3 4 5 6; do mcp_mail mcptriage@example.test "Triage $n" $n; done
for n in $(seq 21); do mcp_mail mcpjunk@example.test "Junk me $n" $n; done
# Criterion 18: an encoded line break in the subject, then a line shaped like a log entry.
mcp_mail mcpforge@example.test '=?utf-8?Q?Invoice=0A=7B=22id=22=3A=2220261209-forgedxxxx=22=2C=22action=22=3A=22moved=22=2C=22state=22=3A=22done=22=7D?=' 1
# 60 one-message conversations for criterion 11, as for Postbox's paging test.
docker compose exec -T dovecot sh -c '
	i=1
	while [ $i -le 60 ]; do
		printf "From: Pager %d <pager%d@example.org>\r\nTo: mcppaging@example.test\r\nSubject: MCP paging %02d\r\nMessage-ID: <mcppaging-%d@example.org>\r\n\r\nMessage %d.\r\n" $i $i $i $i $i |
			doveadm save -u mcppaging@example.test -m INBOX || exit 1
		i=$((i + 1))
	done'
# A folder with the server's name, which list_folders must leave out, and two Inbox
# messages, one of them read.
docker compose exec -T dovecot doveadm mailbox create -u mcpfolders@example.test Claude
for n in 1 2; do
	printf "From: a@example.org\r\nTo: mcpfolders@example.test\r\nSubject: Folder test %d\r\nMessage-ID: <mcpfolders-%d@example.org>\r\n\r\nBody.\r\n" $n $n |
		docker compose exec -T dovecot doveadm save -u mcpfolders@example.test -m INBOX
done
docker compose exec -T dovecot doveadm flags add -u mcpfolders@example.test '\Seen' mailbox INBOX uid 1
# A log message written today before the log had its own folder, which the first logged call
# must move there.
printf 'From: mcpfolders@example.test\r\nSubject: Activity log: old\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n{"id":"%s-aaaaaaaaaa","time":"%s","action":"folder_created","state":"done"}\r\n' \
	"$(date -u +%Y%m%d)" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" |
	docker compose exec -T dovecot doveadm save -u mcpfolders@example.test -m Claude
docker compose exec -T dovecot doveadm flags add -u mcpfolders@example.test '$MailMCPLog' mailbox Claude all
mcp_test() {
	docker compose run --rm -T -e MCP_URL=http://postbox-mcp:8080 -e MCP_LIMIT_URL=http://postbox-mcp-limited:8080 \
		-e MCP_FORM_PW -e MCP_THROTTLE_PW -e MCP_SHARED_PW1 -e MCP_SHARED_PW2 -e MCP_FOLDERS_PW \
		-e MCP_READ_PW -e MCP_PAGING_PW -e MCP_MOVE_PW -e MCP_MOVE_RO_PW -e MCP_RESTORE_PW \
		-e MCP_KEPT_PW -e MCP_FORGE_PW -e MCP_LIMIT_PW -e MCP_DRAFT_PW -e MCP_SUMMARY_PW -e MCP_UNSUB_PW -e MCP_JUNK_PW \
		-e MCP_REPLAY_PW -e MCP_REPLAY_RO_PW -e MCP_TRIAGE_PW \
		go go test -count=1 -tags stacktest "$@" ./internal/mailmcp/mcpstack/
}
mcp_test -skip '^(TestDailyLimitAfterRestart|TestSummaryExpiry)$'
# Criterion 17: the count comes from the log, so a restart does not reset it.
docker compose restart postbox-mcp-limited >/dev/null
mcp_test -run '^TestDailyLimitAfterRestart$'
# Moves the limited server's clock 31 days, so it runs after the same-day check above.
mcp_test -run '^TestSummaryExpiry$'
# Criteria 1 and 4: nothing for mcpform reached dovecot. Criterion 3: five refused logins for
# mcpthrottle did, and the blocked sixth did not.
dovecot_log=$(docker compose logs --no-color dovecot)
n=$(grep 'imap-login' <<<"$dovecot_log" | grep -c 'user=<mcpform@example.test>' || true)
[ "$n" = 0 ] || fail "dovecot saw $n logins for mcpform, want none"
n=$(grep 'imap-login' <<<"$dovecot_log" | grep 'user=<mcpthrottle@example.test>' | grep -vc 'Logged in' || true)
[ "$n" = 5 ] || fail "dovecot saw $n refused logins for mcpthrottle, want 5"
echo "dovecot: no login for mcpform, 5 refused for mcpthrottle"
# Criterion 25: the server's log holds no subject, sender or app password it handled.
mcp_log=$(docker compose logs --no-color postbox-mcp postbox-mcp-limited)
for secret in "Quarterly figures enclosed" "Garden plans" "MCP paging" "Move me" "Keep me" Invoice \
	"An old newsletter" "Looks like spam" mover1@example.org hidden-sender@example.org \
	word-sender@example.org pager1@example.org "$MCP_FORM_PW" "$MCP_THROTTLE_PW" "$MCP_SHARED_PW1" \
	"$MCP_SHARED_PW2" "$MCP_FOLDERS_PW" "$MCP_READ_PW" "$MCP_PAGING_PW" "Limit 1" "$MCP_MOVE_PW" \
	"$MCP_MOVE_RO_PW" "$MCP_RESTORE_PW" "$MCP_KEPT_PW" "$MCP_FORGE_PW" "$MCP_LIMIT_PW" \
	"$MCP_DRAFT_PW" "$MCP_SUMMARY_PW" "$MCP_UNSUB_PW" "$MCP_JUNK_PW" "$MCP_REPLAY_PW" "$MCP_REPLAY_RO_PW" "$MCP_TRIAGE_PW" "Junk me" "Weekly deals" news@shop.example "Lunch plans" "Noon works" "Trash newsletters"; do
	grep -qF -- "$secret" <<<"$mcp_log" && fail "the postbox-mcp log holds a seeded value or an app password"
done
echo "postbox-mcp log: no subjects, senders or app passwords"
# Criterion 24: the listener saw one POST, the one-click one, and nothing for the other two.
unsub_log=$(docker compose logs --no-color unsub)
n=$(grep -c 'POST ' <<<"$unsub_log" || true)
[ "$n" = 1 ] || fail "the unsubscribe listener saw $n requests, want 1"
grep -qF 'POST /u/one application/x-www-form-urlencoded List-Unsubscribe=One-Click' <<<"$unsub_log" ||
	fail "the unsubscribe request was not the one-click POST"
echo "unsubscribe listener: one one-click POST"

step "criterion 7: session lifetimes (moves the clock, so last)"
docker compose run --rm -T e2e --project clock

printf '\nall checks passed\n'
