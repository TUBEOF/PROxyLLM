#!/usr/bin/env bash
# End-to-end test for scripts/install.sh (ADR-024): a real proxy process, a
# real admin session and client key, a temporary HOME, and assertions on the
# files the installer writes. Runs in the CI "installer" job and locally.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=$(mktemp -d)
HOME_DIR="$WORK/home"
mkdir -p "$HOME_DIR"
PORT="${PROXYLLM_TEST_PORT:-18080}"
BASE="http://127.0.0.1:$PORT"
JAR="$WORK/cookies"
PROXY_PID=""

cleanup() {
  [ -n "$PROXY_PID" ] && kill "$PROXY_PID" 2>/dev/null || true
  wait "$PROXY_PID" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass() { printf 'ok: %s\n' "$*"; }

json_field() { python3 -c 'import json,sys;print(json.load(sys.stdin).get(sys.argv[1],""))' "$1"; }

cd "$ROOT"
go build -trimpath -o "$WORK/proxyllm" ./cmd/proxyllm

# A port that already answers healthz belongs to something else; starting
# against it would run every later assertion against THAT process.
if curl -fsS "$BASE/healthz" >/dev/null 2>&1; then
  fail "port $PORT already serves a proxy (set PROXYLLM_TEST_PORT)"
fi

# Storage is PostgreSQL. Point DATABASE_URL at an EMPTY database: the test
# bootstraps the first admin, so a reused database fails that step. CI
# starts a fresh postgres service for this job; locally use a scratch
# database.
: "${DATABASE_URL:?set DATABASE_URL to an empty PostgreSQL database}"
DATABASE_URL="$DATABASE_URL" \
  PROXYLLM_SERVER_ADDR="127.0.0.1:$PORT" \
  PROXYLLM_MASTER_KEY="$(printf 'a%.0s' {1..64})" \
  "$WORK/proxyllm" >"$WORK/proxy.log" 2>&1 &
PROXY_PID=$!

ready=0
for _ in $(seq 1 100); do
  if curl -fsS "$BASE/healthz" >/dev/null 2>&1; then ready=1; break; fi
  sleep 0.1
done
[ "$ready" = 1 ] || { cat "$WORK/proxy.log"; fail "proxy did not become healthy"; }

csrf=$(curl -fsS -c "$JAR" -X POST "$BASE/api/admin/bootstrap" \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"installer-test"}' | json_field csrf_token)
[ -n "$csrf" ] || fail "bootstrap returned no CSRF token"

authed() {
  curl -fsS -b "$JAR" -X "$1" "$BASE$2" \
    -H 'Content-Type: application/json' -H "X-CSRF-Token: $csrf" -d "$3"
}

authed PUT /api/admin/providers/prv-test \
  '{"type":"custom-openai","name":"Test","config":{"base_url":"https://example.com/v1","tag":"test"}}' >/dev/null
authed PUT /api/admin/models/anthropic/glm-5.3 \
  '{"provider_id":"prv-test","name":"glm-5.3","capabilities":{"streaming":true,"tools":true},"priority":0}' >/dev/null
KEY=$(authed POST /api/admin/keys '{"name":"installer-test"}' | json_field key)
case "$KEY" in pk_*) ;; *) fail "key creation did not return a pk_ key" ;; esac

run_installer() {
  HOME="$HOME_DIR" PROXYLLM_URL="$BASE" PROXYLLM_API_KEY="$KEY" \
    PROXYLLM_CLIS=claude,codex,opencode bash "$ROOT/scripts/install.sh" "$@"
}

# A real Codex config: a user top-level key, a [features] table that is not
# the last table, and a profile that owns its own `model` key. The merge must
# keep all three intact.
mkdir -p "$HOME_DIR/.codex"
cat >"$HOME_DIR/.codex/config.toml" <<'EOF'
approval_policy = "never"

[features]
web_search = true

[profiles.p]
model = "gpt-5"
EOF

# A credential store with a key of the user's own: the installer may replace
# OPENAI_API_KEY and auth_mode and must leave the rest of the file alone.
cat >"$HOME_DIR/.codex/auth.json" <<'EOF'
{
  "user_field": {
    "nested": "keep me"
  }
}
EOF
chmod 644 "$HOME_DIR/.codex/auth.json"

# --- install ---
run_installer --yes >"$WORK/install.log" 2>&1 || { cat "$WORK/install.log"; cat "$WORK/proxy.log" | tail -5; fail "installer failed"; }

