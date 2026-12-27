#!/usr/bin/env bash
# PROxyLLM CLI installer (ADR-024).
#
# Detects Claude Code, Codex and OpenCode, asks for the proxy URL and a client
# key, and writes each CLI's configuration. It never installs a CLI, never
# prints the key, and every change is reversible:
#
#   curl -fsSL https://raw.githubusercontent.com/TUBEOF/PROxyLLM/main/scripts/install.sh | bash
#   bash install.sh --dry-run     show the changes, write nothing
#   bash install.sh --uninstall    remove only what this script wrote
#
# Non-interactive:
#   PROXYLLM_URL=http://proxy:8080 PROXYLLM_API_KEY=pk_... \
#   PROXYLLM_CLIS=claude,codex bash install.sh --yes
#
# Requires bash and curl. JSON editing prefers python3, falls back to jq for
# reading, and refuses with a clear message when neither is present.
set -euo pipefail

readonly MARK_BEGIN="# managed by PROxyLLM: begin"
readonly MARK_END="# managed by PROxyLLM: end"
readonly PROXY_URL_DEFAULT="http://localhost:8080"

PROXY_URL=""
URL_SAVED=""
PROXY_KEY="${PROXYLLM_API_KEY:-}"
CLIS_ENV="${PROXYLLM_CLIS:-}"
DRY_RUN=0
UNINSTALL=0
ASSUME_YES=0
MODELS=""

log() { printf '%s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# `curl … | bash` makes the script itself stdin, so prompts must come from the
# terminal; a failed read is a loud error, not a silent `set -e` exit.
TTY_FD=""
if [ -t 0 ]; then
  TTY_FD=0
elif ( exec <>/dev/tty ) 2>/dev/null; then
  # Read-write: the menus draw on the same fd the answers come from.
  TTY_FD=9
  exec 9<>/dev/tty
fi
ask() {
  [ -n "$TTY_FD" ] ||
    die "no terminal for the prompts; set PROXYLLM_URL, PROXYLLM_API_KEY and PROXYLLM_CLIS and pass --yes"
  read -r "$1" <&"$TTY_FD" || die "could not read an answer"
}
ask_secret() {
  [ -n "$TTY_FD" ] ||
    die "no terminal for the prompts; set PROXYLLM_URL, PROXYLLM_API_KEY and PROXYLLM_CLIS and pass --yes"
  read -rs "$1" <&"$TTY_FD" || die "could not read an answer"
}

# --- keyboard menus ------------------------------------------------------

# read_key prints one logical key: up | down | enter | space | esc. Arrow
# keys arrive as 3-byte escape sequences on a real terminal; plain j/k work
# too. Nothing is printed for keys the menus ignore.
read_key() {
  local k next
  IFS= read -rsn1 k <&"${KEY_FD:-$TTY_FD}" || { printf enter; return; }
  case "$k" in
    $'\x1b')
      if IFS= read -rsn1 -t 0.01 next <&"${KEY_FD:-$TTY_FD}" 2>/dev/null && [ "$next" = "[" ]; then
        IFS= read -rsn1 -t 0.1 next <&"${KEY_FD:-$TTY_FD}" 2>/dev/null || next=""
        case "$next" in
          A|D) printf up ;;
          B|C) printf down ;;
          *) printf esc ;;
        esac
      else
        printf esc
      fi ;;
    ""|$'\r') printf enter ;;
    " ") printf space ;;
    k) printf up ;;
    j) printf down ;;
    *) : ;;
  esac
}

# menusay draws one menu line on the key fd when that fd accepts writes
# (a real terminal opened read-write), else on stderr — a key fd that is a
# plain file or pipe answers reads only. The descriptor-number redirection
# stays inside the brace group so stderr rides the GROUP, not the
# redirection itself (shellcheck SC2261 flags a 2>/dev/null beside a
# word-redirection; the fd form is what keeps the number a descriptor).
menusay() {
  local out="${KEY_FD:-$TTY_FD}"
  if ! { printf '%s\n' "$*" >&"$out"; } 2>/dev/null; then
    printf '%s\n' "$*" >&2
  fi
}

# menuraw writes one menu fragment — text or a control sequence — to the
# same place menusay draws, byte for byte. Cursor movement must never go
# through a pipeline or command substitution: those consume or re-quote the
# escape bytes before they reach the terminal.
menuraw() {
  local out="${KEY_FD:-$TTY_FD}"
  if ! { printf '%s' "$1" >&"$out"; } 2>/dev/null; then
    printf '%s' "$1" >&2
  fi
}

