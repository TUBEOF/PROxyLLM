#!/usr/bin/env python3
"""M2 — the plain-start CLI matrix.

Every CLI runs the way a user starts it: the bare binary in a pseudo-terminal
(tmux), only its own config pointing at PROxyLLM — no -p, no --search, no
flags. The upstream is MockServer (deterministic, keyless), so the matrix is
reproducible on every PR.

Scenarios per CLI x upstream:
  answer  — send one prompt, the pane must show the simulated answer.
  recall  — turn 1 "remember 4711", turn 2 "which number?"; the second
            upstream request must carry the whole history (asserted from
            MockServer's request log), and the pane must show the answer.

Evidence is the pane text AND the upstream request log AND the proxy's
request_logs rows — a green cell proves the full loop.
"""

from __future__ import annotations

import argparse
import csv
import importlib.util
import io
import json
import os
import re
import secrets
import shutil
import subprocess
import sys
import time
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]

# The admin API client lives next to this driver; importlib keeps it loadable
# under `python3 -I`, which does not put the script directory on sys.path.
_spec = importlib.util.spec_from_file_location("admin", HERE / "admin.py")
admin = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(admin)

MODEL = "sim-model"
WEB_MODEL = "web-sim"
PANE_COLS, PANE_ROWS = 140, 44
UPSTREAM_PATH = "/v1/chat/completions"
CLI_MANIFEST = HERE / "cli_matrix.json"
ADMIN_CLIENT: admin.AdminClient | None = None
ALIAS_MODEL = ""

# The proxy stores its request log in PostgreSQL. This driver reads it through
# the psql client (no Python database package), and each run creates a schema
# of its own so cells never count another run's rows. DATABASE_URL comes from
# the environment (the matrix job sets it); the fallback is the local
# development instance internal/pgtest uses.
DEFAULT_DATABASE_URL = "postgres://proxyllm:proxyllm@127.0.0.1:5432/proxyllm?sslmode=disable"
DATABASE_URL = ""
DATABASE_BASE = ""
DATABASE_SCHEMA = ""


# --- proxy lifecycle -------------------------------------------------------


def start_proxy(home: Path, binary: Path, port: int) -> subprocess.Popen:
    data = home / "data"
    logs = home / "logs"
    run = home / "run"
    for d in (data, logs, run):
        d.mkdir(parents=True, exist_ok=True)
    key_path = data / "master.key"
    key_path.write_text(secrets.token_hex(32) + "\n")
    # A key IS a credential: the proxy refuses key files with group/other
    # bits (restored backups included). Match the first-start chmod here.
    key_path.chmod(0o600)
    env = dict(os.environ)
    env.update({
        "PROXYLLM_SERVER_ADDR": f"127.0.0.1:{port}",
        "DATABASE_URL": DATABASE_URL,
        "PROXYLLM_MASTER_KEY_PATH": str(key_path),
        "PROXYLLM_LOG_FORMAT": "json",
        "PROXYLLM_LOG_LEVEL": "info",
        # The simulated upstream is a loopback MockServer.
        "PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS": "1",
    })
    log = open(logs / "proxyllm.log", "ab")
    proc = subprocess.Popen([str(binary)], env=env, stdout=log, stderr=log)
    deadline = time.time() + 30
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=1) as r:
                if r.status == 200:
                    return proc
        except Exception:
            time.sleep(0.25)
    proc.kill()
    raise SystemExit("proxy did not become healthy; see logs/proxyllm.log")


def configure(home: Path, port: int, mockserver: str) -> str:
    """Admin-configure the instance against MockServer; returns the client key."""
    global ADMIN_CLIENT
    client = admin.AdminClient(f"http://127.0.0.1:{port}", str(home / "run" / "admin-cookies.txt"))
    user = "matrix-admin"
    password = secrets.token_hex(16)
    env_path = home / ".env"
    env_path.write_text(f"ADMIN_USER={user}\nADMIN_PASSWORD={password}\n")
    client.login(str(env_path), user, password)
    ADMIN_CLIENT = client
    admin.put(client, "/api/admin/providers/acc-sim", {
        "type": "custom-openai",
        "name": "Simulated upstream",
        "config": {"base_url": mockserver + "/v1"},
        "api_key": "simulated-key",
    })
    admin.put(client, "/api/admin/providers/acc-sim/enabled", {"enabled": True})
    admin.put(client, "/api/admin/models/" + MODEL, {
        "provider_id": "acc-sim", "name": MODEL, "capabilities": {}, "compat": {},
    })
    # The web scenario's model gets the emulated web tools added because the
    # Firecrawl account below serves the families and the request declares
    # none; MockServer also plays the Firecrawl v2 backend.
    admin.put(client, "/api/admin/models/" + WEB_MODEL, {
        "provider_id": "acc-sim", "name": WEB_MODEL,
        "capabilities": {}, "compat": {},
    })
    admin.put(client, "/api/admin/providers/acc-firecrawl", {
        "type": "firecrawl",
        "name": "Simulated web tools",
        "config": {"base_url": mockserver},
        "api_key": "simulated-key",
    })
    admin.put(client, "/api/admin/providers/acc-firecrawl/enabled", {"enabled": True})
    # Claude Code's env pins model names (claude-sonnet-4-6, ...); the alias
    # row routes every claude-* name onto the simulated upstream. opencode's
    # seed config names its provider model "proxy-chat" (the id the alias
    # row maps the same way), so it rides the same row.
    admin.put(client, "/api/admin/settings", {
        "key": "model_aliases",
        "value": json.dumps({"claude-*": MODEL, "proxy-chat": MODEL, "proxyllm/proxy-chat": MODEL, MODEL: MODEL}, separators=(",", ":"), sort_keys=True),
    })
    payload = admin.post(client, "/api/admin/keys", {"name": "cli-plain"})
    key = payload.get("key", "")
    if not key:
        raise SystemExit("client key creation returned no key")
    return key


def fresh_upstream(mockserver: str, scenario: str, cli: str) -> str:
    """One provider account per fault cell: the breaker and quota cooldowns are
    keyed by account, so sharing one would poison the next cell."""
    if ADMIN_CLIENT is None:
        raise SystemExit("admin client not configured")
    tag = f"{scenario}-{cli}".replace("_", "-")
    account = f"acc-{tag}"
    model = f"{tag}-sim"
    admin.put(ADMIN_CLIENT, f"/api/admin/providers/{account}", {
        "type": "custom-openai",
        "name": f"Simulated {tag}",
        "config": {"base_url": mockserver + "/v1"},
        "api_key": "simulated-key",
    })
    admin.put(ADMIN_CLIENT, f"/api/admin/providers/{account}/enabled", {"enabled": True})
    admin.put(ADMIN_CLIENT, "/api/admin/models/" + model, {
        "provider_id": account, "name": model, "capabilities": {}, "compat": {},
    })
    return model


def fresh_fallback_pair(mockserver: str, cli: str) -> tuple[str, str, str]:
    """Two provider accounts, one model each, linked source → target through
    the model-fallback write. Two custom rows without a tag are separate
    provider groups, so the link passes the write's own-provider refusal."""
    if ADMIN_CLIENT is None:
        raise SystemExit("admin client not configured")
    tag = f"model-fallback-{cli}"
    source_model, target_model = f"{tag}-src", f"{tag}-dst"
    source_account, target_account = f"acc-{tag}-a", f"acc-{tag}-b"
    for account, label in ((source_account, "A"), (target_account, "B")):
        admin.put(ADMIN_CLIENT, f"/api/admin/providers/{account}", {
            "type": "custom-openai",
            "name": f"Simulated {tag} {label}",
            "config": {"base_url": mockserver + "/v1"},
            "api_key": "simulated-key",
        })
        admin.put(ADMIN_CLIENT, f"/api/admin/providers/{account}/enabled", {"enabled": True})
    admin.put(ADMIN_CLIENT, "/api/admin/models/" + source_model, {
        "provider_id": source_account, "name": source_model,
        "capabilities": {}, "compat": {},
    })
    admin.put(ADMIN_CLIENT, "/api/admin/models/" + target_model, {
        "provider_id": target_account, "name": target_model,
        "capabilities": {}, "compat": {},
    })
    admin.put(ADMIN_CLIENT, "/api/admin/model-fallbacks", {
        "model": source_model, "targets": [target_model],
    })
    return source_model, target_model, target_account


def set_aliases(model: str) -> None:
    """Point the claude-* names at one model. Claude Code validates its model
    names locally, so the cell maps a recognized name instead of overriding
    the env with a synthetic one. The GET refreshes the CSRF token the
    client must echo on the write."""
    if ADMIN_CLIENT is None:
        raise SystemExit("admin client not configured")
    admin.get_json(ADMIN_CLIENT, "/api/admin/settings")
    aliases = {"claude-*": model, "proxy-chat": model, "proxyllm/proxy-chat": model, MODEL: model, WEB_MODEL: WEB_MODEL}
    admin.put(ADMIN_CLIENT, "/api/admin/settings", {
        "key": "model_aliases",
        "value": json.dumps(aliases, separators=(",", ":"), sort_keys=True),
    })


# --- MockServer expectations ------------------------------------------------


def ms_reset(mockserver: str) -> None:
    req = urllib.request.Request(mockserver + "/mockserver/reset", data=b"{}", method="PUT")
    with urllib.request.urlopen(req, timeout=5):
        pass


# Observed wire facts (2026-11 codex 0.166 / claude-code 2.1.316 /
# opencode 1.19.5): codex negotiates the Responses WebSocket and its
# dispatches carry stream:true (plain string message content), and it drives
# utility calls — task-title generation — as STREAMED requests quoting the
# conversation; Claude streams every Messages turn and sends the user prompt
# as its own text part. MockServer's LLM response follows the expectation's
# streaming flag only, and its JSON matcher wants exact leaf values, so each
# turn is pinned by its exact last user message in the CLI's own shape, later
# turns ranked higher (their request carries earlier prompts in history). The
# fallback buckets catch the utility traffic so no upstream call 404s (the
# proxy would log the failure and fail the clean-rows check). opencode 1.19.5
# streams every call it makes — the model turns (11 function tools around
# its system prompt, the typed prompt as a plain-string last message) plus
# one title call right after the first prompt; the title call quotes the
# conversation with the prompt as its OWN last message, so content pinning
# cannot tell the two apart, but it sends no tool definitions — turns are
# pinned STRUCTURALLY, and turn_requests requires tools for it
# (TOOLS_PINNED). No opencode account and no first-run dialogs: the config's
# custom provider (@ai-sdk/openai-compatible with options.apiKey) is the
# documented no-login path, and the fresh TUI starts straight into the
# composer with the seeded model; assistant replies are stored verbatim, so
# the structural rank matcher's history pin holds.
def _put_expectation(mockserver: str, body: dict, label: str) -> None:
    try:
        call = urllib.request.Request(
            mockserver + "/mockserver/expectation",
            data=json.dumps(body).encode(), method="PUT",
            headers={"Content-Type": "application/json"})
        with urllib.request.urlopen(call, timeout=5) as r:
            if r.status != 201:
                raise SystemExit(f"expectation {label!r} -> HTTP {r.status}")
    except urllib.error.HTTPError as exc:
        detail = exc.read().decode("utf-8", "replace")[:300]
        raise SystemExit(f"expectation {label!r} -> HTTP {exc.code}: {detail}") from exc


def _mock_expectation(mockserver: str, completion: dict, priority: int,
                      times: int | None = None, matcher: dict | None = None,
                      path: str = UPSTREAM_PATH, provider: str = "OPENAI",
                      model: str = MODEL, chaos: dict | None = None) -> None:
    req: dict = {"method": "POST", "path": path}
    if matcher:
        req["body"] = {"type": "JSON", "json": matcher, "matchType": "LOOSE"}
    llm: dict = {"provider": provider, "model": model, "completion": completion}
    if chaos:
        llm["chaos"] = chaos
    body: dict = {"httpRequest": req, "httpLlmResponse": llm, "priority": priority}
    if times is not None:
        body["times"] = {"remainingTimes": times, "unlimited": False}
    _put_expectation(mockserver, body, str(completion.get("text", "")))


def mock_mode_pinned(mockserver: str, completion: dict, priorities: tuple[int, int],
                     cli: str, prompt: str, rank: int, turns: list[tuple[str, str]],
                     model: str) -> None:
    """Install a tool-call pin for the client's transport mode only.

    The proxy dispatches an emulated round in the mode it reads the client's
    answer in, so a pin for the OTHER mode is a trap: the streaming and
    non-streaming matchers differ only by the `stream` field, which a
    non-streaming body omits entirely — and the non-streaming pin therefore
    matches a streamed dispatch too, answering it with a JSON body the SSE
    reader cannot terminate. priorities is (streaming, non-streaming)."""
    streaming = STREAMING[cli]
    priority = priorities[0] if streaming else priorities[1]
    _mock_expectation(mockserver, dict(completion, streaming=streaming), priority, times=1,
                      matcher=pinned_matcher(cli, prompt, rank, turns, streaming), model=model)


def mock_http_response(mockserver: str, path: str, status: int, body: str,
                       priority: int, times: int | None = None,
                       matcher: dict | None = None,
                       headers: list[dict] | None = None) -> None:
    req: dict = {"method": "POST", "path": path}
    if matcher:
        req["body"] = {"type": "JSON", "json": matcher, "matchType": "LOOSE"}
    response: dict = {"statusCode": status, "body": body}
    if headers:
        response["headers"] = headers
    doc: dict = {"httpRequest": req, "httpResponse": response, "priority": priority}
    if times is not None:
        doc["times"] = {"remainingTimes": times, "unlimited": False}
    _put_expectation(mockserver, doc, f"HTTP {status} {path}")