CLAUDE="$HOME_DIR/.claude/settings.json"
CODEX="$HOME_DIR/.codex/config.toml"
CODEX_AUTH="$HOME_DIR/.codex/auth.json"
OPENCODE="$HOME_DIR/.config/opencode/opencode.json"
for f in "$CLAUDE" "$CODEX" "$OPENCODE"; do
  [ -f "$f" ] || fail "missing $f"
done
grep -q "$BASE" "$CLAUDE" || fail "Claude settings lack ANTHROPIC_BASE_URL"
grep -q 'CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY' "$CLAUDE" || fail "Claude settings lack the discovery flag"
grep -q 'ANTHROPIC_DEFAULT_HAIKU_MODEL' "$CLAUDE" || fail "Claude settings lack the small-fast model"
[ "$(stat -c %a "$CLAUDE")" = 600 ] || fail "Claude settings are not mode 600"

grep -q '^model = "anthropic/glm-5.3"' "$CODEX" || fail "Codex model not written"
grep -q '^\[model_providers.proxyllm\]' "$CODEX" || fail "Codex provider table missing"
grep -q "model_catalog_url = \"$BASE/v1/model_catalog\"" "$CODEX" || fail "Codex catalog URL missing"
grep -q '^api_key_model_discovery = true' "$CODEX" || fail "Codex discovery switch missing"
grep -q '^requires_openai_auth = true' "$CODEX" || fail "Codex provider does not require OpenAI auth"
if grep -q 'env_key' "$CODEX"; then fail "Codex config still uses env_key"; fi
if grep -q "$KEY" "$CODEX"; then fail "Codex config contains the client key"; fi
[ -f "$CODEX_AUTH" ] || fail "missing $CODEX_AUTH"
auth_mode=$(stat -c %a "$CODEX_AUTH") || fail "cannot stat $CODEX_AUTH"
[ "$auth_mode" = 600 ] || fail "Codex auth.json is mode $auth_mode, want 600"
python3 - "$CODEX_AUTH" "$KEY" <<'PY' || fail "Codex auth.json does not carry the key in the apikey shape"
import json, sys
data = json.load(open(sys.argv[1], encoding="utf-8"))
assert data.get("OPENAI_API_KEY") == sys.argv[2], "OPENAI_API_KEY missing or wrong"
assert data.get("auth_mode") == "apikey", "auth_mode is not apikey"
assert data.get("user_field") == {"nested": "keep me"}, "an unrelated auth.json key was lost"
PY
[ "$(grep -c '^\[features\]' "$CODEX")" = 1 ] || fail "Codex [features] table duplicated"
awk '/^approval_policy = "never"/{a=NR} /^\[model_providers\.proxyllm\]/{p=NR} END{exit !(a && p && a<p)}' "$CODEX" \
  || fail "Codex: a user top-level key ended up inside the provider table"
awk '/^\[features\]/{f=1;next} /^\[/{f=0} f && /^web_search = true/{found=1} END{exit !found}' "$CODEX" \
  || fail "Codex: an unrelated [features] key was lost"
awk '/^\[profiles\.p\]/{f=1;next} /^\[/{f=0} f && /^model = "gpt-5"/{found=1} END{exit !found}' "$CODEX" \
  || fail "Codex: a profile's own model key was removed"

grep -q '"provider"' "$OPENCODE" || fail "OpenCode provider key missing (the documented shape)"
grep -q '"npm": "@ai-sdk/openai-compatible"' "$OPENCODE" \
  || fail "OpenCode npm package missing"
grep -q '"options"' "$OPENCODE" || fail "OpenCode options block missing"
grep -q '"baseURL"' "$OPENCODE" || fail "OpenCode baseURL missing"
grep -q "$KEY" "$OPENCODE" || fail "OpenCode config must carry the key (the file is 0600)"
perms=$(stat -c %a "$OPENCODE" 2>/dev/null || stat -f %p "$OPENCODE")
[ "$perms" = "600" ] || fail "OpenCode config permissions = $perms, want 600 (it carries the key)"
pass "installer wrote the three configs"

# --- idempotency ---
before=$(sha256sum "$CLAUDE" "$CODEX" "$CODEX_AUTH" "$OPENCODE")
run_installer --yes >"$WORK/install2.log" 2>&1 || { cat "$WORK/install2.log"; fail "second run failed"; }
after=$(sha256sum "$CLAUDE" "$CODEX" "$CODEX_AUTH" "$OPENCODE")
[ "$before" = "$after" ] || fail "a second run changed the files"
pass "second run is idempotent"