# menu_choose [-m] QUESTION ITEM… — draws an interactive list on the key fd.
#   single: arrows move, Enter picks (printed on stdout), Escape exits 9 and
#           the caller answers from the environment (non-interactive path).
#   -m:     the highlighted item's Space toggles it ([x] marks), Enter
#           confirms; the chosen items print comma-separated ("" = none).
# Keys come from KEY_FD (tests feed them from a file) or the terminal.
menu_choose() {
  local multi=0 question
  if [ "${1:-}" = "-m" ]; then multi=1; shift; fi
  question="$1"
  shift
  local -a items=("$@")
  [ -n "${KEY_FD:-$TTY_FD}" ] || return 9
  local n=${#items[@]}
  local sel=${MENU_START:-0}
  [ "$sel" -ge "$n" ] && sel=0
  local i key marks="" drawn=0 erase
  local hide=$'\033[?25l' show=$'\033[?25h'
  if [ "$multi" = 1 ] && [ -n "${MENU_PRE:-}" ]; then
    # MENU_PRE (csv of item values) preselects the multi marks; unknown
    # values are ignored. A single menu never preselects.
    local -a want=()
    # Entries may carry the joiner's space ("a, c"); match trimmed values.
    IFS=',' read -r -a want <<<"$MENU_PRE"
    for i in "${!want[@]}"; do
      want[i]="${want[i]#"${want[i]%%[![:space:]]*}"}"
      want[i]="${want[i]%"${want[i]##*[![:space:]]}"}"
    done
    local k on
    for i in "${!items[@]}"; do
      on=0
      for k in "${!want[@]}"; do
        [ "${want[k]}" = "${items[i]}" ] && on=1
      done
      marks+="$on"
    done
  else
    while (( ${#marks} < n )); do marks+="0"; done
  fi
  while (( ${#marks} < n )); do marks+="0"; done
  menuraw "$hide"
  while :; do
    # Move back over the lines the previous frame drew (question plus one
    # per item) and erase them before drawing again; the first frame has
    # nothing above it.
    if [ "$drawn" -gt 0 ]; then
      printf -v erase '\033[%dA\033[J' "$drawn"
      menuraw "$erase"
    fi
    menuraw "$question"$'\n'
    drawn=$(( n + 1 ))
    for i in "${!items[@]}"; do
      local m=""
      if [ "$multi" = 1 ]; then
        if [ "${marks:i:1}" = "1" ]; then m='[x] '; else m='[ ] '; fi
      fi
      if [ "$i" = "$sel" ]; then
        menuraw $'\033[7m'"  > $m${items[i]}"$'\033[0m\n'
      else
        menuraw "  $m${items[i]}"$'\n'
      fi
    done
    key="$(read_key)"
    case "$key" in
      up) sel=$(( (sel + n - 1) % n )) ;;
      down) sel=$(( (sel + 1) % n )) ;;
      space)
        if [ "$multi" = 1 ]; then
          marks="${marks:0:$sel}$(( 1 - ${marks:$sel:1} ))${marks:$((sel + 1))}"
        fi ;;
      enter)
        if [ "$multi" = 0 ]; then
          menuraw "$show"
          printf '%s\n' "${items[$sel]}"
          return 0
        fi
        local out="" sep=""
        for i in "${!items[@]}"; do
          if [ "${marks:i:1}" = "1" ]; then
            out="$out$sep${items[$i]}"
            sep=", "
          fi
        done
        menuraw "$show"
        [ -z "$out" ] && return 9
        printf '%s\n' "$out"
        return 0 ;;
      esc)
        menuraw "$show"
        return 9 ;;
    esac
  done
}

# --- input ---------------------------------------------------------------

ask_url() {
  if [ -n "$PROXY_URL" ]; then return; fi
  if [ "$ASSUME_YES" = 1 ]; then PROXY_URL="${STATE_URL:-$PROXY_URL_DEFAULT}"; return; fi
  printf 'Proxy URL [%s]: ' "${STATE_URL:-$PROXY_URL_DEFAULT}"
  ask PROXY_URL
  PROXY_URL="${PROXY_URL:-${STATE_URL:-$PROXY_URL_DEFAULT}}"
}

ask_key() {
  if [ -n "$PROXY_KEY" ]; then return; fi
  [ "$ASSUME_YES" = 1 ] && die "PROXYLLM_API_KEY is required with --yes"
  printf 'Client API key (pk_...): '
  ask_secret PROXY_KEY
  printf '\n'
  [ -n "$PROXY_KEY" ] || die "an API key is required"
}

probe() {
  local body
  body=$(printf 'header = "Authorization: Bearer %s"\n' "$PROXY_KEY" |
    curl -fsS --config - --max-time 10 "$PROXY_URL/v1/models") ||
    die "cannot reach $PROXY_URL/v1/models — check the URL, the key and that the proxy is running"
  MODELS=$(printf '%s' "$body" | json_ids)
  [ -n "$MODELS" ] || die "the proxy answered no models — create a model row in the console first"
}

# --- selection ----------------------------------------------------------

DETECTED=()
for cli in claude codex opencode; do
  if command -v "$cli" >/dev/null 2>&1; then DETECTED+=("$cli"); fi
done

SELECTED=()
select_clis() {
  local choice
  if [ -n "$CLIS_ENV" ]; then
    IFS=',' read -r -a wanted <<<"$CLIS_ENV"
    for w in "${wanted[@]}"; do
      w="${w//[[:space:]]/}"
      [ -n "$w" ] || continue
      case "$w" in
        claude|codex|opencode) SELECTED+=("$w") ;;
        *) die "unknown CLI in PROXYLLM_CLIS: $w (claude, codex, opencode)" ;;
      esac
    done
    return
  fi
  if [ "${#DETECTED[@]}" -eq 0 ]; then
    log "No supported CLI found (claude, codex, opencode). Install one first:"
    log "  Claude Code  https://docs.anthropic.com/en/docs/claude-code"
    log "  Codex        npm install -g @openai/codex"
    log "  OpenCode     https://opencode.ai/docs"
    exit 0
  fi
  if [ "$ASSUME_YES" = 1 ]; then
    SELECTED=("${DETECTED[@]}")
    return
  fi
  # Arrow-key multi-select; Escape or Enter-with-nothing leaves nothing
  # selected (the caller prints a summary and offers the rerun).
  # Preselect the remembered CLIs that are still detected; Enter accepts
  # them as they stand.
  local -a remembered=()
  local pre="" d c
  if [ -n "$STATE_CLIS" ]; then
    # Reads both join styles: space (older state) and comma.
    IFS=',' read -r -a remembered <<<"${STATE_CLIS// /,}"
    for c in "${remembered[@]}"; do
      for d in "${DETECTED[@]}"; do
        [ "$c" = "$d" ] && pre="${pre:+$pre,}$c"
      done
    done
  fi
  local picked
  if ! picked=$(MENU_PRE="$pre" menu_choose -m "Select the CLIs to configure (space toggles, Enter confirms):" \
      "${DETECTED[@]}"); then
    return
  fi
  if [ -z "$picked" ]; then
    return
  fi
  IFS=',' read -r -a SELECTED <<<"$picked"
  local j
  for j in "${!SELECTED[@]}"; do
    SELECTED[j]="${SELECTED[j]# }"; SELECTED[j]="${SELECTED[j]#\ }"
  done
}

# --- model choice -------------------------------------------------------

pick_claude_model() {
  local m
  while IFS= read -r m; do
    case "$m" in
      *claude*|*Claude*|*anthropic*|*Anthropic*) printf '%s\n' "$m"; return ;;
    esac
  done <<<"$MODELS"
  printf '%s\n' "$MODELS" | head -n 1
}