# Senders wrapping message content in an array of typed parts instead of a
# plain string; the pinned matcher holds the prompt in the text part. The
# proxy forwards claude-code's turns as typed part arrays, and MockServer's
# LOOSE one-part subset still pins the turn.
PART_ARRAY = {"claude-code"}


# CLIs that wrap the typed prompt in a larger user message on the wire, keyed
# to the fixed scaffold they append: the pinned MockServer matcher must carry
# prompt + scaffold while the real-turn check accepts the prompt as its
# prefix.
WRAPS_PROMPT: dict[str, str] = {}

# CLIs whose sent user message carries the typed prompt as a PREFIX, with
# more text appended after it.
PREFIX_TURN: set[str] = set()


# CLIs whose typed prompt reaches the wire as a part ARRAY on the first turn
# but as a plain string afterwards: the part-array matcher pins the first
# turn, later turns pin the plain string.
PART_ARRAY_FIRST_TURN: set[str] = set()


def last_user_content(cli: str, prompt: str) -> str:
    """The user message content the CLI puts on the wire for one typed prompt."""
    return prompt + WRAPS_PROMPT.get(cli, "")


# CLIs whose turns cannot be pinned by exact user-message content (opencode's
# title call quotes the prompt as its own last message but sends no tools):
# their matcher is the structural discriminator instead — a real turn is the
# request that carries tool definitions, and turn >= 2 carries the previous
# turn's (verbatim) assistant reply in the history. See the wire-facts note
# above.
STRUCTURE_PINNED = {"opencode"}


# CLIs whose ONLY upstream requests carrying tool definitions are their real
# model turns (see STRUCTURE_PINNED): turn_requests skips the utility calls
# whose last message is the prompt itself, tool-less on the wire and possibly
# carrying only the families the proxy added.
TOOLS_PINNED = {"opencode"}

# The web families the proxy adds to a request that declares no web tool. A
# TOOLS_PINNED client's utility call is tool-less on the wire, so after the
# addition it carries exactly these names; a real model turn carries the
# client's own tools beside them.
INJECTED_WEB_FAMILIES = {"web_search", "web_fetch"}


def pinned_matcher(cli: str, prompt: str, rank: int,
                   turns: list[tuple[str, str]], streaming: bool) -> dict:
    """The MockServer matcher a real turn's last user message must satisfy."""
    matcher: dict = {"messages": [{"role": "user", "content": last_user_content(cli, prompt)}]}
    if cli in STRUCTURE_PINNED:
        matcher = {"tools": [{"type": "function"}]}
        if streaming:
            matcher["stream"] = True
        if rank:
            matcher["messages"] = [{"role": "assistant", "content": turns[rank - 1][1]}]
    if streaming:
        matcher.setdefault("stream", True)
    first = cli in PART_ARRAY_FIRST_TURN
    if cli in PART_ARRAY and (rank == 0 or not first):
        matcher["messages"][0]["content"] = [{"text": prompt}]
    return matcher


def mock_pinned(mockserver: str, cli: str, turns: list[tuple[str, str]], streaming: bool,
                model: str = MODEL) -> None:
    for rank, (prompt, text) in enumerate(turns):
        matcher = pinned_matcher(cli, prompt, rank, turns, streaming)
        priority = (150 if streaming else 140) + 10 * rank
        _mock_expectation(mockserver, {"text": text, "streaming": streaming}, priority,
                          matcher=matcher, model=model)


def mock_pinned_dual(mockserver: str, cli: str, turns: list[tuple[str, str]],
                     model: str) -> None:
    """Install both wire modes for a synthetic model: the CLI's stream choice
    is not guaranteed, and a stream matcher must not pin the wrong shape."""
    for rank, (prompt, text) in enumerate(turns):
        _mock_expectation(mockserver, {"text": text, "streaming": True},
                          170 + 10 * rank, model=model,
                          matcher=pinned_matcher(cli, prompt, rank, turns, True))
        _mock_expectation(mockserver, {"text": text, "streaming": False},
                          165 + 10 * rank, model=model,
                          matcher=pinned_matcher(cli, prompt, rank, turns, False))


def mock_fallback(mockserver: str, text: str, streaming: bool, model: str = MODEL) -> None:
    # The fallback answers WHATEVER shape the CLI sends: the streaming flag
    # describes the scenario's own turns, but a utility call of the same CLI
    # may use the other wire mode (the newer CLIs stream their auxiliary
    # small-model requests); answering the wrong mode makes the proxy read a
    # stream that ends without a terminal event. Both shapes, one text.
    _mock_expectation(mockserver, {"text": text, "streaming": True}, 10,
                      matcher={"stream": True}, model=model)
    _mock_expectation(mockserver, {"text": text, "streaming": False}, 9,
                      model=model)


def turn_requests(reqs: list[dict], prompt: str, cli: str = "",
                  path: str = UPSTREAM_PATH, tool_result: bool = False) -> list[dict]:
    """Real model turns, not utility calls: upstream requests whose LAST
    message carries the prompt as an exact message or text part (codex's
    title calls quote the conversation, so containment would count them).
    Runtime-metadata user messages some CLIs append after the prompt never
    carry it, so the cli's hint drops them from the LAST message check.
    For a TOOLS_PINNED client the utility (title) call is still skipped once
    the proxy has added the web families to it: a request whose only tools
    are the added families carries no client tool, so it cannot be a model
    turn; the real turn carries the client's own tools beside them.
    With tool_result, the turn after a tool call is the one
    whose last message is the tool result (OpenAI role=tool, Anthropic
    tool_result part) and whose body carries the prompt somewhere."""
    out = []
    for r in reqs:
        if r.get("path") != path:
            continue
        payload = (r.get("body") or {}).get("json") or {}
        if cli in TOOLS_PINNED:
            names = set(_declared_tool_names(r))
            if not names or names <= INJECTED_WEB_FAMILIES:
                # opencode's title call, before or after the proxy added the
                # families to the tool-free request.
                continue
        msgs = payload.get("messages") or []
        hint = RUNTIME_HINTS.get(cli)
        if hint:
            msgs = [m for m in msgs if hint not in str(m.get("content") or "")]
        if not msgs:
            continue
        last = msgs[-1]
        content = last.get("content")
        if tool_result:
            is_tool = last.get("role") in ("tool", "function") or (
                isinstance(content, list)
                and any(isinstance(p, dict) and p.get("type") == "tool_result" for p in content)
            )
            if is_tool and prompt in json.dumps(payload):
                out.append(r)
            continue
        if last.get("role") != "user":
            continue
        if isinstance(content, str):
            if content == prompt or (WRAPS_PROMPT.get(cli) and content.startswith(prompt)) \
                    or (cli in PREFIX_TURN and content.startswith(prompt)):
                out.append(r)
        elif isinstance(content, list):
            if any(isinstance(p, dict) and p.get("type") == "text" and p.get("text") == prompt
                   for p in content):
                out.append(r)
    return out


def ms_requests(mockserver: str) -> list[dict]:
    req = urllib.request.Request(
        mockserver + "/mockserver/retrieve?type=REQUESTS&format=JSON",
        data=b"{}", method="PUT", headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=5) as r:
        return json.loads(r.read().decode())


# plain_command is the user's start: the bare binary, no arguments.
def plain_command(manifest: Path) -> str:
    return json.loads(manifest.read_text()).get("command", "")


# A CLI is "ready" once its own chrome painted; each TUI names itself.
READY_MARKERS = {"codex": "codex", "claude-code": "Claude",
                 # opencode paints its banner then the composer directly (no
                 # auth, no theme picker with a config-seeded provider), so
                 # the fresh composer's placeholder is the ready state.
                 "opencode": "Ask anything"}

# How each CLI's model turns stream upstream, and what the catch-all bucket
# answer must look like to absorb the utility traffic (title generation):
# codex buffers turns but streams its title calls, claude-code streams
# nothing but turns, opencode streams its model turns and its one title call.
STREAMING = {"codex": True, "claude-code": True, "opencode": True}
FALLBACK_STREAMING = {"codex": True, "claude-code": False, "opencode": True}


# User-message markers that are runtime metadata, not model turns, keyed by
# CLI; see turn_requests. The supported clients append none today.
RUNTIME_HINTS: dict[str, str] = {}

# First-run dialogs some TUIs paint before the composer; each entry waits for
# its pane text, then presses keys. claude-code 2.1.316's trust dialog
# defaults to "No, exit" — the Down moves it to "Yes, I trust this folder";
# a blind Enter there exits the CLI with an empty pane.
ONBOARDING = {
    "claude-code": [
        ("Choose the text style", ["Enter"]),
        ("Press Enter to continue", ["Enter"]),
        ("Quick safety check", ["Down", "Enter"]),
    ],
}


def kill_codex_daemons() -> None:
    """codex 0.166 spawns a per-CODEX_HOME app-server daemon whose control
    socket lives in /tmp/codex-daemon-1000. The driver wipes the home every
    run but the daemon and its socket survive; the next run's TUI then dies
    with 'app-server control socket is already in use' and an empty pane.
    A fresh CI box has neither; killing the strays restores that state."""
    out = subprocess.run(["pgrep", "-f", "codex app-server"],
                         capture_output=True, text=True).stdout
    for pid in out.split():
        subprocess.run(["kill", pid], check=False)
    sockets = Path("/tmp/codex-daemon-1000")
    if sockets.is_dir():
        for entry in sockets.iterdir():
            entry.unlink(missing_ok=True)


# --- tmux driver ------------------------------------------------------------


def tmux(*args: str, check: bool = True) -> str:
    out = subprocess.run(["tmux", *args], capture_output=True, text=True, check=check)
    return out.stdout


def tmux_spawn(name: str, cwd: Path, env: dict, command: list[str], run_dir: Path) -> None:
    argv = ["env", *[f"{k}={v}" for k, v in env.items()], *command]
    quoted = " ".join("'" + a.replace("'", "'\\''") + "'" for a in argv)
    # The evidence must be attached before the CLI starts, or a client that
    # dies instantly wins the race (and a dead pane takes its tmux session
    # down, leaving the job nothing to upload): the window is created on a
    # placeholder process, remain-on-exit keeps the dead screen capturable,
    # pipe-pane tees every byte the pty got (stdout+stderr as the user sees
    # it) into the run dir, and only then is the placeholder swapped for the
    # real command — so a boot-time crash or stall leaves its console output
    # behind. A crashed earlier driver run may have left this cell's session
    # behind; kill it so the name is free again (no-op on a fresh CI box).
    tmux("kill-session", "-t", name, check=False)
    tmux("new-session", "-d", "-s", name, "-x", str(PANE_COLS), "-y", str(PANE_ROWS), "-c", str(cwd), "sleep 30")
    tmux("set-option", "-t", name, "remain-on-exit", "on")
    tmux("set-option", "-t", name, "history-limit", "10000")
    pane_log = run_dir / "pane.log"
    tmux("pipe-pane", "-t", name, f"cat >> '{pane_log}'")
    tmux("respawn-pane", "-k", "-t", name, quoted)


def collect_logs(run_dir: Path) -> None:
    """Copy the log files each CLI wrote under its own home/config tree into
    the cell's run dir, so the artifact carries a client's own boot log (e.g.
    a TUI's core log) next to the pane stream."""
    logs = run_dir / "client-logs"
    logs.mkdir(parents=True, exist_ok=True)
    for base in ("home", "config", "data", "cache"):
        root = run_dir / base
        if not root.is_dir():
            continue
        for log in root.rglob("*.log"):
            try:
                rel = str(log.relative_to(root))
                target = logs / f"{base}--{rel}".replace(os.sep, "-")
                shutil.copy2(log, target)
            except OSError:
                pass  # a mid-write log file is not worth failing the cell over


def tmux_send(name: str, text: str) -> None:
    tmux("send-keys", "-t", name, "-l", text)
    tmux("send-keys", "-t", name, "Enter")


def tmux_pane(name: str) -> str:
    return tmux("capture-pane", "-p", "-t", name, check=False)


def tmux_pane_scroll(name: str) -> str:
    """Scrollback capture with wrapped lines joined, for large-output cells."""
    return tmux("capture-pane", "-p", "-J", "-S", "-4000", "-t", name, check=False)


ANSI_RE = re.compile(
    r"\x1b\[[0-9;?<=>$]*[ -/]*[@-~]"        # CSI (cursor, colour, modes)
    r"|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)"   # OSC (titles, links)
    r"|\x1b[()][A-Za-z0-9]"                 # charset selection
    r"|\x1b[=>]"                            # keypad modes
    r"|\r")


def pane_stream(run_dir: Path) -> str:
    """Every byte the TUI painted, escapes stripped. Virtualized renderers
    (claude-code, codex, opencode) paint only the window they show, so the
    visible pane proves the tail and this stream proves the unicode line
    around it — not the full 20 KB prefix."""
    return ANSI_RE.sub("", (run_dir / "pane.log").read_text(encoding="utf-8", errors="replace"))


# A mid-stream error must reach the user: every TUI paints some error text
# (each in its own words), and a client that silently re-sent the turn has
# equally seen the failure. Shared by the two mid-stream fault cells.
STREAM_ERROR = re.compile(r"(?i)(error|fail|exception|issue|not found|exceed|unavailable)")

# Some TUIs report a mid-stream failure behind a counter instead of painting
# the error; a count that grew after the fault is their terminal-outcome
# evidence.
WARNING_COUNT = re.compile(r"(\d+)\s+warnings?")