# --- dry run writes nothing ---
before=$(sha256sum "$CLAUDE" "$CODEX" "$CODEX_AUTH" "$OPENCODE")
run_installer --yes --dry-run >"$WORK/dry.log" 2>&1 || { cat "$WORK/dry.log"; fail "dry run failed"; }
after=$(sha256sum "$CLAUDE" "$CODEX" "$CODEX_AUTH" "$OPENCODE")
[ "$before" = "$after" ] || fail "--dry-run wrote files"
grep -q '^--- ' "$WORK/dry.log" || { echo '--- dry.log:'; cat "$WORK/dry.log"; fail "--dry-run printed no diff"; }
pass "--dry-run writes nothing"

# --- the documented `curl … | bash` shape ---
# The script arrives on stdin, so the prompts must read the terminal instead
# of consuming it; before this was fixed the first prompt exited silently.
HOME2="$WORK/home-pipe"
mkdir -p "$HOME2" "$WORK/bin"
printf '#!/bin/sh\nexit 0\n' >"$WORK/bin/claude"
chmod +x "$WORK/bin/claude"
if command -v script >/dev/null 2>&1; then
  # The menus: Space+Enter selects the CLI, y confirms, Enter accepts the
  # model and effort menus and the export question. (Arrow keys cannot ride
  # a plain pipe; the Enter default is the documented keyboard path.)
  # Keys: Space+Enter selects the CLI, Enter answers each following menu
  # (confirm, two model menus, effort, export line, opencode model); the
  # arrow keys cannot ride a plain pipe — the Enter default is the
  # documented keyboard path.
  printf ' \r\r\r\r\r\r\r\r\r\n' | PATH="$WORK/bin:$PATH" HOME="$HOME2" \
    PROXYLLM_URL="$BASE" PROXYLLM_API_KEY="$KEY" \
    timeout 25 script -qec "cat '$ROOT/scripts/install.sh' | bash" /dev/null \
    >"$WORK/pipe.log" 2>&1 || { cat "$WORK/pipe.log"; fail "piped interactive run failed"; }
  grep -q "$BASE" "$HOME2/.claude/settings.json" 2>/dev/null \
    || { cat "$WORK/pipe.log"; fail "piped interactive run wrote no Claude settings"; }
  pass "the piped form prompts on the terminal"
else
  printf 'skip: piped-form check (no script(1))\n'
fi

# --- uninstall ---
run_installer --uninstall >"$WORK/uninstall.log" 2>&1 || { cat "$WORK/uninstall.log"; fail "uninstall failed"; }
if grep -q 'ANTHROPIC_BASE_URL' "$CLAUDE"; then fail "uninstall left the Claude env keys"; fi
if grep -q 'model_providers.proxyllm' "$CODEX"; then fail "uninstall left the Codex provider"; fi
if grep -q '"proxyllm"' "$OPENCODE"; then fail "uninstall left the OpenCode provider"; fi
grep -q '^approval_policy = "never"' "$CODEX" || fail "uninstall removed a user top-level key"
grep -q '^model = "gpt-5"' "$CODEX" || fail "uninstall removed a profile's model key"
[ -f "$CODEX_AUTH" ] || fail "uninstall removed auth.json"
python3 - "$CODEX_AUTH" <<'PY' || fail "uninstall left the Codex auth.json fields"
import json, sys
data = json.load(open(sys.argv[1], encoding="utf-8"))
assert "OPENAI_API_KEY" not in data, "OPENAI_API_KEY survived uninstall"
assert "auth_mode" not in data, "auth_mode survived uninstall"
assert data.get("user_field") == {"nested": "keep me"}, "uninstall removed an unrelated auth.json key"
PY
pass "uninstall removed the managed blocks"

# Copies of auth.json hold the key: the copy of the pre-write file that the
# installer keeps beside it (auth.json.bak.<seconds>), plus the one the
# uninstall makes before removing the key. Once the uninstall succeeded none
# of them may be left, or the key stays on the computer after the removal.
for bak in "$CODEX_AUTH".bak.*; do
  [ -e "$bak" ] || continue
  if grep -q "$KEY" "$bak"; then
    fail "a backup copy of auth.json keeps the key after the uninstall: $bak"
  fi