pick_haiku_model() {
  local main="$1" m
  while IFS= read -r m; do
    [ "$m" = "$main" ] && continue
    case "$m" in
      *haiku*|*Haiku*|*flash*|*Flash*|*mini*|*Mini*|*small*|*Small*) printf '%s\n' "$m"; return ;;
    esac
  done <<<"$MODELS"
  printf '%s\n' "$MODELS" | head -n 1
}

choose_model() {
  # choose_model MAIN_SUGGESTION — the menu lists the proxy's models; Enter
  # accepts the highlighted one; without a key fd the suggestion is the
  # answer.
  local default="$1" pick
  local -a items=()
  readarray -t items <<<"$MODELS"
  if ! pick=$(menu_choose "Model (Enter accepts the highlighted one):" "${items[@]}"); then
    printf '%s\n' "$default"
    return
  fi
  printf '%s\n' "$pick"
}

# MENU_START_FROM prints the menu start index for a remembered model
# (0 when it is absent — the suggestion leads).
MENU_START_FROM() {
  local needle="$1" haystack="$2" i=0
  [ -n "$needle" ] || { printf 0; return; }
  while IFS= read -r m; do
    if [ "$m" = "$needle" ]; then printf '%s' "$i"; return; fi
    i=$((i + 1))
  done <<<"$haystack"
  printf 0
}

# --- file application ---------------------------------------------------

TMPDIR_WORK=$(mktemp -d)
cleanup() { rm -rf "$TMPDIR_WORK"; }
trap cleanup EXIT