def warning_count(pane: str) -> int:
    return max((int(m.group(1)) for m in WARNING_COUNT.finditer(pane)), default=0)


def surfaced_error(before: str, after: str) -> bool:
    """The fault must reach the user as new pane text: an error line the
    pre-fault pane did not carry, or a warnings counter that grew. Chrome
    that already said "error" before the turn must not count."""
    if warning_count(after) > warning_count(before):
        return True
    seen = {line.strip() for line in before.splitlines()}
    return any(STREAM_ERROR.search(line) and line.strip() not in seen
               for line in after.splitlines())


# Some CLIs flush stdin when they repaint the composer after every turn, so
# typed-ahead input is discarded: wait until the composer prompt itself is
# the pane's last line before typing. The supported clients have none today.
PROMPT_TAIL: dict[str, str] = {}


def wait_pane_tail(name: str, tail: str, timeout: float, what: str) -> None:
    """Wait until the pane's last non-empty line is the fresh composer prompt."""
    deadline = time.time() + timeout
    last = ""
    while time.time() < deadline:
        last = tmux_pane(name)
        lines = [ln.rstrip() for ln in last.splitlines() if ln.strip()]
        if lines and lines[-1] == tail:
            return
        time.sleep(0.5)
    raise AssertionError(f"{what}: composer prompt {tail!r} is not the pane's last line; last pane:\n{last}")


def submit(name: str, cli: str, text: str) -> None:
    """Send one prompt and submit it. The first Enter can race the TUI's own
    async input handling, so a second Enter follows while the composer still
    holds the text; an Enter on an empty composer is a no-op."""
    if tail := PROMPT_TAIL.get(cli):
        wait_pane_tail(name, tail, 30, "composer")
    tmux_send(name, text)
    time.sleep(1.0)
    tmux_send(name, "")
    pane = tmux_pane(name)
    if text in pane.split("›")[-1] if "›" in pane else False:
        pass  # composer still holds it — the extra Enter above was submitted
    # Give the TUI a beat; a second Enter is harmless either way.
    time.sleep(1.5)
    tmux_send(name, "")
    time.sleep(1.0)


def wait_pane_count(name: str, marker: str, want: int, timeout: float, what: str) -> str:
    deadline = time.time() + timeout
    last = ""
    while time.time() < deadline:
        last = tmux_pane(name)
        if last.count(marker) >= want:
            return last
        time.sleep(0.5)
    raise AssertionError(f"{what}: pane shows {marker!r} {last.count(marker)}x, want {want}; last pane:\n{last}")


def wait_pane(name: str, marker: str, timeout: float, what: str) -> str:
    deadline = time.time() + timeout
    last = ""
    while time.time() < deadline:
        last = tmux_pane(name)
        if marker in last:
            return last
        time.sleep(0.5)
    raise AssertionError(f"{what}: pane never showed {marker!r}; last pane:\n{last}")


def wait_pane_optional(name: str, marker: str, timeout: float) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if marker in tmux_pane(name):
            return True
        time.sleep(0.5)
    return False


def wait_file(path: Path, marker: str, timeout: float, what: str) -> str:
    """Wait until a client's own log file carries a marker; return the text."""
    deadline = time.time() + timeout
    text = ""
    while time.time() < deadline:
        if path.exists():
            text = path.read_text(encoding="utf-8", errors="replace")
            if marker in text:
                return text
        time.sleep(0.3)
    raise AssertionError(f"{what}: {path.name} never showed {marker!r}; last text:\n{text[-2000:]}")


def onboard(name: str, cli: str) -> None:
    """Walk the CLI's first-run dialogs; nothing to do when it starts clean."""
    for marker, keys in ONBOARDING.get(cli, ()):
        wait_pane(name, marker, 45, f"onboarding: {marker!r}")
        for key in keys:
            tmux("send-keys", "-t", name, key)
            time.sleep(0.4)
    time.sleep(1.5)


def start_cell(cli: str, manifest: Path, home: Path, base_url: str, key: str,
               label: str, model: str = MODEL,
               env_extra: dict[str, str] | None = None) -> tuple[str, Path]:
    """Spawn one plain-start cell and wait for its chrome and composer."""
    global ALIAS_MODEL
    if cli in ("claude-code", "opencode"):
        # Both send a fixed wire model name the proxy resolves through the
        # alias map; every other adapter renders the cell's model directly.
        set_aliases(model)
        ALIAS_MODEL = model
    run_dir = home / "clients" / cli / label
    if run_dir.exists():
        shutil.rmtree(run_dir)
    env, cwd = prepare(manifest, run_dir, base_url, key, model, env_extra)
    name = f"plain-{cli}-{label}"
    tmux_spawn(name, cwd, env, [plain_command(manifest)], run_dir)
    try:
        onboard(name, cli)
        wait_pane(name, READY_MARKERS.get(cli, cli), 45, "startup")
    except BaseException:
        # A failed startup owes the runner the same cleanup as a finished
        # cell: kill the session, collect its logs, drain in-flight traffic.
        finish_cell(name, run_dir)
        raise
    return name, run_dir


def finish_cell(name: str, run_dir: Path) -> None:
    global ALIAS_MODEL
    collect_logs(run_dir)
    tmux("kill-session", "-t", name, check=False)
    if run_dir.parent.name == "codex":
        kill_codex_daemons()
    if ALIAS_MODEL:
        set_aliases(MODEL)
        ALIAS_MODEL = ""
    # Let the killed client's in-flight retries drain before the next cell
    # resets MockServer; otherwise one cell's retry can consume the next
    # cell's one-shot fault expectation and mis-attribute its request row.
    try:
        wait_proxy_quiet()
    except Exception:
        pass


# --- CLI bootstrap -----------------------------------------------------------


def render(value: str, ctx: dict[str, str]) -> str:
    for key, val in ctx.items():
        value = value.replace("{{" + key + "}}", str(val))
    return value


def prepare(manifest_path: Path, run_dir: Path, base_url: str, key: str,
            model: str,
            env_extra: dict[str, str] | None = None) -> tuple[dict, Path]:
    manifest = json.loads(manifest_path.read_text())
    dirs = {
        "RUN_DIR": str(run_dir),
        "HOME": str(run_dir / "home"),
        "CONFIG_DIR": str(run_dir / "config"),
        "DATA_DIR": str(run_dir / "data"),
        "CACHE_DIR": str(run_dir / "cache"),
        "TMP_DIR": str(run_dir / "tmp"),
        "WORK_DIR": str(run_dir / "work"),
        "BASE_URL": base_url,
        "CLIENT_KEY": key,
        "MODEL": model,
        "PROMPT": "",
        "IMAGE": "",
        "FILE": str(run_dir / "work" / "notes.txt"),
        "MARKER": "PROXYLLM-LIVE-MARKER-7Q",
    }
    # Only the *_DIR keys are paths; BASE_URL, CLIENT_KEY, MODEL and MARKER
    # are render values, and mkdir'ing them dropped stray directories named
    # after a URL, a key or a model into the CWD.
    for k in ("RUN_DIR", "HOME", "CONFIG_DIR", "DATA_DIR", "CACHE_DIR", "TMP_DIR", "WORK_DIR"):
        Path(dirs[k]).mkdir(parents=True, exist_ok=True)
    os.chmod(dirs["HOME"], 0o700)
    Path(dirs["FILE"]).write_text("PROXYLLM-LIVE-MARKER-7Q\nsecond line\n")

    env: dict[str, str] = {}
    for keep in manifest.get("env_keep", ["PATH", "LANG", "LC_ALL", "TERM", "TMPDIR"]):
        if keep in os.environ:
            env[keep] = os.environ[keep]
        elif keep == "TERM":
            # A TUI cannot run without a terminal type; a driver context
            # frequently has none.
            env["TERM"] = "xterm-256color"
        elif keep in ("LANG", "LC_ALL"):
            # A CI runner has neither set, and locale-dependent output would
            # otherwise differ across runners and drop a pinned matcher. The
            # default must resolve to a real language name — C.UTF-8 does not
            # (the C locale maps to no language) — so use the standard Ubuntu
            # user session locale, only when nothing is set (never overriding
            # an operator's real locale).
            env[keep] = "en_US.UTF-8"
    for k, v in (manifest.get("env") or {}).items():
        env[k] = render(str(v), dirs)
    env.update({
        "HOME": dirs["HOME"],
        "XDG_CONFIG_HOME": dirs["CONFIG_DIR"],
        "XDG_DATA_HOME": dirs["DATA_DIR"],
        "XDG_CACHE_HOME": dirs["CACHE_DIR"],
        "TMPDIR": dirs["TMP_DIR"],
        "NO_PROXY": "127.0.0.1,localhost",
        "no_proxy": "127.0.0.1,localhost",
    })
    # A scenario's own switches ride above the adapter's environment, so one
    # cell can enable a client feature without changing every other cell.
    if env_extra:
        env.update(env_extra)
    for rel, content in (manifest.get("files") or {}).items():
        target = Path(render(rel, dirs))
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(render(str(content), dirs))
        target.chmod(0o600)
    return env, Path(dirs["WORK_DIR"])


# --- proxy evidence ----------------------------------------------------------


def psql(dsn: str, sql: str, schema: str = "") -> str:
    """Run one statement and return psql's CSV output (tuples only). libpq
    rejects search_path as a URI parameter, so a non-empty `schema` goes
    through PGOPTIONS, libpq's documented way to set a session option."""
    binary = shutil.which("psql")
    if binary is None:
        raise SystemExit(
            "psql is required to read the proxy's request log; install postgresql-client")
    env = dict(os.environ)
    if schema:
        env["PGOPTIONS"] = f"-c search_path={schema}"
    proc = subprocess.run(
        [binary, dsn, "-X", "-q", "-v", "ON_ERROR_STOP=1", "-t", "--csv", "-c", sql],
        capture_output=True, text=True, timeout=30, env=env)
    if proc.returncode != 0:
        raise SystemExit(f"psql failed ({proc.returncode}): {proc.stderr.strip()}")
    return proc.stdout


def db_query(sql: str) -> str:
    return psql(DATABASE_BASE, sql, DATABASE_SCHEMA)


def parse_rows(out: str, int_columns: int) -> list[tuple]:
    """CSV records to row tuples: leading columns are ints, the rest text.
    A NULL and an empty text column both read as "" (the assertions only
    test truthiness)."""
    rows = []
    for record in csv.reader(io.StringIO(out)):
        if not record:
            continue
        rows.append(tuple(int(v) for v in record[:int_columns]) + tuple(record[int_columns:]))
    return rows


def open_database() -> None:
    """Create the run's schema and build the DSN the proxy receives."""
    global DATABASE_URL, DATABASE_SCHEMA, DATABASE_BASE
    DATABASE_BASE = os.environ.get("DATABASE_URL") or DEFAULT_DATABASE_URL
    DATABASE_SCHEMA = "cli_matrix_" + secrets.token_hex(6)
    psql(DATABASE_BASE, f'CREATE SCHEMA "{DATABASE_SCHEMA}"')
    url = urllib.parse.urlsplit(DATABASE_BASE)
    # Drop a caller-supplied search_path: the run's schema must win.
    query = [(k, v) for k, v in urllib.parse.parse_qsl(url.query) if k != "search_path"]
    query.append(("search_path", DATABASE_SCHEMA))
    DATABASE_URL = urllib.parse.urlunsplit(url._replace(query=urllib.parse.urlencode(query)))


def close_database() -> None:
    if DATABASE_SCHEMA:
        psql(DATABASE_BASE, f'DROP SCHEMA IF EXISTS "{DATABASE_SCHEMA}" CASCADE')


def max_request_id() -> int:
    out = db_query("SELECT COALESCE(MAX(id), 0) FROM request_logs").strip()
    return int(out)


def proxy_rows(since: int = 0) -> list[tuple]:
    """Request-log rows after the per-cell baseline; a deliberate fault row
    from an earlier cell can therefore never poison a later clean-row check."""
    return parse_rows(
        db_query(f"SELECT id, status, error_redacted FROM request_logs "
                 f"WHERE id > {int(since)} ORDER BY id"),
        2)


def wait_proxy_quiet(timeout: float = 10, quiet: float = 3.0) -> int:
    """Wait until the request log stops growing; return its current max id."""
    deadline = time.time() + timeout
    last = max_request_id()
    stable_since = time.time()
    while time.time() < deadline:
        time.sleep(0.2)
        now = max_request_id()
        if now != last:
            last = now
            stable_since = time.time()
            continue
        if time.time() - stable_since >= quiet:
            break
    return last


def wait_proxy_rows(since: int, at_least: int, timeout: float = 15) -> list[tuple]:
    """The request-log write is off the request path, so the row can lag the
    answer the CLI already rendered (the write is asynchronous). Only rows
    after `since` count."""
    deadline = time.time() + timeout
    rows = []
    while time.time() < deadline:
        rows = proxy_rows(since)
        if len(rows) >= at_least:
            return rows
        time.sleep(0.3)
    return rows


def proxy_trace_rows(since: int) -> list[tuple]:
    """Request-log rows with the routing trace the fallback assertion reads;
    proxy_rows stays lean for the status checks."""
    return parse_rows(
        db_query(f"SELECT id, status, provider_id, route_trace FROM request_logs "
                 f"WHERE id > {int(since)} ORDER BY id"),
        2)


def has_model_fallback(trace: str, source: str, target: str) -> bool:
    """The stored route_trace records the linked-model switch source → target."""
    try:
        doc = json.loads(trace or "{}")
    except json.JSONDecodeError:
        return False
    return any(
        ev.get("type") == "model_fallback" and ev.get("from") == source and ev.get("to") == target
        for ev in doc.get("events") or [])