done
if compgen -G "$CODEX_AUTH.bak.*" >/dev/null; then
  fail "the uninstall left the restore copies of auth.json behind"
fi
pass "no copy of auth.json outlives a successful uninstall"

# --- a failed permission change stops the installer with a message ---
# The chmod that restricts the file carrying the key must not be ignored:
# a silent failure leaves the file at the creating process's default mode,
# i.e. readable by others, with nothing naming it. A chmod stub that fails
# stands in for a real permission failure (a read-only mount or immutable
# bit, which the test user cannot arrange).
chmodhome="$WORK/home-chmod"
mkdir -p "$chmodhome/.codex"
printf '{"user_field":{"nested":"keep me"}}' >"$chmodhome/.codex/auth.json"
if PROXYLLM_INSTALLER_NO_RUN=1 HOME="$chmodhome" bash -c '
  source "'"$ROOT"'/scripts/install.sh"
  chmod() { return 1; }
  PROXY_KEY=pk_chmodtest propose "$HOME/.codex/auth.json" codex_auth_merge
' >"$WORK/chmod-install.log" 2>"$WORK/chmod-install.err"; then
  fail "a failed chmod on install did not stop it (auth.json mode: $(stat -c %a "$chmodhome/.codex/auth.json"))"
fi
grep -q 'permissions' "$WORK/chmod-install.err" ||
  { cat "$WORK/chmod-install.err"; fail "the failed chmod on install printed no message"; }

printf '{"OPENAI_API_KEY":"pk_chmodtest","auth_mode":"apikey"}' >"$chmodhome/.codex/auth.json"
if PROXYLLM_INSTALLER_NO_RUN=1 HOME="$chmodhome" bash -c '
  source "'"$ROOT"'/scripts/install.sh"
  chmod() { return 1; }
  have_python=1
  PROXY_KEY=pk_chmodtest uninstall_codex
' >"$WORK/chmod-uninstall.log" 2>"$WORK/chmod-uninstall.err"; then
  fail "a failed chmod on uninstall did not stop it"
fi
grep -q 'permissions' "$WORK/chmod-uninstall.err" ||
  { cat "$WORK/chmod-uninstall.err"; fail "the failed chmod on uninstall printed no message"; }
pass "a failed chmod stops the installer with a message"

# --- keyboard menus driven from a file (the key fd reads a file, not a tty) ---
echo "debug: reached menu section"
menu_pick() {
  # The keys ride stdin from a file (KEY_FD=0); the menu answers on its
  # stdout, drawn to stderr. The pipeline is never a set -e tripwire: its
  # result shows up in the assertions below.
  printf '%b' "$1" | KEY_FD=0 PROXYLLM_INSTALLER_NO_RUN=1 bash -c '
    source "'"$ROOT"'/scripts/install.sh"
    KEY_FD=0
    s=$(menu_choose "pick:" '"$2"') || s="<esc>"
    printf %s "$s"' >"$WORK/menu.out" 2>"$WORK/menu.err" || true
  cat "$WORK/menu.out"
}