# propose TARGET TRANSFORM: TRANSFORM edits the temp copy in "$1"; dry-run
# diffs, a real run backs up and replaces.
propose() {
  local target="$1" transform="$2"
  local tmp
  tmp="$TMPDIR_WORK/$(basename "$target")"
  if [ -f "$target" ]; then cp "$target" "$tmp"; else : >"$tmp"; fi
  "$transform" "$tmp"
  if [ "$DRY_RUN" = 1 ]; then
    log "--- $target"
    if [ -f "$target" ]; then diff -u "$target" "$tmp" || true; else sed 's/^/+/' "$tmp"; fi
    return
  fi
  if [ -f "$target" ]; then
    cp -p "$target" "$target.bak.$(date +%s)"
  else
    mkdir -p "$(dirname "$target")"
  fi
  cp "$tmp" "$target"
  # The file carries the key; if the mode stays at the creating process's
  # default, other users of the machine can read it.
  chmod 600 "$target" || die "could not restrict the permissions of $target"
  log "wrote $target"
}

# --- Claude Code --------------------------------------------------------

claude_settings() { printf '%s/.claude/settings.json' "$HOME"; }

claude_merge() {
  CLAUDE_MAIN_MODEL="$CLAUDE_MAIN" CLAUDE_HAIKU_MODEL="$CLAUDE_HAIKU" \
    ANTHROPIC_BASE_URL="$PROXY_URL" ANTHROPIC_AUTH_TOKEN="$PROXY_KEY" \
    python3 - "$1" <<'PY'
import json, os, sys
path = sys.argv[1]
try:
    text = open(path, encoding="utf-8").read()
except FileNotFoundError:
    text = ""
if not text.strip():
    data = {}
else:
    try:
        data = json.loads(text)
    except ValueError:
        sys.exit("error: existing settings.json is not valid JSON")
env = data.setdefault("env", {})
env.update({
    "ANTHROPIC_BASE_URL": os.environ["ANTHROPIC_BASE_URL"],
    "ANTHROPIC_AUTH_TOKEN": os.environ["ANTHROPIC_AUTH_TOKEN"],
    "ANTHROPIC_MODEL": os.environ["CLAUDE_MAIN_MODEL"],
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": os.environ["CLAUDE_HAIKU_MODEL"],
    "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1",
})
with open(path, "w", encoding="utf-8") as fh:
    json.dump(data, fh, indent=2)
    fh.write("\n")
PY
}

claude_unmerge() {
  python3 - "$1" <<'PY'
import json, sys
path = sys.argv[1]
try:
    with open(path, encoding="utf-8") as fh:
        data = json.load(fh)
except (FileNotFoundError, ValueError):
    sys.exit(0)
env = data.get("env")
if isinstance(env, dict):
    for key in ("ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_MODEL",
                "ANTHROPIC_DEFAULT_HAIKU_MODEL",
                "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"):
        env.pop(key, None)
    if not env:
        data.pop("env", None)
with open(path, "w", encoding="utf-8") as fh:
    json.dump(data, fh, indent=2)
    fh.write("\n")
PY
}

install_claude() {
  if [ "$have_python" != 1 ]; then
    warn "Claude Code settings need python3 for the JSON merge; skipping"
    return
  fi
  local suggest; suggest=$(pick_claude_model)
  if [ "$ASSUME_YES" = 1 ] || [ -n "$CLIS_ENV" ]; then
    CLAUDE_MAIN="$suggest"
  else
    MENU_START=$(MENU_START_FROM "$suggest" "$MODELS")
    CLAUDE_MAIN=$(choose_model "$suggest")
  fi
  local small_suggest; small_suggest=$(pick_haiku_model "$CLAUDE_MAIN")
  if [ "$ASSUME_YES" = 1 ] || [ -n "$CLIS_ENV" ]; then
    CLAUDE_HAIKU="$small_suggest"
  else
    MENU_START=$(MENU_START_FROM "${STATE_SMALL_MODEL:-$small_suggest}" "$MODELS")
    CLAUDE_HAIKU=$(choose_model "$small_suggest")
    # The small model may equal the main model — that is the operator's
    # choice; the env key only exists to name a cheaper helper model.
    [ -n "$CLAUDE_HAIKU" ] || CLAUDE_HAIKU="$small_suggest"
  fi
  propose "$(claude_settings)" claude_merge
  log "Claude Code: model $CLAUDE_MAIN, small-fast $CLAUDE_HAIKU"
}

uninstall_claude() {
  local f
  f=$(claude_settings)
  [ -f "$f" ] || return 0
  [ "$have_python" = 1 ] || { warn "python3 required to edit $f"; return 0; }
  if [ "$DRY_RUN" = 1 ]; then log "--- would remove the PROxyLLM env keys from $f"; return; fi
  cp -p "$f" "$f.bak.$(date +%s)"
  claude_unmerge "$f"
  chmod 600 "$f" 2>/dev/null || true
  log "cleaned $f"
}

# --- Codex --------------------------------------------------------------

codex_config() { printf '%s/.codex/config.toml' "$HOME"; }