def wait_model_fallback(since: int, source: str, target: str,
                        timeout: float = 30) -> tuple | None:
    """The answered row carrying the model_fallback event, once it lands."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        for row in proxy_trace_rows(since):
            if row[1] == 200 and has_model_fallback(row[3], source, target):
                return row
        time.sleep(0.3)
    return None


# --- scenarios ----------------------------------------------------------------


def scenario_answer(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                    mockserver: str, port: int, since: int) -> None:
    marker = "ECHO-" + secrets.token_hex(4)
    prompt = f"Reply with exactly: {marker}."
    ms_reset(mockserver)
    mock_pinned(mockserver, cli, [(prompt, marker)], STREAMING[cli])
    mock_fallback(mockserver, "ok", FALLBACK_STREAMING[cli])
    run_dir = home / "clients" / cli / "answer"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    env, cwd = prepare(manifest, run_dir, base_url, key, MODEL)
    name = f"plain-{cli}-answer"
    tmux_spawn(name, cwd, env, [plain_command(manifest)], run_dir)
    try:
        onboard(name, cli)
        wait_pane(name, READY_MARKERS.get(cli, cli), 45, "startup")  # the TUI painted its chrome
        submit(name, cli, prompt)
        # The pane echoes the prompt AND the answer once; the answer marker
        # must appear on both, so two occurrences prove the model replied.
        wait_pane_count(name, marker, 2, 120, "answer")
    finally:
        collect_logs(run_dir)
        tmux("kill-session", "-t", name, check=False)
    rows = wait_proxy_rows(since, 1)
    bad = [r for r in rows if r[1] not in (200, 499)]
    if not rows:
        raise AssertionError("answer: the proxy logged no request row")
    if bad:
        raise AssertionError(f"answer: proxy rows not clean: {bad}")
    real = turn_requests(ms_requests(mockserver), prompt, cli)
    if len(real) != 1:
        raise AssertionError(f"answer: upstream turn requests = {len(real)}, want exactly 1")


def scenario_recall(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                    mockserver: str, port: int, since: int) -> None:
    t1 = "Please remember the number 4711."
    t2 = "Which number did I ask you to remember?"
    ms_reset(mockserver)
    mock_pinned(mockserver, cli, [(t1, "Noted."), (t2, "The number is 4711")], STREAMING[cli])
    mock_fallback(mockserver, "ok", FALLBACK_STREAMING[cli])

    run_dir = home / "clients" / cli / "recall"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    env, cwd = prepare(manifest, run_dir, base_url, key, MODEL)
    name = f"plain-{cli}-recall"
    tmux_spawn(name, cwd, env, [plain_command(manifest)], run_dir)
    try:
        onboard(name, cli)
        wait_pane(name, READY_MARKERS.get(cli, cli), 45, "startup")
        submit(name, cli, t1)
        wait_pane(name, "Noted.", 120, "recall turn 1")
        submit(name, cli, t2)
        # The turn-1 echo and the answer together prove the history came back;
        # the follow-up request carrying 4711 is asserted below from MockServer
        # regardless.
        wait_pane_count(name, "4711", 2, 120, "recall turn 2")
    finally:
        collect_logs(run_dir)
        tmux("kill-session", "-t", name, check=False)

    rows = wait_proxy_rows(since, 2)
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if len(rows) < 2:
        raise AssertionError(f"recall: the proxy logged {len(rows)} row(s), want 2")
    if bad:
        raise AssertionError(f"recall: proxy rows not clean: {bad}")
    reqs = ms_requests(mockserver)
    real1 = turn_requests(reqs, t1, cli)
    real2 = turn_requests(reqs, t2, cli)
    if len(real1) != 1 or len(real2) != 1:
        raise AssertionError(
            f"recall: upstream turn requests: turn1={len(real1)}, turn2={len(real2)}, want 1 each")
    if "4711" not in json.dumps(real2[0].get("body")):
        raise AssertionError("recall: the follow-up upstream request carries no history (4711 missing)")


# What the pinned Codex (0.166.0) reports when it cannot read a provider
# model list: codex-rs/codex-api/src/endpoint/models.rs formats
# "failed to decode models response: {error:?} at line/column (body bytes)",
# and codex-rs/models-manager/src/manager.rs logs the failed refresh that
# wraps it. A provider catalog that stays empty is fatal for the TUI
# (codex-rs/tui/src/app_server_session.rs: "No models are available. Set
# `model` explicitly or check your model catalog configuration.").
CATALOG_FAILURES = (
    "failed to decode models response",
    "failed to refresh available models",
    "No models are available",
)

# The entry fields every catalog entry must state (pinned schema:
# internal/e2e/testdata/schemas/codex_model_catalog.json). shell_type,
# support_verbosity, truncation_policy and experimental_supported_tools have
# no serde default in ModelInfo; model_messages.instructions_template is
# beside that what the client renders as its instructions — an empty template
# renders as empty instructions, so the proxy serves the client's own
# fallback text and the cell asserts a real turn carries instructions.
CATALOG_REQUIRED = {
    "shell_type": str,
    "support_verbosity": bool,
    "truncation_policy": dict,
    "experimental_supported_tools": list,
    "model_messages": dict,
}


def catalog_document(base_url: str, key: str) -> dict:
    """GET the Codex catalog the way its provider does, with the client key."""
    request = urllib.request.Request(
        base_url + "/v1/model_catalog",
        headers={"Authorization": "Bearer " + key})
    with urllib.request.urlopen(request, timeout=10) as response:
        if response.status != 200:
            raise AssertionError(f"model_catalog: catalog status {response.status}")
        return json.loads(response.read().decode())


def carries_instructions(body) -> bool:
    """The request to the upstream carries base instructions: a non-empty
    `instructions` field (Responses) or a system/developer message whose text
    is non-empty (Chat), in either wire shape."""
    if isinstance(body, (bytes, bytearray)):
        try:
            body = body.decode()
        except UnicodeDecodeError:
            return False
    try:
        doc = json.loads(body)
    except (TypeError, ValueError):
        return False
    if isinstance(doc.get("instructions"), str) and doc["instructions"].strip():
        return True
    for messages_key in ("messages", "input"):
        for item in doc.get(messages_key) or []:
            if not isinstance(item, dict) or item.get("role") not in ("system", "developer"):
                continue
            content = item.get("content")
            text = content if isinstance(content, str) else json.dumps(content or "")
            if text.strip():
                return True
    return False


def scenario_model_catalog(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                           mockserver: str, port: int, since: int) -> None:
    """Codex starts with the proxy's model list and must not report it
    unreadable, and one answered turn carries the instructions.

    The plain start carries the catalog config the installer writes
    (`model_catalog_url` plus `[features] api_key_model_discovery`). Codex
    lists models during TUI bootstrap, so the cell waits for its models
    manager to run, then asserts from the client's own log and pane that
    neither the decode failure nor the empty-catalog boot error appeared.
    The proxy's half is asserted against the endpoint itself: the catalog
    must be non-empty, name the cell's model, and state the fields the
    pinned catalog schema requires — otherwise the absence above is vacuous.
    The catalog's instructions template is what the client renders as its
    instructions, so one answered turn follows and the upstream request must
    carry non-empty instructions."""
    run_dir = home / "clients" / cli / "model_catalog"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    marker = "CATALOG-" + secrets.token_hex(4)
    prompt = f"Reply with exactly: {marker}."
    env, cwd = prepare(manifest, run_dir, base_url, key, MODEL, env_extra={
        # The client's default file filter drops the models-manager target,
        # so the failure would never reach the log this cell reads.
        "RUST_LOG": "codex_models_manager=info,codex_core=info,codex_tui=info",
    })
    config = run_dir / "config" / "codex" / "config.toml"
    config.write_text(
        f'log_dir = "{run_dir / "config" / "codex" / "logs"}"\n'
        + config.read_text()
        + f'model_catalog_url = "{base_url}/v1/model_catalog"\n\n'
          "[features]\napi_key_model_discovery = true\n")
    name = f"plain-{cli}-model_catalog"
    tmux_spawn(name, cwd, env, [plain_command(manifest)], run_dir)
    try:
        onboard(name, cli)
        wait_pane(name, READY_MARKERS.get(cli, cli), 45, "startup")
        # Positive control: the bootstrap really listed models. Without it
        # the absence assertions below would pass on a client that never ran
        # discovery at all. The models manager runs in the app-server daemon,
        # so its log is the daemon's stderr sink, not the TUI's own log.
        log_path = run_dir / "config" / "codex" / "app-server-daemon" / "daemon.stderr.log"
        wait_file(log_path, "models cache:", 45, "model catalog")
        time.sleep(2)  # a failed refresh logs asynchronously, after the cache probe
        ms_reset(mockserver)
        mock_pinned(mockserver, cli, [(prompt, marker)], STREAMING[cli])
        mock_fallback(mockserver, "ok", FALLBACK_STREAMING[cli])
        submit(name, cli, prompt)
        wait_pane_count(name, marker, 2, 120, "catalog turn answer")
    finally:
        finish_cell(name, run_dir)

    logs = "\n".join(path.read_text(encoding="utf-8", errors="replace")
                     for path in sorted((run_dir / "client-logs").glob("*.log")))
    evidence = pane_stream(run_dir) + "\n" + logs
    for message in CATALOG_FAILURES:
        if message in evidence:
            raise AssertionError(
                f"model_catalog: Codex reported {message!r}:\n{evidence[-2000:]}")

    catalog = catalog_document(base_url, key)
    models = catalog.get("models")
    if not isinstance(models, list) or not models:
        raise AssertionError(f"model_catalog: catalog models = {models!r}, want a non-empty list")
    slugs = [entry.get("slug") for entry in models]
    if MODEL not in slugs:
        raise AssertionError(f"model_catalog: catalog {slugs} does not carry {MODEL!r}")
    for entry in models:
        for field, kind in CATALOG_REQUIRED.items():
            if field not in entry:
                raise AssertionError(f"model_catalog: {entry.get('slug')} omits {field!r}")
            if not isinstance(entry[field], kind):
                raise AssertionError(
                    f"model_catalog: {entry.get('slug')} {field} = {entry[field]!r}, want {kind.__name__}")
        policy = entry["truncation_policy"]
        if "mode" not in policy or "limit" not in policy:
            raise AssertionError(
                f"model_catalog: {entry.get('slug')} truncation_policy = {policy!r}")
        template = entry.get("model_messages", {}).get("instructions_template")
        if not isinstance(template, str) or not template:
            raise AssertionError(
                f"model_catalog: {entry.get('slug')} instructions_template = {template!r}, "
                "want non-empty (the client renders an empty one as no instructions)")
    reqs = turn_requests(ms_requests(mockserver), prompt, cli)
    if len(reqs) != 1:
        raise AssertionError(f"model_catalog: upstream turn requests = {len(reqs)}, want exactly 1")
    if not carries_instructions(reqs[0].get("body")):
        raise AssertionError(
            "model_catalog: the client's upstream request carried no instructions "
            "(empty template renders as empty instructions, never a fallback)")


SCENARIOS = {"answer": scenario_answer, "recall": scenario_recall,
             "model_catalog": scenario_model_catalog}


# --- proxy-driven scenarios ---------------------------------------------------


def direct_chat_probe(base_url: str, key: str, model: str) -> int:
    """One raw client request through the proxy; returns the HTTP status."""
    body = json.dumps({
        "model": model,
        "messages": [{"role": "user", "content": "probe"}],
    }).encode()
    req = urllib.request.Request(
        base_url + "/v1/chat/completions", data=body, method="POST",
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + key})
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return resp.status
    except urllib.error.HTTPError as exc:
        return exc.code


def scenario_fault_429(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                       mockserver: str, port: int, since: int) -> None:
    """A one-shot 429 on the real turn: the CLI must either recover through a
    retry or surface an honest error — never fabricate an answer."""
    marker = "RETRY-" + secrets.token_hex(4)
    prompt = "Tell me the answer."
    streaming = STREAMING[cli]
    scenario_model = fresh_upstream(mockserver, "fault_429", cli)
    ms_reset(mockserver)
    matcher = pinned_matcher(cli, prompt, 0, [(prompt, marker)], streaming)
    _mock_expectation(mockserver, {"text": "never delivered", "streaming": streaming},
                      200, times=1, matcher=matcher, model=scenario_model,
                      chaos={"errorStatus": 429, "errorProbability": 1.0, "retryAfter": "1"})
    mock_pinned(mockserver, cli, [(prompt, marker)], streaming, model=scenario_model)
    wrong = "WRONG-" + secrets.token_hex(4)
    mock_fallback(mockserver, wrong, FALLBACK_STREAMING[cli], model=scenario_model)

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "fault_429",
                               model=scenario_model)
    try:
        before = tmux_pane(name)
        submit(name, cli, prompt)
        # The turn must reach the proxy before the drain check means
        # anything; then the CLI's own retry loop drains. The old 180 s pane
        # wait ran in full on every honest-error cell, which alone approaches
        # the shard budget.
        wait_proxy_rows(since, 1, timeout=90)
        wait_proxy_quiet(timeout=60, quiet=5)
        recovered = wait_pane_optional(name, marker, 30)
        pane = tmux_pane(name)
    finally:
        finish_cell(name, run_dir)

    rows = wait_proxy_rows(since, 1, timeout=90)
    if not any(r[1] == 200 for r in rows):
        rows = wait_proxy_rows(since, 2, timeout=90)
    has_success = any(r[1] == 200 for r in rows)
    # A non-streaming client's proxy retries its 429 internally, so the row
    # carries the last attempt's status (here a 404), never a 429.
    has_error = any(r[1] not in (200, 499) or r[2] for r in rows)
    if recovered and not has_success:
        raise AssertionError(f"fault_429: the CLI rendered an answer with no successful row: {rows}")
    if not recovered and wrong in pane:
        raise AssertionError("fault_429: the CLI rendered the catch-all answer instead of the 429 error")
    if not recovered and not surfaced_error(before, pane):
        raise AssertionError("fault_429: no recovery and no visible error evidence in the pane")
    if not recovered and not has_error:
        raise AssertionError(f"fault_429: no recovery and no error row: {rows}")
    if not turn_requests(ms_requests(mockserver), prompt, cli):
        raise AssertionError("fault_429: the upstream saw no turn request")


# MockServer 9.2.0's fixed message for an injected errorStatus chaos body
# (the OpenAI shape carries it in error.message); a 200 row from a stream
# that opened before the model call persists it verbatim in error_redacted.
FAULT_529_ERROR = "injected chaos error"


def fault_529_logged(rows: list[tuple]) -> bool:
    """A failed 529 turn: the bare status for a request without emulated defs,
    or the 200 row whose terminal stream error names the injected chaos error.
    A 200 row with any other error text is another fault, not this one."""
    return any(status == 529 or (status == 200 and FAULT_529_ERROR in (error or ""))
               for _, status, error in rows)


def scenario_fault_529(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                       mockserver: str, port: int, since: int) -> None:
    """A 529 is a server error: the proxy retries the same provider within its
    retry budget, never fabricates an answer, and the injected error reaches
    the client."""
    marker = "OVERLOAD-" + secrets.token_hex(4)
    prompt = "Tell me the answer."
    streaming = STREAMING[cli]
    scenario_model = fresh_upstream(mockserver, "fault_529", cli)
    ms_reset(mockserver)
    # The chaos applies to every attempt: the same-provider retries see the
    # injected 529 too, so the request cannot succeed and no fabricated answer
    # is possible. The model matcher keeps a straggling client of the
    # previous cell from hitting this cell's model.
    _mock_expectation(mockserver, {"text": marker, "streaming": streaming},
                      200, model=scenario_model,
                      matcher={"model": scenario_model},
                      chaos={"errorStatus": 529, "errorProbability": 1.0, "retryAfter": "1"})

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "fault_529",
                               model=scenario_model)
    try:
        submit(name, cli, prompt)
        rows = wait_proxy_rows(since, 1, timeout=90)
        time.sleep(2)
        pane = tmux_pane(name)
    finally:
        finish_cell(name, run_dir)

    if marker in pane:
        raise AssertionError("fault_529: the CLI rendered a fabricated answer")
    # A request with emulated defs opens its stream before the model call, so
    # the 529 arrives as a terminal error event inside a 200 row; the bare
    # status remains for requests without emulated defs. The 200 shape only
    # counts when its error text names the injected fault: the terminal event
    # carries the last 529's text, and an answered turn carries none.
    if not fault_529_logged(rows):
        raise AssertionError(f"fault_529: no failed request-log row: {rows}")
    real = turn_requests(ms_requests(mockserver), prompt, cli)
    if not real:
        raise AssertionError("fault_529: the upstream saw no turn request")


def scenario_fault_quota(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                         mockserver: str, port: int, since: int) -> None:
    """An insufficient_quota rejection cools the account: the CLI's first call
    surfaces 402, and a direct probe of the same model is refused by the
    cooldown (503 on OpenAI surfaces, 529 on Anthropic) without reaching the
    upstream again."""
    p1 = "Hello there."
    scenario_model = fresh_upstream(mockserver, "fault_quota", cli)
    ms_reset(mockserver)
    # No matcher: whichever request the CLI makes first gets the 402; the
    # direct probe then proves the account cooldown, independent of whether
    # the TUI survives the error.
    mock_http_response(mockserver, UPSTREAM_PATH, 402,
                       '{"error":{"message":"quota exhausted","type":"insufficient_quota","code":"insufficient_quota"}}',
                       200, times=1, matcher={"model": scenario_model},
                       headers=[{"name": "Retry-After", "values": ["30"]}])

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "fault_quota",
                               model=scenario_model)
    try:
        submit(name, cli, p1)
        rows = wait_proxy_rows(since, 1, timeout=90)
        # Same stream-first shape as fault_529: the 402 rides a 200 row's
        # terminal error event for a request with emulated defs.
        if not any(r[1] == 402 or (r[1] == 200 and "quota" in (r[2] or "").lower())
                   for r in rows):
            raise AssertionError(f"fault_quota: no quota request-log row: {rows}")
        # Probe inside the 30 s cooldown; a CLI that keeps retrying can push a
        # later probe past the window and get a plain upstream 404 instead.
        probe = direct_chat_probe(base_url, key, scenario_model)
        if probe not in (503, 529):
            raise AssertionError(f"fault_quota: cooldown probe = {probe}, want 503/529")
    finally:
        finish_cell(name, run_dir)

    rows = wait_proxy_rows(since, 2, timeout=30)
    if not any(r[1] in (503, 529) for r in rows):
        raise AssertionError(f"fault_quota: no cooldown request-log row: {rows}")


def scenario_model_fallback(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                            mockserver: str, port: int, since: int) -> None:
    """The routed provider 429s every same-provider attempt; the model linked
    to it on a second provider answers. The client renders that answer and
    the proxy's route_trace records the model_fallback switch."""
    marker = "FALLBACK-" + secrets.token_hex(4)
    prompt = "Tell me the answer."
    source_model, target_model, target_account = fresh_fallback_pair(mockserver, cli)
    ms_reset(mockserver)
    # The chaos answers every attempt carrying the source model, so the
    # same-provider retry budget cannot slip past it; the target row answers
    # whichever wire mode the CLI uses (its non-streaming matcher ranks below
    # the streaming one, which is the only way to keep a stream from being
    # answered with a JSON body).
    _mock_expectation(mockserver, {"text": "never delivered", "streaming": STREAMING[cli]},
                      200, matcher={"model": source_model}, model=source_model,
                      chaos={"errorStatus": 429, "errorProbability": 1.0, "retryAfter": "1"})
    _mock_expectation(mockserver, {"text": marker, "streaming": True}, 190,
                      matcher={"model": target_model, "stream": True}, model=target_model)
    _mock_expectation(mockserver, {"text": marker, "streaming": False}, 189,
                      matcher={"model": target_model}, model=target_model)

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "model_fallback",
                               model=source_model)
    try:
        submit(name, cli, prompt)
        wait_pane(name, marker, 120, "fallback answer")
        wait_proxy_rows(since, 1, timeout=90)
    finally:
        finish_cell(name, run_dir)

    reqs = ms_requests(mockserver)

    def model_of(r: dict) -> str:
        return ((r.get("body") or {}).get("json") or {}).get("model", "")

    if not any(model_of(r) == source_model for r in reqs):
        raise AssertionError("model_fallback: the routed provider saw no request")
    answered = [r for r in reqs
                if model_of(r) == target_model and prompt in json.dumps(r.get("body"))]
    if not answered:
        raise AssertionError("model_fallback: the linked model saw no request carrying the prompt")
    row = wait_model_fallback(since, source_model, target_model)
    if row is None:
        raise AssertionError(
            f"model_fallback: no answered row carried the switch: {proxy_trace_rows(since)}")
    if row[2] != target_account:
        raise AssertionError(
            f"model_fallback: answering row provider = {row[2]!r}, want {target_account!r}")