m=$(menu_pick '\x1b[B\r' 'a b c')           # down then Enter → the second item
[ "$m" = "b" ] || fail "arrow-down menu picked $m"
m=$(menu_pick 'j\r' 'a b c')                  # j then Enter → the second item
[ "$m" = "b" ] || fail "j navigation picked $m"
m=$(menu_pick '\r' 'a b c')                   # Enter on the first item
[ "$m" = "a" ] || fail "enter picked $m"
m=$(menu_pick '\x1b' 'a b c')                 # Escape cancels
[ "$m" = "<esc>" ] || fail "escape did not cancel (got $m)"
# Space marks a; down, down marks c (skipping b); Enter confirms.
printf ' \x1b[B\x1b[B \r' >"$WORK/menu.keys"
m=$(KEY_FD=0 PROXYLLM_INSTALLER_NO_RUN=1 bash -c '
    source "'"$ROOT"'/scripts/install.sh"
    KEY_FD=0
    s=$(menu_choose -m "pick:" a b c) || s="<esc>"
    printf %s "$s"' <"$WORK/menu.keys" 2>/dev/null || true)
[ "$m" = "a, c" ] || fail "multi menu picked $m, want a, c"
pass "keyboard menus: arrows, j/k, Enter, Space, Escape"

# A remembered value list (the state's "clis") preselects the multi marks;
# a single menu ignores it.
printf '\r' >"$WORK/menu.pre.keys"
m=$(KEY_FD=0 PROXYLLM_INSTALLER_NO_RUN=1 bash -c '
    source "'"$ROOT"'/scripts/install.sh"
    KEY_FD=0
    s=$(MENU_PRE="a, c" menu_choose -m "pick:" a b c) || s="<esc>"
    printf %s "$s"' <"$WORK/menu.pre.keys" 2>/dev/null || true)
[ "$m" = "a, c" ] || fail "MENU_PRE did not preselect (got $m)"
m=$(KEY_FD=0 PROXYLLM_INSTALLER_NO_RUN=1 bash -c '
    source "'"$ROOT"'/scripts/install.sh"
    KEY_FD=0
    s=$(MENU_PRE="b" menu_choose "pick:" a b c) || s="<esc>"
    printf %s "$s"' <"$WORK/menu.pre.keys" 2>/dev/null || true)
[ "$m" = "a" ] || fail "MENU_PRE leaked into the single menu (got $m)"
pass "keyboard menus: MENU_PRE preselects multi only"

# --- menusay draws where the key fd writes, and only there ---
# A key fd that accepts writes draws the menu lines on it (a real pty);
# one that does not (the read-only fd 0 of the menu harness above) falls
# back to stderr. Bash must never re-read a descriptor number as a FILE
# name — that regression writes the menu into files named "0"/"9" in the
# working directory and draws nothing.
grep -q 'pick:' "$WORK/menu.err" ||
  fail "a read-only key fd must send the menu text to stderr"
ttyout=$(cd "$WORK" && KEY_FD=9 PROXYLLM_INSTALLER_NO_RUN=1 bash -c '
    source "'"$ROOT"'/scripts/install.sh"
    # The writable case: fd 9 is open for writing (a real pty arrives as
    # fd 9 read-write; here anything writable stands in after the source).
    exec 9>&1
    menusay "pick:"' 2>"$WORK/menusay.err" || true)
# fd 9 is duped to a writable descriptor, so the line went THERE, nowhere
# near a file named "9", and the stderr fallback stayed silent.
printf %s "$ttyout" | grep -q 'pick:' || fail "menusay did not draw on the writable key fd"
[ ! -e "$WORK/menusay.err" ] || [ ! -s "$WORK/menusay.err" ] ||
  fail "menusay duplicated its output on stderr: $(cat "$WORK/menusay.err")"
printf '\r' >"$WORK/menu.tty.keys"
(cd "$WORK" && KEY_FD=9 PROXYLLM_INSTALLER_NO_RUN=1 bash -c '
    source "'"$ROOT"'/scripts/install.sh"
    KEY_FD=9
    menu_choose "pick:" a b c' <"$WORK/menu.tty.keys" >/dev/null 2>"$WORK/menu.tty.err" || true)
# The key fd 9 is another plain closed fd 0? No: a non-writable key fd
# still answers (stdin here) and the text lands on stderr, with no stray
# file named "0" or "9" beside them.
for f in "$WORK/0" "$WORK/9"; do
  [ ! -e "$f" ] || fail "menusay left a stray file named $(basename "$f") in the working directory"
done
grep -q 'pick:' "$WORK/menu.tty.err" || fail "the non-writable key fd did not fall back to stderr"
pass "menusay draws on the key fd (or stderr) and never on a file named 0/9"

# No stray file anywhere in the tree the installer runs from, either — the
# pty section above ran TTY_FD=0 against a real tty in "$ROOT".
for f in "$ROOT/0" "$ROOT/9"; do
  [ ! -e "$f" ] || fail "a stray file named $(basename "$f") was left in $ROOT"
done

# --- the key never leaves the files it belongs to ---
if grep -q "$KEY" "$HOME_DIR/.config/proxyllm/installer.json"; then
  fail "the state file contains the client key"
fi
for f in "$WORK/install.log" "$WORK/install2.log" "$WORK/dry.log" "$WORK/uninstall.log"; do
  if grep -q "$KEY" "$f" 2>/dev/null; then fail "the key reached $f"; fi
done
pass "the key stayed in its own files"

# --- the menu redraws in place on a real terminal ---
# A pty driver (python3 standard library) runs the installer against a local
# model-list stub, sends arrow keys and replays every output byte through a
# small screen model: each keypress must leave exactly one menu on screen,
# and the reverse-video highlight must arrive as a control sequence, not as
# the literal text "\033[7m". A menu that never appears ends the driver on
# its own timeout, so CI does not wait on it.
cat >"$WORK/pty-menu.py" <<'PY'
#!/usr/bin/env python3
"""Drive scripts/install.sh on a pty and check that its menu redraws in place.

The installer is started in a pseudo-terminal, the menu is waited for, arrow
keys are sent, and every output byte is replayed through a small screen model
(cursor movement, erase, carriage return, line feed). After each keypress the
screen must hold exactly one menu, and the reverse-video highlight must arrive
as a control sequence rather than as the literal text "\\033[7m".
"""
import errno
import fcntl
import http.server
import os
import pty
import select
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time

MENU = "Select the CLIs to configure (space toggles, Enter confirms):"
ROWS, COLS = 24, 200
MENU_TIMEOUT = 20.0
EXIT_TIMEOUT = 5.0


class Screen:
    """Minimal terminal screen: cursor moves, erases and printable cells."""

    def __init__(self, width=COLS):
        self.width = width
        self.rows = [[]]
        self.r = self.c = 0

    def _row(self, r):
        while len(self.rows) <= r:
            self.rows.append([])
        return self.rows[r]

    def _erase(self, r, c0):
        row = self._row(r)
        if c0 < len(row):
            row[c0:] = " " * (len(row) - c0)

    def feed(self, text):
        i = 0
        while i < len(text):
            ch = text[i]
            if ch == "\x1b":
                i = self._escape(text, i)
                continue
            i += 1
            if ch == "\r":
                self.c = 0
            elif ch == "\n":
                self.r += 1
                self._row(self.r)
            elif ch == "\b":
                self.c = max(0, self.c - 1)
            elif ch == "\t":
                self.c = min(self.width - 1, (self.c // 8 + 1) * 8)
            elif " " <= ch < "\x7f":
                row = self._row(self.r)
                while len(row) <= self.c:
                    row.append(" ")
                row[self.c] = ch
                self.c = min(self.width - 1, self.c + 1)

    def _escape(self, text, i):
        j = i + 1
        if j >= len(text):
            return j
        if text[j] == "[":
            k = j + 1
            while k < len(text) and not ("\x40" <= text[k] <= "\x7e"):
                k += 1
            if k >= len(text):
                return k
            self._csi(text[j + 1:k], text[k])
            return k + 1
        if text[j] == "]":
            k = j + 1
            while k < len(text):
                if text[k] == "\x07":
                    return k + 1
                if text[k] == "\x1b" and k + 1 < len(text) and text[k + 1] == "\\":
                    return k + 2
                k += 1
            return k
        return j + 1

    def _csi(self, params, final):
        if params.startswith("?"):
            return  # private modes (cursor visibility) do not move cells
        if final in "ABCD":
            n = int(params) if params.isdigit() and params else 1
            n = max(n, 1)
            if final == "A":
                self.r = max(0, self.r - n)
            elif final == "B":
                self.r += n
            elif final == "C":
                self.c = min(self.width - 1, self.c + n)
            else:
                self.c = max(0, self.c - n)
        elif final == "J":
            mode = int(params) if params.isdigit() and params else 0
            if mode == 2:
                self.rows = [[]]
                self.r = self.c = 0
            elif mode == 0:
                self._erase(self.r, self.c)
                del self.rows[self.r + 1:]
        elif final == "K":
            mode = int(params) if params.isdigit() and params else 0
            if mode == 2:
                self._row(self.r)[:] = []
            elif mode == 0:
                self._erase(self.r, self.c)

    def text(self):
        return "\n".join("".join(row).rstrip() for row in self.rows)


class Driver:
    def __init__(self, script):
        self.script = script
        self.raw = bytearray()
        self.screen = Screen()
        self.problems = []

    def note(self, message):
        self.problems.append(message)
        print("FAIL: " + message, file=sys.stderr)

    def pump(self, quiet=0.2, limit=2.0):
        """Read output until the pty is quiet for `quiet` seconds."""
        end = time.monotonic() + limit
        while time.monotonic() < end:
            wait = min(quiet, end - time.monotonic())
            ready, _, _ = select.select([self.master], [], [], max(wait, 0))
            if not ready:
                return
            try:
                chunk = os.read(self.master, 65536)
            except OSError as exc:
                if exc.errno == errno.EIO:
                    return
                raise
            if not chunk:
                return
            self.raw += chunk
            self.screen.feed(chunk.decode("utf-8", "replace"))

    def wait_for_menu(self, deadline):
        while True:
            text = self.screen.text()
            if MENU in text and "claude" in text:
                break
            if time.monotonic() > deadline:
                self.note(
                    "the installer menu %r did not appear within %.0fs; output so far: %r"
                    % (MENU, MENU_TIMEOUT, text[-600:]))
                return False
            self.pump(0.2)
        self.pump(0.3)
        return True

    def check(self, label):
        text = self.screen.text()
        count = text.count(MENU)
        if count != 1:
            self.note("%s: the menu header appears %d times on screen, want exactly 1"
                      % (label, count))
            for line in text.splitlines():
                if MENU in line:
                    print("  screen: %r" % line, file=sys.stderr)
        literal = [line for line in text.splitlines()
                   if "\\033[" in line or "\\x1b[" in line]
        if literal:
            self.note("%s: a highlight escape is printed as text, not interpreted: %r"
                      % (label, literal[0].strip()))
        if b"\x1b[7m" not in self.raw:
            self.note("%s: the highlighted item was not drawn with the reverse-video "
                      "sequence \\x1b[7m" % label)

    def send(self, data):
        os.write(self.master, data)
        self.pump(0.3)

    def run(self):
        tmp = tempfile.mkdtemp(prefix="pty-menu-")
        master = slave = None
        proc = None
        server = None
        try:
            home = os.path.join(tmp, "home")
            bindir = os.path.join(tmp, "bin")
            os.makedirs(home)
            os.makedirs(bindir)
            stub = os.path.join(bindir, "claude")
            with open(stub, "w", encoding="utf-8") as fh:
                fh.write("#!/bin/sh\nexit 0\n")
            os.chmod(stub, 0o755)

            class Models(http.server.BaseHTTPRequestHandler):
                def do_GET(self):
                    body = b'{"data":[{"id":"pty-test-model"}]}'
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)

                def log_message(self, *args):
                    pass

            server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Models)
            port = server.server_address[1]
            threading.Thread(target=server.serve_forever, daemon=True).start()

            env = {k: v for k, v in os.environ.items()
                   if k.lower() not in ("http_proxy", "https_proxy", "all_proxy")
                   and k != "PROXYLLM_CLIS"}
            env.update({
                "HOME": home,
                "PATH": bindir + os.pathsep + env.get("PATH", ""),
                "PROXYLLM_URL": "http://127.0.0.1:%d" % port,
                "PROXYLLM_API_KEY": "pk_pty_test",
                "NO_PROXY": "*",
                "TERM": "xterm",
            })

            master, slave = pty.openpty()
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
            proc = subprocess.Popen(
                ["bash", self.script], stdin=slave, stdout=slave, stderr=slave,
                cwd=os.path.dirname(os.path.dirname(os.path.abspath(self.script))),
                env=env, start_new_session=True)
            os.close(slave)
            slave = None
            self.master = master

            if not self.wait_for_menu(time.monotonic() + MENU_TIMEOUT):
                return 1
            self.check("after the first draw")

            self.send(b"\x1b[B")
            self.check("after Arrow Down")
            self.send(b"\x1b[A")
            self.check("after Arrow Up")

            self.send(b"\x1b")  # Escape: the menu cancels, "Nothing selected."
            try:
                proc.wait(timeout=EXIT_TIMEOUT)
            except subprocess.TimeoutExpired:
                self.note("the installer did not exit within %.0fs after Escape"
                          % EXIT_TIMEOUT)
            return 1 if self.problems else 0
        finally:
            if proc is not None and proc.poll() is None:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()
            if master is not None:
                os.close(master)
            if slave is not None:
                os.close(slave)
            if server is not None:
                server.shutdown()
                server.server_close()
            shutil.rmtree(tmp, ignore_errors=True)


def main(argv):
    if len(argv) != 2:
        print("usage: pty-menu.py INSTALL_SCRIPT", file=sys.stderr)
        return 2
    return Driver(argv[1]).run()


if __name__ == "__main__":
    sys.exit(main(sys.argv))
PY
python3 -I -m py_compile "$WORK/pty-menu.py" || fail "the pty driver does not compile"
timeout 60 python3 -I "$WORK/pty-menu.py" "$ROOT/scripts/install.sh" ||
  fail "the menu does not redraw in place on a pty (see the driver output)"
pass "the menu redraws in place on a pty"

printf 'installer test: OK\n'