# codex_merge rewrites the file: the managed top-level keys first (TOML
# requires top-level keys before tables), the user's own content next, and the
# provider table last so no user top-level key lands inside it.
codex_merge() {
  local file="$1" model="$CODEX_MODEL" effort="$CODEX_EFFORT" base="$PROXY_URL"
  local stripped="$file.stripped"
  awk '
    BEGIN { managed = 0; provider = 0; seen_table = 0; in_features = 0; have_features = 0; started = 0; pending = 0 }
    /^# managed by PROxyLLM: begin$/ { managed = 1; next }
    /^# managed by PROxyLLM: end$/ { managed = 0; next }
    managed { next }
    /^\[model_providers\.proxyllm\]/ { provider = 1; next }
    provider && /^\[/ { provider = 0 }
    provider { next }
    /^[[:space:]]*$/ { if (started) pending++; next }
    { started = 1; while (pending > 0) { print ""; pending-- } }
    /^\[features\]/ {
      seen_table = 1; in_features = 1; have_features = 1
      print
      print "api_key_model_discovery = true  # managed by PROxyLLM"
      next
    }
    /^\[/ { seen_table = 1; in_features = 0 }
    in_features && /^api_key_model_discovery[[:space:]]*=/ { next }
    !seen_table && /^(model|model_provider|model_reasoning_effort)[[:space:]]*=/ { next }
    { print }
    END { if (!have_features) { if (started) print ""; print "[features]"; print "api_key_model_discovery = true  # managed by PROxyLLM" } }
  ' "$file" >"$stripped"

  {
    printf '%s\n' "$MARK_BEGIN"
    printf 'model = "%s"\n' "$model"
    printf 'model_provider = "proxyllm"\n'
    printf 'model_reasoning_effort = "%s"\n' "$effort"
    printf '%s\n\n' "$MARK_END"
    cat "$stripped"
    printf '\n[model_providers.proxyllm]\n'
    printf 'name = "PROxyLLM"\n'
    printf 'base_url = "%s/v1"\n' "$base"
    printf 'wire_api = "responses"\n'
    printf 'requires_openai_auth = true\n'
    printf 'model_catalog_url = "%s/v1/model_catalog"\n' "$base"
  } >"$file.new"
  mv "$file.new" "$file"
  rm -f "$stripped"
}

codex_unmerge() {
  awk '
    BEGIN { managed = 0; provider = 0 }
    /^# managed by PROxyLLM: begin$/ { managed = 1; next }
    /^# managed by PROxyLLM: end$/ { managed = 0; next }
    managed { next }
    /^\[model_providers\.proxyllm\]/ { provider = 1; next }
    provider && /^\[/ { provider = 0 }
    provider { next }
    /managed by PROxyLLM/ { next }
    { print }
  ' "$1" >"$1.new" && mv "$1.new" "$1"
}

# codex_auth is the credential store Codex reads when the proxy provider asks
# for OpenAI authentication.
codex_auth() { printf '%s/.codex/auth.json' "$HOME"; }

# codex_auth_merge sets the two fields Codex reads from auth.json and leaves
# every other key in the user's file untouched.
codex_auth_merge() {
  CODEX_KEY="$PROXY_KEY" python3 - "$1" <<'PY'
import json, os, sys
path = sys.argv[1]
try:
    text = open(path, encoding="utf-8").read()
except FileNotFoundError:
    text = ""
if not text.strip():
    data = {}
else:
    try:
        data = json.loads(text)
    except ValueError:
        sys.exit("error: existing auth.json is not valid JSON")
data["OPENAI_API_KEY"] = os.environ["CODEX_KEY"]
data["auth_mode"] = "apikey"
with open(path, "w", encoding="utf-8") as fh:
    json.dump(data, fh, indent=2)
    fh.write("\n")
PY
}

codex_auth_unmerge() {
  python3 - "$1" <<'PY'
import json, sys
path = sys.argv[1]
try:
    with open(path, encoding="utf-8") as fh:
        data = json.load(fh)
except (FileNotFoundError, ValueError):
    sys.exit(0)
data.pop("OPENAI_API_KEY", None)
data.pop("auth_mode", None)
with open(path, "w", encoding="utf-8") as fh:
    json.dump(data, fh, indent=2)
    fh.write("\n")
PY
}

install_codex() {
  if [ "$have_python" != 1 ]; then
    CODEX_MODEL=""
    warn "Codex configuration needs python3 for the auth.json merge; skipping"
    return
  fi
  local suggest; suggest=$(printf '%s\n' "$MODELS" | head -n 1)
  if [ "$ASSUME_YES" = 1 ] || [ -n "$CLIS_ENV" ]; then
    CODEX_MODEL="$suggest"
  else
    MENU_START=$(MENU_START_FROM "${STATE_MODEL:-$suggest}" "$MODELS")
    CODEX_MODEL=$(choose_model "$suggest")
  fi
  CODEX_EFFORT="${STATE_EFFORT:-medium}"
  if [ "$ASSUME_YES" != 1 ] && [ -z "$CLIS_ENV" ]; then
    MENU_START=0
    local e
    e=$(menu_choose "Reasoning effort:" low medium high xhigh) || e="${STATE_EFFORT:-medium}"
    CODEX_EFFORT="$e"
  fi
  EFFORT_PICKED="$CODEX_EFFORT"
  propose "$(codex_config)" codex_merge
  propose "$(codex_auth)" codex_auth_merge
  log "Codex: model $CODEX_MODEL, effort $CODEX_EFFORT"
}

uninstall_codex() {
  local f bak
  f=$(codex_config)
  if [ -f "$f" ]; then
    if [ "$DRY_RUN" = 1 ]; then
      log "--- would remove the PROxyLLM blocks from $f"
    else
      cp -p "$f" "$f.bak.$(date +%s)"
      codex_unmerge "$f"
      log "cleaned $f"
    fi
  fi
  f=$(codex_auth)
  [ -f "$f" ] || return 0
  [ "$have_python" = 1 ] || { warn "python3 required to edit $f"; return 0; }
  if [ "$DRY_RUN" = 1 ]; then log "--- would remove the PROxyLLM key from $f"; return; fi
  bak="$f.bak.$(date +%s)"
  cp -p "$f" "$bak"
  codex_auth_unmerge "$f"
  # Every auth.json.bak copy holds the key, the uninstall's own and the
  # restore copies of the earlier installs; once the key is gone they must
  # not stay on the disk.
  rm -f "$f".bak.*
  chmod 600 "$f" || die "could not restrict the permissions of $f"
  log "cleaned $f"
}

# --- OpenCode -----------------------------------------------------------

opencode_config() { printf '%s/.config/opencode/opencode.json' "$HOME"; }

opencode_merge() {
  OPENCODE_BASE="$PROXY_URL" OPENCODE_MODEL="$OPENCODE_MAIN" OPENCODE_MODELS="$MODELS" OPENCODE_KEY="$OPENCODE_KEY" \
    python3 - "$1" <<'PY'
import json, os, sys
path = sys.argv[1]
try:
    text = open(path, encoding="utf-8").read()
except FileNotFoundError:
    text = ""
if not text.strip():
    data = {}
else:
    try:
        data = json.loads(text)
    except ValueError:
        sys.exit("error: existing opencode.json is not valid JSON")
providers = data.setdefault("provider", {})
models = {}
for name in os.environ["OPENCODE_MODELS"].splitlines()[:20]:
    if name:
        models[name] = {}
entry = {
    "npm": "@ai-sdk/openai-compatible",
    "name": "PROxyLLM",
    "options": {
        "baseURL": os.environ["OPENCODE_BASE"] + "/v1",
    },
    "models": models,
}
if os.environ["OPENCODE_KEY"]:
    entry["options"]["apiKey"] = os.environ["OPENCODE_KEY"]
providers["proxyllm"] = entry
data["model"] = "proxyllm/" + os.environ["OPENCODE_MODEL"]
with open(path, "w", encoding="utf-8") as fh:
    json.dump(data, fh, indent=2)
    fh.write("\n")
PY
}

opencode_unmerge() {
  python3 - "$1" <<'PY'
import json, sys
path = sys.argv[1]
try:
    with open(path, encoding="utf-8") as fh:
        data = json.load(fh)
except (FileNotFoundError, ValueError):
    sys.exit(0)
providers = data.get("provider")
if isinstance(providers, dict):
    providers.pop("proxyllm", None)
    if not providers:
        data.pop("provider", None)
providers = data.get("providers")
if isinstance(providers, dict):
    providers.pop("proxyllm", None)
    if not providers:
        data.pop("providers", None)
model = data.get("model")
if isinstance(model, str) and model.startswith("proxyllm/"):
    data.pop("model", None)
with open(path, "w", encoding="utf-8") as fh:
    json.dump(data, fh, indent=2)
    fh.write("\n")
PY
}

install_opencode() {
  if [ "$have_python" != 1 ]; then
    warn "OpenCode config needs python3 for the JSON merge; skipping"
    return
  fi
  local suggest; suggest=$(printf '%s\n' "$MODELS" | head -n 1)
  if [ "$ASSUME_YES" = 1 ] || [ -n "$CLIS_ENV" ]; then
    OPENCODE_MAIN="$suggest"
  else
    MENU_START=$(MENU_START_FROM "${STATE_MODEL:-$suggest}" "$MODELS")
    OPENCODE_MAIN=$(choose_model "$suggest")
  fi
  OPENCODE_KEY="$PROXY_KEY"
  propose "$(opencode_config)" opencode_merge
  log "OpenCode: model proxyllm/$OPENCODE_MAIN (key rides the config file)"
}

# --- shell rc export ------------------------------------------------------

# rc_file picks the operator's startup file the shell actually reads.
rc_file() {
  case "${SHELL##*/}" in
    zsh) printf '%s/.zshrc' "$HOME" ;;
    *) printf '%s/.bashrc' "$HOME" ;;
  esac
}

# uninstall_rc removes a managed PROXYLLM_API_KEY export block from the shell
# rc; the key itself lives in each CLI's own configuration.
uninstall_rc() {
  local f
  f=$(rc_file)
  [ -f "$f" ] || return 0
  grep -q '# managed by PROxyLLM: begin' "$f" || return 0
  if [ "$DRY_RUN" = 1 ]; then log "--- would remove the PROxyLLM export block from $f"; return 0; fi
  cp -p "$f" "$f.bak.$(date +%s)"
  awk '
    /^# managed by PROxyLLM: begin$/ { skip = 1; next }
    /^# managed by PROxyLLM: end$/ { skip = 0; next }
    skip { next }
    { print }
  ' "$f" >"$f.new" && mv "$f.new" "$f"
  log "cleaned $f"
} 

uninstall_opencode() {
  local f
  f=$(opencode_config)
  [ -f "$f" ] || return 0
  [ "$have_python" = 1 ] || { warn "python3 required to edit $f"; return 0; }
  if [ "$DRY_RUN" = 1 ]; then log "--- would remove the proxyllm provider from $f"; return; fi
  cp -p "$f" "$f.bak.$(date +%s)"
  opencode_unmerge "$f"
  chmod 600 "$f" 2>/dev/null || true
  log "cleaned $f"
}

usage() {
  cat <<'EOF'
Usage: install.sh [--dry-run] [--uninstall] [--yes]

  --dry-run    print the file changes instead of writing them
  --uninstall  remove the blocks this script wrote (config backups are kept;
               Codex auth.json backups are removed because they hold the key)
  --yes        accept defaults; use PROXYLLM_URL / PROXYLLM_API_KEY /
               PROXYLLM_CLIS for the answers

Environment: PROXYLLM_URL, PROXYLLM_API_KEY, PROXYLLM_CLIS (comma list).
EOF
}

for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY_RUN=1 ;;
    --uninstall) UNINSTALL=1 ;;
    --yes|-y) ASSUME_YES=1 ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument: $arg (try --help)" ;;
  esac