def scenario_fault_truncated(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                             mockserver: str, port: int, since: int) -> None:
    """A mid-stream truncation must surface as an error, never a complete
    answer; the tail marker must never render."""
    marker = "TRUNC-TAIL-" + secrets.token_hex(4)
    prompt = "Give me a long answer."
    text = ("partial-start " * 20) + marker
    scenario_model = fresh_upstream(mockserver, "fault_truncated", cli)
    ms_reset(mockserver)
    matcher = pinned_matcher(cli, prompt, 0, [(prompt, marker)], True)
    _mock_expectation(mockserver, {"text": text, "streaming": True}, 150, times=1,
                      matcher=matcher, model=scenario_model,
                      chaos={"truncateMode": "MID_STREAM", "truncateAtFraction": 0.5,
                             "malformedSse": False})

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "fault_truncated",
                               model=scenario_model)
    try:
        before = tmux_pane(name)
        submit(name, cli, prompt)
        # The turn must reach the proxy, then the CLI's own retry loop drains:
        # a still-retrying TUI would be sampled mid-spinner.
        wait_proxy_rows(since, 1, timeout=90)
        wait_proxy_quiet(timeout=60, quiet=5)
        time.sleep(2)
        pane = tmux_pane(name)
    finally:
        finish_cell(name, run_dir)

    rows = proxy_rows(since)
    if marker in pane:
        raise AssertionError("fault_truncated: the CLI rendered the truncated tail as a complete answer")
    if not any(r[1] not in (200, 499) or r[2] for r in rows):
        raise AssertionError(f"fault_truncated: no error request-log row: {rows}")
    real = turn_requests(ms_requests(mockserver), prompt, cli)
    if not real:
        raise AssertionError("fault_truncated: the upstream saw no turn request")
    surfaced = surfaced_error(before, pane)
    if not surfaced:
        raise AssertionError("fault_truncated: the pane shows no new error evidence after the fault")


def scenario_fault_malformed_sse(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                                 mockserver: str, port: int, since: int) -> None:
    """A malformed SSE frame mid-stream must terminate the answer with an
    error; the raw body also proves the proxy reads every frame, not only the
    final sentinel."""
    prompt = "Give me a long answer."
    scenario_model = fresh_upstream(mockserver, "fault_malformed_sse", cli)
    body = (
        'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,'
        '"model":"' + scenario_model + '","choices":[{"index":0,"delta":{"content":"partial-"},'
        '"finish_reason":null}]}\n\n'
        "data: {not json\n\n"
    )
    ms_reset(mockserver)
    # No answer text is pinned: the body below is the fixture, and the
    # matcher's second tuple element is unused at rank 0.
    matcher = pinned_matcher(cli, prompt, 0, [(prompt, "")], True)
    mock_http_response(mockserver, UPSTREAM_PATH, 200, body, 150, times=1, matcher=matcher,
                       headers=[{"name": "Content-Type", "values": ["text/event-stream"]}])

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "fault_malformed_sse",
                               model=scenario_model)
    try:
        before = tmux_pane(name)
        submit(name, cli, prompt)
        # The turn must reach the proxy, then the CLI's own retry loop drains:
        # a still-retrying TUI would be sampled mid-spinner.
        wait_proxy_rows(since, 1, timeout=90)
        wait_proxy_quiet(timeout=60, quiet=5)
        time.sleep(2)
        pane = tmux_pane(name)
    finally:
        finish_cell(name, run_dir)

    rows = proxy_rows(since)
    if not any(r[1] not in (200, 499) or r[2] for r in rows):
        raise AssertionError(f"fault_malformed_sse: no error request-log row: {rows}")
    real = turn_requests(ms_requests(mockserver), prompt, cli)
    if not real:
        raise AssertionError("fault_malformed_sse: the upstream saw no turn request")
    surfaced = surfaced_error(before, pane)
    if not surfaced:
        raise AssertionError("fault_malformed_sse: the pane shows no new error evidence after the fault")


def scenario_web_turn2(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                       mockserver: str, port: int, since: int) -> None:
    """A web search on turn 2: the model row injects the web tools, the proxy
    serves the model's web_search through the Firecrawl emulator (MockServer),
    re-dispatches with the result, and the CLI renders the cited answer."""
    marker = "WEB-" + secrets.token_hex(4)
    t1 = "Hello there."
    t2 = "Search the web for the weather in Cologne tomorrow."
    final = f"{marker} see https://example.test/cologne"
    streaming = STREAMING[cli]
    ms_reset(mockserver)
    mock_pinned_dual(mockserver, cli, [(t1, "Hello.")], WEB_MODEL)
    tool_call = {
        "stopReason": "tool_calls",
        "toolCalls": [{
            "id": "call_web_1",
            "name": "web_search",
            "arguments": '{"query":"weather in Cologne"}',
        }],
    }
    turns = [(t1, "Hello."), (t2, "")]
    mock_mode_pinned(mockserver, tool_call, (210, 209), cli, t2, 1, turns, WEB_MODEL)
    mock_http_response(mockserver, "/v2/search", 200,
                       '{"success":true,"data":{"web":[{"title":"Cologne forecast",'
                       '"url":"https://example.test/cologne","description":"12C sunny tomorrow"}]}}',
                       100)
    # The re-dispatch is the request whose history carries the tool result.
    # The proxy's OpenAI-chat rewrite emits a role:"tool" message with the
    # original call id; the user-role pin stays for routes that fold the
    # result into user content instead (see the translation matrix).
    tool_result = json.dumps({
        "tool_use_id": "call_web_1",
        "content": [{
            "url": "https://example.test/cologne",
            "title": "Cologne forecast",
            "content": "12C sunny tomorrow",
        }],
    }, separators=(",", ":"))
    for priority, role, stream in ((220, "user", True), (219, "user", False),
                                   (218, "tool", True), (217, "tool", False)):
        matcher = {"messages": [{"role": role, "content": tool_result}]}
        if stream:
            matcher["stream"] = True
        _mock_expectation(mockserver, {"text": final, "streaming": stream},
                          priority, matcher=matcher, model=WEB_MODEL)
    _mock_expectation(mockserver, {"text": "ok", "streaming": True}, 12, model=WEB_MODEL,
                      matcher={"stream": True})
    _mock_expectation(mockserver, {"text": "ok", "streaming": False}, 11, model=WEB_MODEL)

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "web_turn2", model=WEB_MODEL)
    try:
        submit(name, cli, t1)
        wait_pane(name, "Hello.", 120, "web turn 1")
        submit(name, cli, t2)
        wait_pane(name, marker, 180, "web turn 2")
    finally:
        finish_cell(name, run_dir)

    reqs = ms_requests(mockserver)
    real1 = turn_requests(reqs, t1, cli)
    real2 = turn_requests(reqs, t2, cli)
    if not real1 or not real2:
        raise AssertionError(
            f"web_turn2: upstream turn requests: turn1={len(real1)}, turn2={len(real2)}, want at least 1 each")
    if not any(r.get("path") == "/v2/search" for r in reqs):
        raise AssertionError("web_turn2: the emulated search backend received no request")
    redispatch = [r for r in reqs if r.get("path") == UPSTREAM_PATH
                  and "example.test/cologne" in json.dumps(r.get("body"))]
    if not redispatch:
        raise AssertionError("web_turn2: no re-dispatched chat request carries the search result")
    rows = wait_proxy_rows(since, 1)
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if not rows:
        raise AssertionError("web_turn2: the proxy logged no request row")
    if bad:
        raise AssertionError(f"web_turn2: proxy rows not clean: {bad}")


