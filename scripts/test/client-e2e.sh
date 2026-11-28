#!/usr/bin/env bash
# End-to-end test of one acctl binary against a running server: the CLI,
# a desktop, MCP over stdio and acctl ui. Portable to macOS and Linux
# (bash, curl, python3). Every sandbox it creates is deleted on exit.
#
# Usage: AC_URL=https://agents.example.com AC_API_KEY_FILE=key scripts/test/client-e2e.sh ./acctl
# Set DESKTOP=0 to skip the desktop checks.
set -uo pipefail

ACCTL="${1:?usage: client-e2e.sh PATH_TO_ACCTL}"
: "${AC_URL:?set AC_URL}"
KEY_FILE="${AC_API_KEY_FILE:?set AC_API_KEY_FILE}"
AC_API_KEY="$(cat "$KEY_FILE")"
export AC_URL AC_API_KEY
DESKTOP="${DESKTOP:-1}"

work=$(mktemp -d)
ids=()
ui_pid=""
failed=0
cleanup() {
  [ -z "$ui_pid" ] || kill "$ui_pid" 2>/dev/null
  for id in "${ids[@]}"; do "$ACCTL" rm "$id" >/dev/null 2>&1; done
  for s in $("$ACCTL" snapshots 2>/dev/null | python3 -c 'import sys,json; [print(s["id"]) for s in json.load(sys.stdin) if s.get("source_sandbox") in sys.argv[1:]]' "${ids[@]:-none}" 2>/dev/null); do
    "$ACCTL" rm-snapshot "$s" >/dev/null 2>&1
  done
  rm -rf "$work"
}
trap cleanup EXIT

pass() { printf '  ok    %s\n' "$*"; }
fail() { printf '  FAIL  %s\n' "$*"; failed=$((failed + 1)); }
check() { # check NAME COMMAND...: pass if the command succeeds
  local name=$1; shift
  if out=$("$@" 2>&1); then pass "$name"; else fail "$name: $(printf '%s' "$out" | tail -3)"; fi
}

bin_arch=$(file -b "$ACCTL" | grep -oE 'arm64|aarch64|x86[-_]64' | head -1)
echo "==> acctl $("$ACCTL" version) ($bin_arch binary) on $(uname -s) against $AC_URL"

check "images" sh -c '"$0" images | grep -q "\"name\": \"base\""' "$ACCTL"

id=$("$ACCTL" create -q 2>&1) && ids+=("$id") && pass "create $id" || { fail "create: $id"; exit 1; }
[ "$("$ACCTL" sh "$id" 'echo hi from $(uname -s)')" = "hi from Linux" ] && pass "sh" || fail "sh"
[ "$("$ACCTL" exec "$id" -- python3 -c 'print(6*7)')" = 42 ] && pass "exec" || fail "exec"
printf 'uploaded\n' >"$work/in.txt"
"$ACCTL" put "$id" "$work/in.txt" /work/in.txt >/dev/null 2>&1 && [ "$("$ACCTL" cat "$id" /work/in.txt)" = uploaded ] && pass "put + cat" || fail "put + cat"
"$ACCTL" ls-files "$id" /work | grep -q in.txt && pass "ls-files" || fail "ls-files"
"$ACCTL" sh "$id" 'exit 3' >/dev/null 2>&1; [ $? -eq 3 ] && pass "exit code passes through" || fail "exit code passes through"
"$ACCTL" events "$id" | grep -q 'wrote /work/in.txt' && pass "events" || fail "events"

snap=$("$ACCTL" snapshot "$id" | python3 -c 'import sys,json; print(json.load(sys.stdin)["id"])' 2>/dev/null) && pass "snapshot $snap" || fail "snapshot"
if [ -n "${snap:-}" ]; then
  fork=$("$ACCTL" create -q -from-snapshot "$snap" 2>&1) && ids+=("$fork") \
    && [ "$("$ACCTL" cat "$fork" /work/in.txt)" = uploaded ] && pass "fork keeps the source's files" || fail "fork: $fork"
fi

if [ "$DESKTOP" = 1 ]; then
  desk=$("$ACCTL" create -image desktop -q 2>&1) && ids+=("$desk") && pass "create desktop $desk" || fail "create desktop: $desk"
  if [ -n "${desk:-}" ] && [ "${desk#sb-}" != "$desk" ]; then
    (cd "$work" && "$ACCTL" computer "$desk" left_click '{"coordinate":[640,60]}' >/dev/null 2>&1) && pass "computer left_click" || fail "computer left_click"
    (cd "$work" && "$ACCTL" computer "$desk" type '{"text":"example.com\n"}' >/dev/null 2>&1) && pass "computer type" || fail "computer type"
    sleep 2
    "$ACCTL" screenshot -o "$work/screen.png" "$desk" >/dev/null 2>&1 \
      && [ "$(head -c 8 "$work/screen.png" | od -An -tx1 | tr -d ' \n')" = 89504e470d0a1a0a ] && pass "screenshot is a PNG" || fail "screenshot"
  fi
fi

# MCP over stdio, as Claude Code runs it: initialize, list tools, call one.
python3 - "$ACCTL" "$id" <<'EOF' && pass "mcp stdio: initialize, tools/list, run_command" || fail "mcp stdio"
import json, subprocess, sys
acctl, sandbox = sys.argv[1], sys.argv[2]
p = subprocess.Popen([acctl, "mcp"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
def send(msg): p.stdin.write(json.dumps(msg) + "\n"); p.stdin.flush()
def recv(want):
    while True:
        line = p.stdout.readline()
        if not line: sys.exit("mcp: server closed")
        msg = json.loads(line)
        if msg.get("id") == want: return msg
send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "client-e2e", "version": "1"}}})
assert "result" in recv(1), "initialize failed"
send({"jsonrpc": "2.0", "method": "notifications/initialized"})
send({"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
tools = {t["name"] for t in recv(2)["result"]["tools"]}
assert {"create_computer", "run_command", "computer_action"} <= tools, tools
send({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "run_command", "arguments": {"computer_id": sandbox, "command": "echo mcp-ok"}}})
res = recv(3)["result"]
assert not res.get("isError") and "mcp-ok" in json.dumps(res), res
p.stdin.close(); p.terminate()
EOF

# acctl ui: the one-time link, the cookie, and the API proxy.
port=$((20000 + RANDOM % 20000))
"$ACCTL" ui -addr "127.0.0.1:$port" -no-open 2>"$work/ui.log" &
ui_pid=$!
link=""
for _ in $(seq 1 50); do
  link=$(grep -o "http://127.0.0.1:$port/?t=[0-9a-f]*" "$work/ui.log" 2>/dev/null || true)
  [ -n "$link" ] && break
  sleep 0.1
done
if [ -n "$link" ]; then
  jar="$work/cookies"
  code_none=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/api/sandboxes")
  curl -s -o /dev/null -c "$jar" "$link"
  list=$(curl -s -b "$jar" "http://127.0.0.1:$port/api/sandboxes")
  page=$(curl -s -o /dev/null -w '%{http_code}' -b "$jar" "http://127.0.0.1:$port/live.js")
  if [ "$code_none" = 403 ] && printf '%s' "$list" | grep -q "$id" && [ "$page" = 200 ]; then
    pass "ui: link, cookie, API proxy, assets"
  else
    fail "ui: no-cookie=$code_none page=$page list=$(printf '%s' "$list" | head -c 120)"
  fi
else
  fail "ui did not start: $(cat "$work/ui.log")"
fi

if [ "$failed" -eq 0 ]; then echo "==> all checks passed"; else echo "==> $failed check(s) failed"; exit 1; fi