done

# --- prerequisites and JSON helpers --------------------------------------

command -v curl >/dev/null 2>&1 || die "curl is required"
have_python=0
if command -v python3 >/dev/null 2>&1; then
  have_python=1
elif ! command -v jq >/dev/null 2>&1; then
  die "python3 or jq is required to read the proxy model list"
fi

# json_ids prints the model ids the proxy's /v1/models answered with.
json_ids() {
  if [ "$have_python" = 1 ]; then
    python3 -c 'import json,sys
d=json.load(sys.stdin)
for m in d.get("data", []):
    if isinstance(m, dict) and m.get("id"):
        print(m["id"])'
  else
    jq -r '.data[].id // empty'
  fi
}

# --- remembered choices ---------------------------------------------------

# state_load sets STATE_* from ~/.config/proxyllm/installer.json. Never the
# key: the state file is where a "what did I pick last time" preference
# lives; the key answers only the run that asked for it.
state_load() {
  STATE_URL="" STATE_MODEL="" STATE_SMALL_MODEL="" STATE_EFFORT="" STATE_CLIS=""
  local f="${STATE_FILE:-$HOME/.config/proxyllm/installer.json}"
  [ -f "$f" ] || return 0
  [ "$have_python" = 1 ] || return 0
  local parsed
  parsed=$(python3 - "$f" <<'PYSTATE'
import json, sys
try:
    d = json.load(open(sys.argv[1], encoding="utf-8"))
except Exception:
    raise SystemExit(0)
def shq(s):
    return "'" + s.replace("'", "'\\''") + "'"
for key in ("url", "model", "small_model", "effort"):
    v = d.get(key)
    if isinstance(v, str) and v:
        print("STATE_" + key.upper() + "=" + shq(v))
v = d.get("clis")
if isinstance(v, list) and v:
    print("STATE_CLIS=" + shq(",".join(v)))
PYSTATE
) && eval "$parsed"
}