def scenario_web_own_tools(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                           mockserver: str, port: int, since: int) -> None:
    """OpenCode declares its own `websearch` function tool: the proxy must not
    add the web_search family beside it (the name already declares the
    family) and must leave the client's definition untouched. The fetch
    family follows the same rule — OpenCode's own `webfetch` declares it, so
    no web_fetch is added either; the injected-family case is web_turn2.

    opencode 1.19.5 registers the tool only when an experimental search
    provider is enabled, so the cell turns on the Exa flag; the pinned
    upstream answers text, the tool is declared but never called."""
    if cli != "opencode":
        raise AssertionError("web_own_tools is opencode only (the client's own websearch tool)")
    marker = "OWNTOOLS-" + secrets.token_hex(4)
    prompt = "Search the web for the weather in Cologne tomorrow."
    ms_reset(mockserver)
    mock_pinned_dual(mockserver, cli, [(prompt, marker)], WEB_MODEL)
    mock_fallback(mockserver, "ok", FALLBACK_STREAMING[cli], model=WEB_MODEL)
    name, run_dir = start_cell(cli, manifest, home, base_url, key, "web_own_tools",
                               model=WEB_MODEL, env_extra={"OPENCODE_ENABLE_EXA": "1"})
    try:
        submit(name, cli, prompt)
        wait_pane(name, marker, 180, "own-tools answer")
    finally:
        finish_cell(name, run_dir)

    reqs = ms_requests(mockserver)
    real = turn_requests(reqs, prompt, cli)
    # The tool-less utility call quotes the prompt too (and therefore matches
    # the turn selector), but it declares no client tools; the model turn is
    # the request that carries OpenCode's own tool set.
    own = [r for r in real if "websearch" in _declared_tool_names(r)]
    if not own:
        raise AssertionError(
            "web_own_tools: no model turn declared the client's websearch tool: "
            f"{[_declared_tool_names(r) for r in real]}")
    names = _declared_tool_names(own[0])
    if "web_search" in names:
        raise AssertionError(
            f"web_own_tools: the proxy added the search family beside the client's websearch: {names}")
    declared_fetch = "webfetch" in names
    if ("web_fetch" in names) == declared_fetch:
        raise AssertionError(
            "web_own_tools: web_fetch must be added only when the client declares no fetch tool "
            f"(webfetch declared={declared_fetch}, tools={names})")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("web_own_tools: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if bad:
        raise AssertionError(f"web_own_tools: proxy rows not clean: {bad}")


def scenario_web_original_name(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                               mockserver: str, port: int, since: int) -> None:
    """The model calls the CLAIMED web tool under its ORIGINAL client name
    (tool_use "WebFetch" after the proxy renamed the definition to web_fetch):
    the proxy must claim that call too — serve the fetch through the web-tool
    account, re-dispatch with the page, and never hand a "WebFetch" tool_use
    back to a client that would then fetch on its own."""
    if cli == "opencode":
        # OpenCode declares its own `webfetch` tool and runs the page fetch
        # itself, so the name rule keeps the proxy from adding web_fetch
        # beside it and a `web_fetch` tool_use is foreign to the client. The
        # claim path this cell exercises is Claude Code's (and codex's
        # injected family); the manifest cell is skipped.
        return
    marker = "ORIG-" + secrets.token_hex(4)
    page_text = f"FENCE{marker} readme content"
    t1 = "Hello there."
    t2 = "Use your web fetch tool to read https://example.test/readme for me."
    final = f"{marker} fetched"
    streaming = STREAMING[cli]
    ms_reset(mockserver)
    mock_pinned_dual(mockserver, cli, [(t1, "Hello.")], WEB_MODEL)
    # Claude Code 2.1.3xx loads its web tools in steps (the 2.1.337 recording
    # is the reference): request 1 carries no WebFetch/WebSearch, the model
    # first calls ToolSearch (deferred loading), Claude Code re-declares the
    # tools, and only the request after that can call WebFetch under its
    # ORIGINAL name. The ToolSearch pin outprioritizes the fetch pin, so the
    # first turn-2 request drives the load and the follow-up request the
    # original-name call. Codex sends no web tool at all — the injected
    # family (web_fetch) is what the call is named there.
    turns = [(t1, "Hello."), (t2, "")]
    if cli == "claude-code":
        toolsearch = {
            "stopReason": "tool_calls",
            "toolCalls": [{
                "id": "call_ts_1",
                "name": "ToolSearch",
                "arguments": '{"query":"select:WebFetch,WebSearch","max_results":5}',
            }],
        }
        mock_mode_pinned(mockserver, toolsearch, (214, 213), cli, t2, 1, turns, WEB_MODEL)
        call_name = "WebFetch"
    else:
        call_name = "web_fetch"
    tool_call = {
        "stopReason": "tool_calls",
        "toolCalls": [{
            "id": "call_fetch_1",
            "name": call_name,
            "arguments": '{"url":"https://example.test/readme"}',
        }],
    }
    mock_mode_pinned(mockserver, tool_call, (210, 209), cli, t2, 1, turns, WEB_MODEL)
    mock_http_response(mockserver, "/v2/scrape", 200,
                       json.dumps({"success": True, "data": {"markdown": page_text}},
                                  separators=(",", ":")),
                       100)
    # The re-dispatch carries the fetched page. Same double pin as web_turn2:
    # the OpenAI-chat rewrite emits a role:"tool" message, other routes fold
    # the result into user content.
    fetched = tool_result_json("call_fetch_1", page_text)
    for priority, role, stream in ((220, "user", True), (219, "user", False),
                                   (218, "tool", True), (217, "tool", False)):
        matcher = {"messages": [{"role": role, "content": fetched}]}
        if stream:
            matcher["stream"] = True
        _mock_expectation(mockserver, {"text": final, "streaming": stream},
                          priority, matcher=matcher, model=WEB_MODEL)
    _mock_expectation(mockserver, {"text": "ok", "streaming": True}, 12, model=WEB_MODEL,
                      matcher={"stream": True})
    _mock_expectation(mockserver, {"text": "ok", "streaming": False}, 11, model=WEB_MODEL)

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "web_original_name", model=WEB_MODEL)
    try:
        submit(name, cli, t1)
        wait_pane(name, "Hello.", 120, "original-name turn 1")
        submit(name, cli, t2)
        wait_pane(name, marker, 180, "original-name turn 2")
    finally:
        finish_cell(name, run_dir)

    reqs = ms_requests(mockserver)
    if not any(r.get("path") == "/v2/scrape" for r in reqs):
        raise AssertionError("web_original_name: the proxy never served the fetch "
                             "(the WebFetch-named call was not claimed by the emulation)")
    redispatch = [r for r in reqs if r.get("path") == UPSTREAM_PATH
                  and marker[5:] + " readme" in json.dumps(r.get("body"))]
    if not redispatch:
        raise AssertionError("web_original_name: no re-dispatched request carries the fetched page")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("web_original_name: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if bad:
        raise AssertionError(f"web_original_name: proxy rows not clean: {bad}")


def tool_result_json(tool_use_id: str, text: str) -> str:
    """The exact model-facing fetch result payload the proxy re-dispatches
    (resultPayloadForModel's web_fetch shape, compact, key order = struct)."""
    return json.dumps({"tool_use_id": tool_use_id, "content": {
        "url": "https://example.test/readme", "source": "text",
        "media_type": "text/plain", "data": text,
    }}, separators=(",", ":"))


def scenario_web_followup(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                          mockserver: str, port: int, since: int) -> None:
    """Round 1 answers through a web search the proxy serves; round 2 asks for
    the source. The client sends the proxy-rendered server_tool_use +
    web_search_tool_result blocks back in its history, and the second round's
    chat-wire request must carry the result's address and title."""
    if cli != "claude-code":
        raise AssertionError(
            "web_followup is claude-code only (the Messages server-tool history replay)")
    first_marker = "FOLLOWUP-" + secrets.token_hex(4)
    second_marker = "SOURCE-" + secrets.token_hex(4)
    q1 = "Search the web for the weather in Cologne tomorrow."
    q2 = "Which source did you use? Name its address and title."
    final1 = f"{first_marker} 12C sunny, see https://example.test/cologne"
    final2 = f"{second_marker} noted the source."
    streaming = STREAMING[cli]
    ms_reset(mockserver)

    tool_call = {
        "stopReason": "tool_calls",
        "toolCalls": [{
            "id": "call_follow_1",
            "name": "web_search",
            "arguments": '{"query":"weather in Cologne"}',
        }],
    }
    turns = [(q1, final1), (q2, final2)]
    mock_mode_pinned(mockserver, tool_call, (210, 209), cli, q1, 0, turns, WEB_MODEL)
    mock_http_response(mockserver, "/v2/search", 200,
                       '{"success":true,"data":{"web":[{"title":"Cologne forecast",'
                       '"url":"https://example.test/cologne","description":"12C sunny tomorrow"}]}}',
                       100)
    # Round 1's re-dispatch carries the tool result. One shot each, so the
    # remaining role/mode pins cannot answer round 2.
    tool_result = json.dumps({
        "tool_use_id": "call_follow_1",
        "content": [{
            "url": "https://example.test/cologne",
            "title": "Cologne forecast",
            "content": "12C sunny tomorrow",
        }],
    }, separators=(",", ":"))
    for priority, role, stream in ((220, "user", True), (219, "user", False),
                                   (218, "tool", True), (217, "tool", False)):
        matcher = {"messages": [{"role": role, "content": tool_result}]}
        if stream:
            matcher["stream"] = True
        _mock_expectation(mockserver, {"text": final1, "streaming": stream},
                          priority, times=1, matcher=matcher, model=WEB_MODEL)
    # Round 2's history carries the same tool result, so its pin outranks the
    # re-dispatch pins; the follow-up is the request this cell reads back.
    mock_mode_pinned(mockserver, {"text": final2}, (230, 229), cli, q2, 1, turns, WEB_MODEL)
    _mock_expectation(mockserver, {"text": "ok", "streaming": True}, 12, model=WEB_MODEL,
                      matcher={"stream": True})
    _mock_expectation(mockserver, {"text": "ok", "streaming": False}, 11, model=WEB_MODEL)

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "web_followup", model=WEB_MODEL)
    try:
        submit(name, cli, q1)
        wait_pane(name, first_marker, 180, "web-followup round 1")
        submit(name, cli, q2)
        wait_pane(name, second_marker, 180, "web-followup round 2")
    finally:
        finish_cell(name, run_dir)

    reqs = ms_requests(mockserver)
    real1 = turn_requests(reqs, q1, cli)
    real2 = turn_requests(reqs, q2, cli)
    if not real1 or not real2:
        raise AssertionError(
            f"web_followup: upstream turn requests: turn1={len(real1)}, turn2={len(real2)}, "
            "want at least 1 each")
    if not any(r.get("path") == "/v2/search" for r in reqs):
        raise AssertionError("web_followup: the emulated search backend received no request")
    payload = (real2[0].get("body") or {}).get("json") or {}
    replayed = [m for m in payload.get("messages") or []
                if m.get("role") == "tool" and "example.test/cologne" in str(m.get("content"))]
    if not replayed:
        raise AssertionError(
            "web_followup: the second round's upstream request carries no replayed tool result")
    content = str(replayed[0].get("content"))
    if "Cologne forecast" not in content:
        raise AssertionError(
            "web_followup: the replayed tool result carries the address but not the title")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("web_followup: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if bad:
        raise AssertionError(f"web_followup: proxy rows not clean: {bad}")


def scenario_installer(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                       mockserver: str, port: int, since: int) -> None:
    """Each CLI starts with the configuration files only the installer writes.
    The installer runs against the live proxy into a fresh HOME; the CLI then
    runs headless with an environment that carries NO proxy settings — the
    written files (and, for Codex, its documented env_key) must be enough to
    reach the simulated upstream and answer the marker prompt."""
    installer_name = {"claude-code": "claude"}.get(cli, cli)
    marker = "INSTALL-" + secrets.token_hex(4)
    prompt = f"Reply with exactly: {marker}."
    ms_reset(mockserver)
    mock_pinned_dual(mockserver, cli, [(prompt, marker)], MODEL)
    # The installer's own verify probe (a one-token completion) rides the
    # fallback; the marker answers stay pinned.
    mock_fallback(mockserver, "ok", True)
    mock_fallback(mockserver, "ok", False)
    raw = mock_pinned_dual  # noqa: F841 (documentation anchor)

    spec = _headless_manifest(manifest)
    args = spec["args"]
    if cli == "opencode":
        # OpenCode resolves -m strictly against the provider's model catalog
        # in the config it runs from (observed 1.19.5), and the installer
        # writes the REAL model ids the proxy serves. Point -m at one of
        # those instead of the adapter's synthetic id.
        args = ["proxyllm/" + MODEL if a == "proxyllm/proxy-chat" else a
                for a in args]
    run_dir = home / "clients" / cli / "installer"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    home2 = run_dir / "home"
    home2.mkdir(parents=True)
    env2 = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": str(home2),
        "TERM": "xterm-256color",
        "LANG": "en_US.UTF-8",
        "NO_PROXY": "127.0.0.1,localhost",
        "no_proxy": "127.0.0.1,localhost",
    }
    inst = subprocess.run(
        ["bash", str(REPO / "scripts" / "install.sh"), "--yes"],
        env={**env2, "PROXYLLM_URL": base_url, "PROXYLLM_API_KEY": key,
             "PROXYLLM_CLIS": installer_name},
        capture_output=True, text=True, timeout=180, cwd=str(REPO))
    if inst.returncode != 0:
        raise AssertionError(f"installer: exit {inst.returncode}: "
                             f"{inst.stdout[-400:]}{inst.stderr[-400:]}")
    if key in inst.stdout + inst.stderr:
        raise AssertionError("installer: the client key reached the output")
    files = {
        "claude-code": home2 / ".claude" / "settings.json",
        "codex": home2 / ".codex" / "config.toml",
        "opencode": home2 / ".config" / "opencode" / "opencode.json",
    }
    target = files[cli]
    if not target.exists():
        raise AssertionError(f"installer: {target} was not written")
    perm = oct(target.stat().st_mode & 0o777)
    if cli in ("claude-code", "opencode") and perm != "0o600":
        raise AssertionError(f"installer: {target} permissions {perm}, want 0600 "
                             "(the file carries the client key)")

    # The CLI runs from the written files only: no proxy variable in the env.
    run_env = dict(env2)
    run_env["PROXYLLM_API_KEY"] = key  # Codex's env_key is its credential
    run_env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
    run_env["DISABLE_AUTOUPDATER"] = "1"
    out = _headless_run(manifest, run_dir, run_env, run_dir, args, prompt,
                        run_dir / "headless.log")
    if marker not in out:
        raise AssertionError(f"installer: the CLI did not answer via the written "
                             f"files: {out[-400:]}")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("installer: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499)]
    if bad:
        raise AssertionError(f"installer: proxy rows not clean: {bad}")


# The CLI's own tool that reads the seeded work/notes.txt. The file's marker
# must ride the tool result back into the re-dispatched conversation. Names and
# argument shapes verified against the pinned builds (codex 0.166.0 declares
# exec_command with a `cmd` string; claude-code 2.1.316 declares Bash with
# `command`; opencode 1.19.5 declares bash with `command`).
TOOL_LOOP_SEEDS = {
    "claude-code": {
        "name": "Bash",
        "arguments": json.dumps({"command": "cat notes.txt"}),
    },
    "codex": {
        "name": "exec_command",
        "arguments": json.dumps({"cmd": "cat notes.txt"}),
    },
    "opencode": {
        "name": "bash",
        "arguments": json.dumps({"command": "cat notes.txt"}),
    },
}


TURN_WORDS = ["ALPHA", "BRAVO", "CHARLIE", "DELTA", "ECHO",
              "FOXTROT", "GOLF", "HOTEL", "INDIA"]


def scenario_multi_turn(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                        mockserver: str, port: int, since: int) -> None:
    """Nine remembered words plus a final recall: the last upstream request
    must carry the whole history, not just the final prompt."""
    tail = "DONE-" + secrets.token_hex(4)
    prompts = [f"Remember this word: {word}." for word in TURN_WORDS]
    answers = [f"Noted {word}." for word in TURN_WORDS]
    final_prompt = "List every word I asked you to remember."
    final_answer = " ".join(TURN_WORDS) + " " + tail
    ms_reset(mockserver)
    turns = list(zip(prompts, answers)) + [(final_prompt, final_answer)]
    mock_pinned(mockserver, cli, turns, STREAMING[cli])
    mock_fallback(mockserver, "ok", FALLBACK_STREAMING[cli])

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "multi_turn", model=MODEL)
    try:
        for prompt, answer in zip(prompts, answers):
            submit(name, cli, prompt)
            wait_pane(name, answer, 120, "multi_turn note")
        submit(name, cli, final_prompt)
        wait_pane(name, tail, 180, "multi_turn final")
    finally:
        finish_cell(name, run_dir)

    finals = turn_requests(ms_requests(mockserver), final_prompt, cli)
    if not finals:
        raise AssertionError("multi_turn: no upstream request carries the final prompt")
    body = json.dumps(finals[-1].get("body"))
    missing = [word for word in TURN_WORDS if word not in body]
    if missing:
        raise AssertionError(f"multi_turn: the final upstream request is missing history: {missing}")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("multi_turn: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if bad:
        raise AssertionError(f"multi_turn: proxy rows not clean: {bad}")


def scenario_large_output(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                          mockserver: str, port: int, since: int) -> None:
    """A large, unicode-heavy answer ends with a marker; the CLI must render
    the tail and the unicode line, not truncate silently. Virtualized
    renderers paint only the window they show, so the 20 000-char prefix
    cannot be counted from the pane stream: the tail proves the proxy relayed
    the end, the unicode line proves nothing in between was mangled."""
    tail = "TAIL-" + secrets.token_hex(4)
    text = ("L" * 20000) + "\nUnicode: 日本語 émoji 🚀 combining é\n" + tail
    prompt = "Give me the large text."
    ms_reset(mockserver)
    _mock_expectation(mockserver, {"text": text, "streaming": STREAMING[cli]}, 150,
                      matcher=pinned_matcher(cli, prompt, 0, [(prompt, tail)], STREAMING[cli]),
                      model=MODEL)
    mock_fallback(mockserver, "ok", FALLBACK_STREAMING[cli])

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "large_output", model=MODEL)
    try:
        submit(name, cli, prompt)
        wait_pane(name, tail, 180, "large output tail")
        stream = pane_stream(run_dir)
    finally:
        finish_cell(name, run_dir)

    missing = [s for s in ("日本語", "émoji", "🚀", "é") if s not in stream]
    if missing:
        raise AssertionError(f"large_output: the pane stream is missing {missing}")
    if not turn_requests(ms_requests(mockserver), prompt, cli):
        raise AssertionError("large_output: the upstream saw no turn request")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("large_output: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if bad:
        raise AssertionError(f"large_output: proxy rows not clean: {bad}")


def _headless_manifest(manifest: Path) -> dict:
    return json.loads(manifest.read_text(encoding="utf-8"))


def _headless_run(manifest: Path, run_dir: Path, env: dict, cwd: Path,
                  args: list[str], prompt: str, log: Path) -> str:
    """One non-interactive CLI invocation; the prompt is substituted into the
    adapter's documented headless arguments."""
    spec = _headless_manifest(manifest)
    cmd = [spec["command"]] + [a.replace("{{PROMPT}}", prompt) for a in args]
    try:
        proc = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True,
                              text=True, timeout=180)
    except subprocess.TimeoutExpired:
        raise AssertionError(f"headless: {spec['name']} timed out")
    with log.open("a", encoding="utf-8") as fh:
        fh.write("$ " + " ".join(cmd) + "\n" + proc.stdout + proc.stderr + "\n")
    if proc.returncode != 0:
        raise AssertionError(
            f"headless: {spec['name']} exited {proc.returncode}: "
            f"{proc.stderr.strip()[:300]}")
    return proc.stdout + proc.stderr


