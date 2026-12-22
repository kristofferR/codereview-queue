#!/usr/bin/env bash
# Installs this checkout into a temporary directory and tries what a new user
# does first. It needs Go, and no GitHub or network.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
unset CRQ_REPO CRQ_SERVER_URL CRQ_SERVER_TOKEN CRQ_DIR CRQ_CONFIG XDG_STATE_HOME
# The Go caches stay where they are.
GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)"
export GOCACHE GOPATH HOME="$tmp/home"
mkdir -p "$HOME/.config/crq"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
has() { case "$1" in *"$2"*) ;; *) fail "expected '$2' in: ${1:0:400}" ;; esac; }
install() { CRQ_INSTALL_SOURCE_DIR="$root" CRQ_BIN_DIR="$tmp/bin" CRQ_SKILL_DIR="$tmp/skill" bash "$root/install.sh" 2>&1; }

out="$(install)"
has "$out" "crq serve install"
[ -f "$tmp/skill/SKILL.md" ] || fail "the skill was not installed"
crq="$tmp/bin/crq"

has "$("$crq" help)" "THE QUEUE"
has "$("$crq" catalog)" '"coderabbit"'
has "$("$crq" replay "$root/examples/v3/receipts.jsonl" --why example/app 1 | head -1)" '"action"'
out="$("$crq" status 2>&1)" && fail "status without a server succeeded"
has "$out" "crq serve does not run on this machine"
has "$("$crq" serve install --dry-run)" '"dry_run": true'

# Someone coming from 2.x is told to move first.
echo 'CRQ_REPO=someone/crq-state' > "$HOME/.config/crq/env"
has "$(install)" "crq migrate"
out="$("$crq" serve 2>&1)" && fail "served an empty queue beside a 2.x installation"
has "$out" "crq migrate"
echo "ok"