# state_save persists the run's choices (URL, models, effort, CLIs) — the
# key never rides this file.
state_save() {
  local f="${STATE_FILE:-$HOME/.config/proxyllm/installer.json}"
  [ "$have_python" = 1 ] || return 0
  [ -n "$URL_SAVED" ] || return 0
  S_URL="$URL_SAVED" S_MODEL="${STATE_MODEL_PICKED:-}" \
    S_SMALL="${SMALL_MODEL_PICKED:-}" S_EFFORT="${EFFORT_PICKED:-}" \
    S_CLIS="${SELECTED[*]:-}" \
    python3 - "$f" <<'PYSAVE'
import json, os, sys
data = {"url": os.environ["S_URL"], "model": os.environ["S_MODEL"],
        "effort": os.environ["S_EFFORT"],
        "clis": [c.strip() for c in os.environ["S_CLIS"].replace(" ", ",").split(",") if c.strip()]}
if os.environ["S_SMALL"] != "":
    data["small_model"] = os.environ["S_SMALL"]
os.makedirs(os.path.dirname(sys.argv[1]), exist_ok=True)
json.dump(data, open(sys.argv[1], "w", encoding="utf-8"), indent=2, sort_keys=True)
open(sys.argv[1], "a", encoding="utf-8").write("\n")
PYSAVE
}

