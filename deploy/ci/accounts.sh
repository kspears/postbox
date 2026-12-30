#!/usr/bin/env bash
# Adds the test accounts to mailctl, each with SEED_PASSWORD, unless it has them already: a
# password a test changed stays changed when `just dev` runs again. Finds the stack the way
# `docker compose` does: COMPOSE_PROJECT_NAME and COMPOSE_FILE, or this directory's
# compose.yaml.
#
# bench (mailbench), paging (a long list), changer (a password that changes mid-test) and
# hostile (the hostile HTML corpus) are filled directly by the tests and receive no mail, so
# postfix does not know them; nor collector, which has only a Sent folder written by seed.sh;
# nor signer, which only sends (identities). Of the accounts for the App passwords and Change
# password sections of Settings (appkeeper, applimit, appconfirm, pwchanger, pwrevoker and
# pwforms), only pwchanger receives mail. deep receives a message nested 16,000 parts deep, and
# malformed ones.
# The mail MCP server's accounts (mcp*) receive none either: the stack tests write their mail
# straight into dovecot.
set -euo pipefail

cd "$(dirname "$0")"
: "${SEED_PASSWORD:?the password of the seeded accounts; deploy/ci/test.sh and dev.sh set it}"

accounts="alice bob reader organiser writer bench paging changer hostile collector signer searcher keys keyholder plainkey halfprf badprf remover rotator guarded lasting confirmer appkeeper applimit appconfirm pwchanger pwrevoker pwforms mcpform mcpwrong mcpthrottle mcpshared mcpfolders mcpread mcppaging mcpmove mcprestore mcpkept mcpforge mcplimit mcpdraft mcpsummary mcpunsub mcpjunk mcpreplay mcptriage mcpheavy deep"

mailctl() { docker compose exec -T admin mailctl "$@"; }

# serve creates the store at start; until then every command fails.
for _ in $(seq 50); do
	mailctl domain list >/dev/null 2>&1 && break
	sleep 0.2
done
mailctl domain list | grep -qx example.test || mailctl domain add example.test >/dev/null

have=$(mailctl mailbox list | awk '{ print $1 }')
for user in $accounts; do
	grep -qx "$user@example.test" <<<"$have" && continue
	printf '%s\n%s\n' "$SEED_PASSWORD" "$SEED_PASSWORD" | mailctl mailbox add "$user@example.test" >/dev/null
done