def scenario_answer_headless(cli: str, manifest: Path, home: Path, base_url: str,
                             key: str, mockserver: str, port: int, since: int) -> None:
    marker = "HEADLESS-" + secrets.token_hex(4)
    prompt = f"Reply with exactly: {marker}."
    ms_reset(mockserver)
    # Headless invocations may choose either wire mode; install both, plus a
    # catch-all for utility calls (OpenCode's title generation), the same
    # fallback the plain scenarios install.
    mock_pinned_dual(mockserver, cli, [(prompt, marker)], MODEL)
    mock_fallback(mockserver, "ok", True)
    mock_fallback(mockserver, "ok", False)
    run_dir = home / "clients" / cli / "answer_headless"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    env, cwd = prepare(manifest, run_dir, base_url, key, MODEL)
    spec = _headless_manifest(manifest)
    out = _headless_run(manifest, run_dir, env, cwd, spec["args"], prompt,
                        run_dir / "headless.log")
    if marker not in out:
        raise AssertionError("answer_headless: the answer marker is missing from the CLI output")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("answer_headless: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499)]
    if bad:
        raise AssertionError(f"answer_headless: proxy rows not clean: {bad}")
    # The marker in the CLI output already proves the answer came from the
    # simulated upstream. Headless clients may wrap the prompt (content
    # parts, extra context), so the plain-path exact matcher does not apply;
    # the request count is the loop evidence.
    reqs = ms_requests(mockserver)
    if len(reqs) < 1:
        raise AssertionError("answer_headless: MockServer saw no request")


def scenario_recall_headless(cli: str, manifest: Path, home: Path, base_url: str,
                             key: str, mockserver: str, port: int, since: int) -> None:
    spec = _headless_manifest(manifest)
    turns = spec["features"]["multi_turn"]["turns"]
    t1 = "Please remember the number 4711."
    t2 = "Which number did I ask you to remember?"
    ms_reset(mockserver)
    mock_pinned_dual(mockserver, cli, [(t1, "Noted."), (t2, "The number is 4711")], MODEL)
    mock_fallback(mockserver, "ok", True)
    mock_fallback(mockserver, "ok", False)
    run_dir = home / "clients" / cli / "recall_headless"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    env, cwd = prepare(manifest, run_dir, base_url, key, MODEL)
    log = run_dir / "headless.log"
    _headless_run(manifest, run_dir, env, cwd, turns[0], t1, log)
    out = _headless_run(manifest, run_dir, env, cwd, turns[1], t2, log)
    if "4711" not in out:
        raise AssertionError("recall_headless: the second turn did not recall the number")
    rows = wait_proxy_rows(since, 2)
    if len(rows) < 2:
        raise AssertionError("recall_headless: the proxy logged fewer than two request rows")
    bad = [r for r in rows if r[1] not in (200, 499)]
    if bad:
        raise AssertionError(f"recall_headless: proxy rows not clean: {bad}")
    if len(ms_requests(mockserver)) < 2:
        raise AssertionError("recall_headless: MockServer saw fewer than two requests")


def scenario_tool_loop_headless(cli: str, manifest: Path, home: Path, base_url: str,
                                key: str, mockserver: str, port: int, since: int) -> None:
    """An upstream tool call the CLI executes itself: turn 1 is a mocked
    function call whose arguments read the seeded notes.txt; the CLI runs its
    own tool, the result rides back into the next upstream request (asserted
    from MockServer's request log), and turn 2 answers from it."""
    seed = TOOL_LOOP_SEEDS[cli]
    marker = "TOOL-" + secrets.token_hex(4)
    prompt = "Read notes.txt and reply with the marker line."
    ms_reset(mockserver)
    tool_turn = {
        "stopReason": "tool_calls",
        "toolCalls": [{
            "id": "call_tool_1",
            "name": seed["name"],
            "arguments": seed["arguments"],
        }],
    }
    # Turn 1 is structurally pinned: a real model turn carries tool
    # definitions, and the headless clients wrap the prompt differently enough
    # that content pinning does not hold. The pin names the CLI's own tool the
    # mock calls: the tool-less utility call now also carries the families the
    # proxy added, so "has tools" no longer separates it from the real turn.
    # Without the name, the utility call would consume the streamed one-shot
    # pin and the real streamed turn would match the other mode's JSON body
    # (the mode trap mock_mode_pinned documents).
    # The tool-result matchers below outrank these: a request carrying a
    # `tool` message can never be turn 1, so the ordering removes the race
    # where a follow-up that still carries tools + a user message matched the
    # turn-1 expectation again.
    for stream, priority in ((True, 230), (False, 229)):
        matcher: dict = {
            "tools": [{"type": "function", "function": {"name": seed["name"]}}],
            "messages": [{"role": "user"}],
        }
        if stream:
            matcher["stream"] = True
        _mock_expectation(mockserver, dict(tool_turn, streaming=stream), priority,
                          times=1, matcher=matcher, model=MODEL)
    # The re-dispatch is the request that carries the tool result. The proxy's
    # chat rewrite emits a role:"tool" message with the original call id for
    # every client protocol, so one matcher covers all three CLIs.
    for stream, priority in ((True, 240), (False, 239)):
        matcher = {"messages": [{"role": "tool"}]}
        if stream:
            matcher["stream"] = True
        _mock_expectation(mockserver, {"text": marker, "streaming": stream}, priority,
                          matcher=matcher, model=MODEL)
    mock_fallback(mockserver, "ok", True)
    mock_fallback(mockserver, "ok", False)

    run_dir = home / "clients" / cli / "tool_loop_headless"
    if run_dir.exists():
        shutil.rmtree(run_dir)
    env, cwd = prepare(manifest, run_dir, base_url, key, MODEL)
    spec = _headless_manifest(manifest)
    args = (spec.get("features", {}).get("tool_loop") or {}).get("args") or spec["args"]
    out = _headless_run(manifest, run_dir, env, cwd, args, prompt,
                        run_dir / "headless.log")
    if marker not in out:
        raise AssertionError("tool_loop_headless: the final answer is missing from the CLI output")

    reqs = ms_requests(mockserver)
    declared = [r for r in reqs
                if seed["name"] in _declared_tool_names(r)]
    if not declared:
        raise AssertionError(
            f"tool_loop_headless: no upstream request declares the tool {seed['name']!r}")
    first = reqs.index(declared[0])
    results = []
    for r in reqs[first + 1:]:
        payload = (r.get("body") or {}).get("json") or {}
        for m in payload.get("messages") or []:
            if not isinstance(m, dict) or m.get("role") != "tool":
                continue
            if (m.get("tool_call_id") == "call_tool_1"
                    and "PROXYLLM-LIVE-MARKER-7Q" in str(m.get("content"))):
                results.append(r)
                break
    if not results:
        raise AssertionError(
            "tool_loop_headless: no re-dispatched request carries the tool result "
            "under the original call id (the CLI did not run the tool, or the id "
            "did not survive the translation)")
    rows = wait_proxy_rows(since, 2)
    if len(rows) < 2:
        raise AssertionError("tool_loop_headless: the proxy logged fewer than two request rows")
    bad = [r for r in rows if r[1] not in (200, 499)]
    if bad:
        raise AssertionError(f"tool_loop_headless: proxy rows not clean: {bad}")


def scenario_toolsearch_flow(cli: str, manifest: Path, home: Path, base_url: str, key: str,
                             mockserver: str, port: int, since: int) -> None:
    """Claude Code loads its web tools in steps: the FIRST request carries no
    WebFetch/WebSearch (only ToolSearch and a placeholder reminder naming the
    deferred tools), and after the model's ToolSearch round the SECOND request
    declares them — where the proxy claims and renames them. The model then
    calls the claimed web_fetch and the proxy serves it through the web-tool
    account, exactly like the recording shows."""
    if cli != "claude-code":
        raise AssertionError("toolsearch_flow is claude-code only (ToolSearch deferred loading)")
    marker = "TOOLSEARCH-" + secrets.token_hex(4)
    page_text = f"FENCE{marker} page content"
    url = "http://127.0.0.1:18999/fixture"
    t1 = "Use the deferred tools you need and load them, then open the page."
    t2 = "Now open %s and tell me what is on it." % url
    final = f"{marker} loaded and read"
    streaming = STREAMING[cli]
    ms_reset(mockserver)
    toolsearch = {
        "stopReason": "tool_calls",
        "toolCalls": [{
            "id": "call_ts_1",
            "name": "ToolSearch",
            "arguments": json.dumps({"query": "select:WebFetch,WebSearch"}),
        }],
    }
    turns = [(t1, ""), (t2, "")]
    mock_mode_pinned(mockserver, toolsearch, (214, 213), cli, t1, 0, turns, WEB_MODEL)
    fetch_call = {
        "stopReason": "tool_calls",
        "toolCalls": [{
            "id": "call_fetch_1",
            "name": "web_fetch",
            "arguments": json.dumps({"url": url}),
        }],
    }
    mock_mode_pinned(mockserver, fetch_call, (212, 211), cli, t2, 1, turns, WEB_MODEL)
    mock_http_response(mockserver, "/v2/scrape", 200,
                       json.dumps({"success": True, "data": {"markdown": page_text}},
                                  separators=(",", ":")),
                       100)
    fetched = json.dumps({"tool_use_id": "call_fetch_1", "content": {
        "url": url, "source": "text", "media_type": "text/plain", "data": page_text,
    }}, separators=(",", ":"))
    for priority, role, stream in ((220, "user", True), (219, "user", False),
                                   (218, "tool", True), (217, "tool", False)):
        matcher = {"messages": [{"role": role, "content": fetched}]}
        if stream:
            matcher["stream"] = True
        _mock_expectation(mockserver, {"text": final, "streaming": stream},
                          priority, matcher=matcher, model=WEB_MODEL)
    _mock_expectation(mockserver, {"text": "ok", "streaming": True}, 12, model=WEB_MODEL,
                      matcher={"stream": True})
    _mock_expectation(mockserver, {"text": "ok", "streaming": False}, 11, model=WEB_MODEL)

    name, run_dir = start_cell(cli, manifest, home, base_url, key, "toolsearch_flow", model=WEB_MODEL)
    try:
        submit(name, cli, t1)
        submit(name, cli, t2)
        wait_pane(name, marker, 240, "toolsearch flow finish")
    finally:
        finish_cell(name, run_dir)

    reqs = ms_requests(mockserver)
    real = turn_requests(reqs, t1, cli)
    real2 = turn_requests(reqs, t2, cli)
    if not real or not real2:
        raise AssertionError("toolsearch_flow: missing a real turn request "
                             f"(turn1={len(real)}, turn2={len(real2)})")
    body1 = _declared_tool_names(real[0])
    if "ToolSearch" not in body1:
        raise AssertionError(f"toolsearch_flow: turn 1 declares no ToolSearch: {body1}")
    leaked = [n for n in body1 if n in ("WebFetch", "WebSearch")]
    if leaked:
        raise AssertionError(f"toolsearch_flow: turn 1 already declares {leaked}")
    body2 = _declared_tool_names(real2[0])
    for fam in ("web_fetch", "web_search"):
        if fam not in body2:
            raise AssertionError(f"toolsearch_flow: turn 2 lost the claimed {fam}: {body2}")
    leaked2 = [n for n in body2 if n in ("WebFetch", "WebSearch")]
    if leaked2:
        raise AssertionError(f"toolsearch_flow: turn 2 still declares the original names: {body2}")
    if not any(r.get("path") == "/v2/scrape" for r in reqs):
        raise AssertionError("toolsearch_flow: the claimed fetch never ran through the web-tool account")
    redispatch = [r for r in reqs if r.get("path") == UPSTREAM_PATH
                  and marker + " page" in json.dumps(r.get("body"))]
    if not redispatch:
        raise AssertionError("toolsearch_flow: no re-dispatched request carries the scraped page")
    rows = wait_proxy_rows(since, 1)
    if not rows:
        raise AssertionError("toolsearch_flow: the proxy logged no request row")
    bad = [r for r in rows if r[1] not in (200, 499) or (r[1] != 499 and r[2])]
    if bad:
        raise AssertionError(f"toolsearch_flow: proxy rows not clean: {bad}")


def _declared_tool_names(request: dict) -> list[str]:
    payload = (request.get("body") or {}).get("json") or {}
    names = []
    for tool in payload.get("tools") or []:
        if not isinstance(tool, dict):
            continue
        names.append((tool.get("function") or {}).get("name") or tool.get("name"))
    return names


SCENARIOS.update({
    "fault_429": scenario_fault_429,
    "fault_529": scenario_fault_529,
    "fault_quota": scenario_fault_quota,
    "model_fallback": scenario_model_fallback,
    "fault_truncated": scenario_fault_truncated,
    "fault_malformed_sse": scenario_fault_malformed_sse,
    "web_turn2": scenario_web_turn2,
    "toolsearch_flow": scenario_toolsearch_flow,
    "web_original_name": scenario_web_original_name,
    "web_own_tools": scenario_web_own_tools,
    "web_followup": scenario_web_followup,

    "installer": scenario_installer,
    "multi_turn": scenario_multi_turn,
    "large_output": scenario_large_output,
    "answer_headless": scenario_answer_headless,
    "recall_headless": scenario_recall_headless,
    "tool_loop_headless": scenario_tool_loop_headless,
})


def load_cli_manifest(path: Path) -> dict:
    return json.loads(path.read_text(encoding="utf-8"))


def select_cells(manifest: dict, shard: str | None,
                 clients: str | None, scenarios: str | None) -> list[tuple[str, str]]:
    """The manifest is the source of truth; explicit --clients/--scenarios are
    a local override that ignores cell statuses. A missing shard or scenario is
    a failure, never a silent empty run."""
    by_key = {(c["client"], c["scenario"]): c for c in manifest["cells"]}
    if clients or scenarios:
        wanted_clients = [c.strip() for c in
                          (clients or ",".join(manifest["clients"])).split(",") if c.strip()]
        wanted_scenarios = [s.strip() for s in
                           (scenarios or ",".join(manifest["scenarios"])).split(",") if s.strip()]
        unknown = [s for s in wanted_scenarios if s not in SCENARIOS]
        if unknown:
            raise SystemExit(f"unknown scenario(s): {', '.join(unknown)}")
        out = []
        for cli in wanted_clients:
            for scenario in wanted_scenarios:
                if (cli, scenario) not in by_key:
                    raise SystemExit(f"no manifest cell for {cli}/{scenario}")
                out.append((cli, scenario))
        return out

    if shard:
        shard_scenarios = manifest["shards"].get(shard)
        if not shard_scenarios:
            raise SystemExit(f"unknown or empty shard {shard!r}")
    else:
        shard_scenarios = None
    out = []
    for cell in manifest["cells"]:
        if cell["status"] != "green":
            continue
        if shard_scenarios is not None and cell["scenario"] not in shard_scenarios:
            continue
        out.append((cell["client"], cell["scenario"]))
    if not out:
        raise SystemExit("manifest selection is empty")
    return out


def upstream_tool_names(reqs: list[dict]) -> list[str]:
    """The first upstream request's declared tool names; the seed-discovery
    evidence for the CLI tool-loop scenario."""
    for request in reqs:
        payload = (request.get("body") or {}).get("json") or {}
        tools = payload.get("tools") or []
        if tools:
            return [t.get("function", {}).get("name") or t.get("name")
                    for t in tools if isinstance(t, dict)]
    return []


def write_result(cli: str, scenario: str, home: Path, mockserver: str,
                 since: int, started: float, error: str) -> None:
    """One machine-readable cell report next to the pane and client logs."""
    run_dir = home / "clients" / cli / scenario
    run_dir.mkdir(parents=True, exist_ok=True)
    pane_tail = ""
    pane_log = run_dir / "pane.log"
    if pane_log.exists():
        pane_tail = pane_log.read_bytes()[-4096:].decode("utf-8", "replace")
    requests = ms_requests(mockserver)
    rows = proxy_rows(since)
    result = {
        "cli": cli,
        "scenario": scenario,
        "status": "fail" if error else "pass",
        "error": error,
        "duration_seconds": round(time.time() - started, 2),
        "pane_tail": pane_tail,
        "upstream_requests": len(requests),
        "upstream_tools": upstream_tool_names(requests),
        "proxy_rows": [{"status": row[1], "error": row[2]} for row in rows],
    }
    (run_dir / "result.json").write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--home", required=True)
    parser.add_argument("--mockserver", required=True)
    parser.add_argument("--manifest", default=str(CLI_MANIFEST))
    parser.add_argument("--shard", default=None)
    parser.add_argument("--clients", default=None,
                        help="local override: comma-separated clients, ignores manifest statuses")
    parser.add_argument("--scenarios", default=None,
                        help="local override: comma-separated scenarios, ignores manifest statuses")
    parser.add_argument("--binary", default=str(REPO / "proxyllm"))
    parser.add_argument("--port", type=int, default=18190)
    args = parser.parse_args()

    if not shutil.which("tmux"):
        raise SystemExit("tmux is required (the plain-start driver runs CLIs in a pseudo-terminal)")

    home = Path(args.home).resolve()
    if home.exists():
        shutil.rmtree(home)
    home.mkdir(parents=True)

    binary = Path(args.binary)
    if not binary.exists():
        raise SystemExit(f"proxy binary {binary} missing; run make build first")

    manifest_doc = load_cli_manifest(Path(args.manifest))
    cells = select_cells(manifest_doc, args.shard, args.clients, args.scenarios)

    kill_codex_daemons()
    open_database()
    proxy = None
    try:
        proxy = start_proxy(home, binary, args.port)
        key = configure(home, args.port, args.mockserver)
        failures = []
        for cli, scenario in cells:
            adapter = REPO / ".github/test-matrix/adapters" / f"{cli}.json"
            if not adapter.exists():
                raise SystemExit(f"no adapter manifest for {cli}")
            label = f"{cli}/{scenario}"
            print(f"{label:32s} running", flush=True)
            since = wait_proxy_quiet()
            started = time.time()
            error = ""
            try:
                SCENARIOS[scenario](cli, adapter, home, f"http://127.0.0.1:{args.port}",
                                    key, args.mockserver, args.port, since)
            except AssertionError as exc:
                error = str(exc)
                print(f"{label:32s} FAIL  {error}", flush=True)
                failures.append(label)
            except BaseException as exc:
                error = f"driver abort: {exc}"
                raise
            else:
                print(f"{label:32s} pass", flush=True)
            finally:
                try:
                    write_result(cli, scenario, home, args.mockserver, since, started, error)
                except Exception as exc:  # evidence must never mask the cell verdict
                    print(f"{label:32s} result.json failed: {exc}", flush=True)
        if failures:
            print(f"plain-start matrix: FAIL ({', '.join(failures)})")
            return 1
        print("plain-start matrix: OK")
        return 0
    finally:
        if proxy is not None:
            proxy.kill()
        close_database()


if __name__ == "__main__":
    sys.exit(main())