# --- main ---------------------------------------------------------------

main() {
  local ok
  if [ "$UNINSTALL" = 1 ]; then
    state_load >/dev/null 2>&1 || true
    uninstall_claude
    uninstall_codex
    uninstall_opencode
    uninstall_rc
    local sf="${STATE_FILE:-$HOME/.config/proxyllm/installer.json}"
    if [ -f "$sf" ]; then
      if [ "$DRY_RUN" = 1 ]; then log "--- would remove $sf"; else rm -f "$sf"; log "removed $sf"; fi
    fi
    return
  fi

  state_load
  if [ "$ASSUME_YES" != 1 ]; then
    PROXY_URL="$STATE_URL"
  fi
  PROXY_URL="${PROXY_URL:-${PROXYLLM_URL:-}}"
  ask_url
  PROXY_URL="${PROXY_URL%/}"
  URL_SAVED="$PROXY_URL"
  ask_key
  probe
  select_clis

  if [ "${#SELECTED[@]}" -eq 0 ]; then log "Nothing selected."; return; fi
  if [ "$DRY_RUN" != 1 ] && [ "$ASSUME_YES" != 1 ] && [ -z "$CLIS_ENV" ]; then
    log "About to configure: ${SELECTED[*]}"
    local choice
    choice=$(menu_choose "Configure the selected CLIs?" "Configure them" "Abort") ||
      { log "aborted"; exit 0; }
    case "$choice" in Abort) log "aborted"; exit 0 ;; esac
  fi

  for cli in "${SELECTED[@]}"; do
    case "$cli" in
      claude) install_claude; STATE_MODEL_PICKED="$CLAUDE_MAIN";
        [ -n "${CLAUDE_HAIKU:-}" ] && SMALL_MODEL_PICKED="$CLAUDE_HAIKU" ;;
      codex) install_codex; STATE_MODEL_PICKED="$CODEX_MODEL" ;;
      opencode) install_opencode; STATE_MODEL_PICKED="$OPENCODE_MAIN" ;;
    esac
  done
  state_save

  verify
  closing_page
}

# verify asks the proxy for one real (one-token) completion with the chosen
# model, so a broken start surfaces here instead of in the CLI's first run.
verify() {
  [ "$DRY_RUN" = 1 ] && return 0
  local body model
  model="${STATE_MODEL_PICKED:-$(printf '%s\n' "$MODELS" | head -n 1)}"
  if body=$(curl -fsS --max-time 30 -X POST "$PROXY_URL/v1/chat/completions" \
      -H "Authorization: Bearer $PROXY_KEY" \
      -H "Content-Type: application/json" \
      -d "{\"model\":\"$model\",\"max_tokens\":1,\"messages\":[{\"role\":\"user\",\"content\":\"ping\"}]}"); then
    log "Verify: one completion answered through the proxy (model $model)."
  else
    log "Verify: the one-token probe failed — check the proxy log before starting the CLIs."
  fi
}

# closing_page prints the start command per configured CLI.
closing_page() {
  log ""
  log "Done. Start each CLI and check its first request in the PROxyLLM Logs page."
  local ok
  for ok in "${SELECTED[@]}"; do
    case "$ok" in
      claude) log "  Claude Code: claude" ;;
      codex) log "  Codex:       codex (reads the key from ~/.codex/auth.json)" ;;
      opencode) log "  OpenCode:    opencode" ;;
    esac
  done
  log "Choices are preselected next time: $HOME/.config/proxyllm/installer.json (never the key)."
}

# The test harness sources this file without running it.
if [ "${PROXYLLM_INSTALLER_NO_RUN:-0}" != "1" ]; then
  main
fi
