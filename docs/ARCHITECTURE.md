# Hermes Agent — Architecture & Setup

A single-file map of how the hermes-agent codebase works: the high-level shape
first, then a detailed tour of every major subsystem, how to set up a
development environment, and the invariants that shape design decisions.

Related reading:

- `AGENTS.md` — contribution rubric, policies, and pitfalls (the "intent layer")
- `website/docs/developer-guide/` — per-subsystem deep dives (agent loop,
  prompt assembly, provider runtime, tools runtime, gateway internals, …)
- `gateway/platforms/ADDING_A_PLATFORM.md` — how to add a messaging platform

---

## Table of Contents

1. [High-Level Overview](#1-high-level-overview)
2. [Setup — User Install and Development Environment](#2-setup--user-install-and-development-environment)
3. [Repository Layout](#3-repository-layout)
4. [The Agent Core (`run_agent.py`)](#4-the-agent-core-run_agentpy)
5. [The Tool System](#5-the-tool-system)
6. [Entry Points / Surfaces](#6-entry-points--surfaces)
7. [The Messaging Gateway](#7-the-messaging-gateway)
8. [Configuration System](#8-configuration-system)
9. [Plugins](#9-plugins)
10. [Skills and the Curator](#10-skills-and-the-curator)
11. [Memory, Context, and Prompt Caching](#11-memory-context-and-prompt-caching)
12. [Sessions and State](#12-sessions-and-state)
13. [Delegation, Cron, and Kanban](#13-delegation-cron-and-kanban)
14. [Profiles (Multi-Instance)](#14-profiles-multi-instance)
15. [Testing](#15-testing)
16. [Design Invariants and Known Pitfalls](#16-design-invariants-and-known-pitfalls)

---

## 1. High-Level Overview

Hermes is a personal AI agent built by Nous Research. One agent core —
the `AIAgent` class — is shared by every user-facing surface:

- an interactive **CLI** (`hermes`),
- a modern **TUI** (`hermes --tui`, Ink/React over a Python JSON-RPC backend),
- a **messaging gateway** (Telegram, Discord, Slack, WhatsApp, Signal, and
  ~20 other platforms from one long-running process),
- an **Electron desktop app** (`apps/desktop/`),
- a **web dashboard** (`hermes dashboard`, which embeds the real TUI),
- an **ACP server** for IDEs (VS Code / Zed / JetBrains),
- a **batch runner** for trajectory generation, and
- a **cron scheduler** for unattended jobs.

The agent learns across sessions (memory + skills), delegates work to
subagents, drives a real terminal (six backends: local, Docker, SSH, Modal,
Daytona, Singularity) and a real browser, and is extended primarily through
**plugins and skills**, not by growing the core.

```text
┌──────────────────────────────────────────────────────────────────────────┐
│                              Entry Points                                │
│                                                                          │
│  CLI (cli.py)      TUI (ui-tui + tui_gateway)   Desktop (apps/desktop)   │
│  Gateway (gateway/run.py — 20+ platforms)       Dashboard (web/)         │
│  ACP (acp_adapter/)   Cron (cron/)   Batch (batch_runner.py)             │
└───────────────┬──────────────────────────────────────────────────────────┘
                │  every surface constructs the same class
                ▼
┌──────────────────────────────────────────────────────────────────────────┐
│                        AIAgent  (run_agent.py)                           │
│                                                                          │
│   prompt assembly ── provider/transport resolution ── tool dispatch      │
│   (agent/prompt_    (agent/transports/*: chat_       (model_tools.py     │
│    builder.py,       completions, anthropic,          → tools/registry)  │
│    system_prompt)    codex, bedrock, …)                                  │
│                                                                          │
│   context compression · prompt caching · memory · iteration budget       │
└───────┬──────────────────────────────────────────────────┬───────────────┘
        │                                                  │
        ▼                                                  ▼
┌───────────────────────┐               ┌──────────────────────────────────┐
│  Session storage      │               │  Tool backends                   │
│  hermes_state.py      │               │  terminal (6 environments)       │
│  (SQLite + FTS5)      │               │  browser, web search, files,     │
│  gateway/session.py   │               │  vision, MCP client, delegation  │
└───────────────────────┘               └──────────────────────────────────┘
```

### The two load-bearing design principles

Almost every review decision in this codebase traces back to these:

1. **Per-conversation prompt caching is sacred.** A long-lived conversation
   reuses a cached prompt prefix on every turn. Anything that mutates past
   context, swaps toolsets, or rebuilds the system prompt mid-conversation
   invalidates that cache and multiplies the user's cost. The single allowed
   exception is context compression.

2. **The core is a narrow waist; capability lives at the edges.** Every model
   tool schema is sent on *every* API call, so the bar for a new core tool is
   very high. New capability should arrive as (in order of preference):
   extension of existing code → CLI command + skill → service-gated tool
   (`check_fn`) → plugin → MCP server in the catalog → new core tool (last
   resort). The product is deliberately *expansive at the edges* (platforms,
   providers, surfaces) and *conservative at the waist* (agent loop + tool
   schema).

---

## 2. Setup — User Install and Development Environment

### User install

Linux / macOS / WSL2 / Termux:

```bash
curl -fsSL https://hermes-agent.nousresearch.com/install.sh | bash
```

Windows (native, PowerShell):

```powershell
iex (irm https://hermes-agent.nousresearch.com/install.ps1)
```

The installer sets up `uv`, Python 3.11, Node.js, ripgrep, ffmpeg (and on
Windows a portable Git Bash), then installs Hermes into a managed layout under
`$HERMES_HOME` (default `~/.hermes`; `%LOCALAPPDATA%\hermes` on native
Windows). After install:

```bash
hermes              # interactive CLI
hermes setup        # full setup wizard (providers, keys, messaging, tools)
hermes setup --portal  # one-command Nous Portal OAuth setup
hermes model        # pick provider + model
hermes tools        # enable/disable toolsets per platform (curses UI)
hermes gateway      # start the messaging gateway
hermes doctor       # diagnose issues
hermes update       # self-update
```

### The `~/.hermes` home directory

All per-user state lives under `HERMES_HOME` (profile-aware — see
[Profiles](#14-profiles-multi-instance)):

| Path | Contents |
|---|---|
| `~/.hermes/config.yaml` | All behavioral settings (the only place for non-secret config) |
| `~/.hermes/.env` | **Secrets only** — API keys, tokens, passwords |
| `~/.hermes/logs/` | `agent.log` (INFO+), `errors.log` (WARNING+), `gateway.log` |
| `~/.hermes/skills/` | User/agent-created skills (+ `.archive/`, `.usage.json`) |
| `~/.hermes/plugins/` | User-installed plugins |
| `~/.hermes/skins/` | Drop-in YAML CLI themes |
| `~/.hermes/hermes-agent/` | The managed git checkout + venv (standard install) |
| `~/.hermes/cron/` | Cron job store and tick lock |
| `~/.hermes/profiles/<name>/` | Fully isolated per-profile homes |

### Development environment

The recommended contributor path is the standard installer, then working from
the managed checkout (this matches `hermes update`, the managed venv, lazy
deps, gateway, and docs tooling):

```bash
curl -fsSL https://hermes-agent.nousresearch.com/install.sh | bash
cd "${HERMES_HOME:-$HOME/.hermes}/hermes-agent"
uv pip install -e ".[all,dev]"
scripts/run_tests.sh
```

Manual clone fallback (CI / throwaway checkouts) — put the venv *outside* the
source tree so the agent can't wipe its own runtime:

```bash
curl -LsSf https://astral.sh/uv/install.sh | sh
uv venv ~/.hermes/venvs/hermes-dev --python 3.11
source ~/.hermes/venvs/hermes-dev/bin/activate
uv pip install -e ".[all,dev]"
scripts/run_tests.sh
```

In an existing checkout, activate `.venv` (preferred) or `venv`;
`scripts/run_tests.sh` probes `.venv`, then `venv`, then
`$HOME/.hermes/hermes-agent/venv`.

Console entry points (from `pyproject.toml`):

| Command | Target |
|---|---|
| `hermes` | `hermes_cli.main:main` — argparse tree of all subcommands |
| `hermes-agent` | `run_agent:main` — direct agent invocation |
| `hermes-acp` | `acp_adapter.entry:main` — ACP server for IDEs |

TUI development lives in `ui-tui/` (`npm install`, `npm run dev`,
`npm run typecheck`, `npm test`). The desktop app lives in `apps/desktop/`
and resolves JS dependencies from the repo-root workspace install. The docs
site is Docusaurus under `website/`.

**Dependency pinning policy:** every dependency needs an upper bound
(`>=floor,<next_major` for PyPI, commit SHAs for git URLs and GitHub Actions).
Run `uv lock` after touching `pyproject.toml`. This is a supply-chain-attack
mitigation and CI enforces it.

---

## 3. Repository Layout

File counts shift constantly; the filesystem is canonical. These are the
load-bearing entry points:

```text
hermes-agent/
├── run_agent.py            # AIAgent — the core conversation loop (~6k LOC)
├── cli.py                  # HermesCLI — interactive classic CLI (~16k LOC)
├── model_tools.py          # Tool orchestration: discovery, schemas, dispatch
├── toolsets.py             # TOOLSETS dict + _HERMES_CORE_TOOLS default bundle
├── hermes_state.py         # SessionDB — SQLite session store (FTS5 search)
├── hermes_constants.py     # get_hermes_home() / display_hermes_home()
├── hermes_logging.py       # setup_logging() — profile-aware log files
├── batch_runner.py         # Parallel batch trajectory generation
│
├── agent/                  # Agent internals
│   ├── transports/         #   API-mode adapters (chat_completions, anthropic,
│   │                       #   codex, codex_app_server, bedrock, …)
│   ├── prompt_builder.py   #   System prompt assembly (+ system_prompt.py)
│   ├── prompt_caching.py   #   Anthropic cache-breakpoint decoration
│   ├── context_compressor.py  # Default lossy mid-conversation compression
│   ├── context_engine.py   #   ContextEngine ABC (pluggable engines)
│   ├── memory_manager.py   #   Orchestrates MemoryProvider plugins
│   ├── memory_provider.py  #   MemoryProvider ABC
│   ├── auxiliary_client.py #   Side-LLM calls (vision, titles, curator, …)
│   ├── credential_pool.py  #   Multi-account key rotation
│   ├── display.py          #   KawaiiSpinner + tool activity feed
│   ├── curator.py          #   Background skill lifecycle maintenance
│   └── lsp/                #   LSP client integration for coding tasks
│
├── hermes_cli/             # `hermes` subcommands, setup wizard, infra
│   ├── main.py             #   Entry point — argparse tree, profile override
│   ├── config.py           #   DEFAULT_CONFIG, OPTIONAL_ENV_VARS, migration
│   ├── commands.py         #   COMMAND_REGISTRY — central slash commands
│   ├── setup.py            #   Interactive setup wizard
│   ├── plugins.py          #   PluginManager — discovery, hooks, ctx API
│   ├── skin_engine.py      #   Data-driven CLI theming
│   ├── curses_ui.py        #   Stdlib curses menus (the required menu UI)
│   ├── web_server.py       #   Dashboard/API server (+ /api/pty WebSocket)
│   └── pty_bridge.py       #   PTY plumbing that embeds the TUI in browser
│
├── tools/                  # Tool implementations (auto-discovered)
│   ├── registry.py         #   Central registry — zero deps, imported by all
│   ├── environments/       #   Terminal backends: local, docker, ssh,
│   │                       #   modal, daytona, singularity
│   ├── delegate_tool.py    #   Subagent delegation
│   ├── mcp_tool.py         #   MCP client
│   └── …                   #   ~70+ tools, one file each
│
├── gateway/                # Messaging gateway
│   ├── run.py              #   GatewayRunner — dispatch loop (~20k LOC)
│   ├── session.py          #   Conversation persistence + session keys
│   ├── platforms/          #   Core adapters: base.py, webhook, api_server,
│   │                       #   signal, whatsapp, weixin, yuanbao, bluebubbles…
│   └── builtin_hooks/      #   Always-registered hook extension point
│
├── plugins/                # In-tree plugin surfaces (see §9)
│   ├── platforms/          #   Platform adapters as plugins: telegram,
│   │                       #   discord, slack, matrix, email, sms, irc, …
│   ├── model-providers/    #   One plugin per inference backend (30+)
│   ├── memory/             #   Memory providers (honcho, mem0, …) — CLOSED set
│   ├── context_engine/     #   Context-engine plugins
│   ├── image_gen/ video_gen/ browser/ web/  # Provider-style plugin families
│   └── kanban/ observability/ …             # Feature plugins
│
├── tui_gateway/            # Python JSON-RPC backend for the TUI
├── ui-tui/                 # Ink (React) terminal UI — `hermes --tui`
├── apps/
│   ├── desktop/            # Electron chat app (own composer/transcript)
│   └── shared/             # @hermes/shared — JSON-RPC/WS transport package
├── web/                    # Dashboard frontend (Vite + React, embeds TUI)
├── acp_adapter/            # ACP server (VS Code / Zed / JetBrains)
├── cron/                   # Scheduler — jobs.py + scheduler.py
├── skills/                 # Bundled skills (active by default)
├── optional-skills/        # Shipped but opt-in skills
├── scripts/                # run_tests.sh, release tooling
├── website/                # Docusaurus documentation site
├── docs/                   # Internal design docs (this file, specs, RCAs)
└── tests/                  # Pytest suite (~17k+ tests, ~900+ files)
```

### File dependency chain

```text
tools/registry.py   (no deps — imported by all tool files)
      ↑
tools/*.py          (each calls registry.register() at import time)
      ↑
model_tools.py      (imports registry + triggers tool discovery)
      ↑
run_agent.py, cli.py, batch_runner.py, environments/
```

Tool registration happens at **import time**, before any agent instance
exists. Any `tools/*.py` with a top-level `registry.register()` call is
auto-discovered; no manual import list is maintained.

---

## 4. The Agent Core (`run_agent.py`)

`AIAgent` is the synchronous orchestration engine shared by every surface.
The real `__init__` takes ~60 parameters (credentials, routing, callbacks,
session context, budget, credential pool, …); the essential subset:

```python
class AIAgent:
    def __init__(self,
        provider: str = None, api_mode: str = None, model: str = "",
        max_iterations: int = 90,
        enabled_toolsets: list = None, disabled_toolsets: list = None,
        platform: str = None,          # "cli", "telegram", …
        session_id: str = None,
        skip_context_files: bool = False, skip_memory: bool = False,
        credential_pool=None, ...): ...

    def chat(self, message: str) -> str: ...          # simple: final string
    def run_conversation(self, user_message, system_message=None,
                         conversation_history=None, task_id=None) -> dict: ...
```

### The conversation loop

Inside `run_conversation()` — entirely synchronous, with interrupt checks,
budget tracking, and a one-turn grace call:

```python
while (api_call_count < self.max_iterations
       and self.iteration_budget.remaining > 0) or self._budget_grace_call:
    if self._interrupt_requested: break
    response = client.chat.completions.create(
        model=model, messages=messages, tools=tool_schemas)
    if response.tool_calls:
        for tool_call in response.tool_calls:
            result = handle_function_call(tool_call.name, tool_call.args, task_id)
            messages.append(tool_result_message(result))
        api_call_count += 1
    else:
        return response.content
```

Messages follow OpenAI chat format (`system` / `user` / `assistant` / `tool`);
reasoning content is carried in `assistant_msg["reasoning"]`. **Strict role
alternation is an invariant** — never two same-role messages in a row, never a
synthetic user message injected mid-loop.

### Transports (API modes)

`agent/transports/` adapts the loop to different provider wire formats:

- `chat_completions.py` — OpenAI-compatible Chat Completions (the default;
  covers most providers)
- `anthropic.py` (+ `agent/anthropic_adapter.py`) — Anthropic Messages API,
  including cache-control decoration
- `codex.py` / `codex_app_server*.py` — OpenAI Codex Responses / app-server
  session modes
- `bedrock.py`, plus `agent/gemini_native_adapter.py`, `vertex_adapter.py`,
  `azure_identity_adapter.py` for cloud-native forms

Provider selection maps `(provider, model)` → `(api_mode, api_key, base_url)`
through a shared runtime resolver used identically by CLI, gateway, cron, ACP,
and auxiliary calls. Provider *profiles* themselves are plugins
(`plugins/model-providers/`, see §9).

### Supporting machinery in `agent/`

- **Iteration budget + fallback model** — hard caps on API calls per turn,
  automatic fallback provider on repeated failure, error classification
  (`error_classifier.py`), retry policy (`retry_utils.py`), rate-limit
  tracking and account-usage rotation via `credential_pool.py`.
- **Auxiliary client** (`auxiliary_client.py`) — side-LLM work (vision
  analysis, title generation, curator review, session-search summarization),
  each task independently pinnable to its own provider/model via the
  `auxiliary` config section.
- **Callbacks** — every tool call is surfaced to the hosting UI (spinner
  feed in the CLI, chat messages in the gateway, JSON-RPC events in the TUI).
- **Interruption** — user input or signals can cancel API calls and tool
  execution mid-flight.

---

## 5. The Tool System

### Registry and dispatch

`tools/registry.py` is the dependency-free hub. Each tool file registers
itself at import time:

```python
from tools.registry import registry

registry.register(
    name="example_tool",
    toolset="example",
    schema={...},                      # OpenAI function schema
    handler=lambda args, **kw: ...,    # MUST return a JSON string
    check_fn=check_requirements,       # gates availability (service-gated)
    requires_env=["EXAMPLE_API_KEY"],
)
```

`model_tools.py` triggers discovery, collects schemas for the enabled
toolsets, and dispatches `handle_function_call()` with error wrapping.
Agent-level tools (todo, memory) are intercepted by `run_agent.py` *before*
`handle_function_call()`.

### Toolsets (`toolsets.py`)

`TOOLSETS` is a single dict grouping tools; `_HERMES_CORE_TOOLS` is the
default bundle most platforms inherit. Current keys include: `web`, `search`,
`vision`, `video`, `image_gen`, `video_gen`, `computer_use`, `terminal`,
`skills`, `browser`, `cronjob`, `file`, `tts`, `todo`, `memory`,
`context_engine`, `session_search`, `project`, `clarify`, `code_execution`,
`delegation`, `homeassistant`, `kanban`, `discord`, `discord_admin`,
`yuanbao`, `feishu_doc`, `feishu_drive`, `spotify`, `debugging`, `safe`,
`coding`, and more. Users enable/disable per platform via `hermes tools` or
`tools.<platform>.enabled/disabled` in `config.yaml`.

**Adding a tool to a toolset is a deliberate manual step** — auto-discovery
registers the schema, but a tool is only *exposed to an agent* if its name
appears in a toolset.

### Terminal environments

`tools/environments/` implements the terminal backend abstraction
(`base.py`): `local`, `docker`, `ssh`, `modal`, `daytona`, `singularity`.
Daytona and Modal provide serverless persistence (environment hibernates when
idle). Background processes (`terminal(background=true)`) are tracked in
`tools/process_registry.py`; with `notify_on_complete=true` the gateway runs a
watcher that triggers a new agent turn on completion.

### The Footprint Ladder

Because every core tool schema is paid for on every API call, new capability
must take the highest (least-footprint) rung that works:

1. Extend existing code
2. CLI command + skill (`hermes <subcommand>` driven by a skill)
3. Service-gated tool (`check_fn` — appears only when configured)
4. Plugin (`~/.hermes/plugins/` or pip entry point)
5. MCP server in the catalog (agent connects via built-in MCP client)
6. New core tool (last resort — think `terminal`, `read_file`, `web_search`)

---

## 6. Entry Points / Surfaces

### Classic CLI (`cli.py`)

`HermesCLI` orchestrates the interactive terminal experience: Rich for
banner/panels, prompt_toolkit for input with slash-command autocomplete,
`KawaiiSpinner` (`agent/display.py`) for animated progress, and the **skin
engine** (`hermes_cli/skin_engine.py`) for data-driven theming (built-ins:
`default`, `ares`, `mono`, `slate`; user skins are drop-in YAML files in
`~/.hermes/skins/`).

**Slash commands** are centrally defined in `COMMAND_REGISTRY`
(`hermes_cli/commands.py`) as `CommandDef` objects. Every consumer derives
from that one registry: CLI dispatch (`process_command()` in `cli.py`),
gateway dispatch and `/help`, the Telegram BotCommand menu, Slack subcommand
routing, autocomplete, and CLI help. Adding an alias means editing one tuple.

**Skill slash commands** (`agent/skill_commands.py`) scan `~/.hermes/skills/`
and inject the skill as a *user message* — not into the system prompt — to
preserve prompt caching.

### `hermes` subcommands (`hermes_cli/main.py`)

The argparse tree for everything that isn't the chat loop: `setup`, `model`,
`tools`, `skills`, `gateway`, `cron`, `kanban`, `curator`, `profile`, `logs`,
`doctor`, `update`, `dashboard`, `serve`, `claw migrate`, and plugin-registered
subcommands. Crucially, `_apply_profile_override()` runs here **before any
module imports**, setting `HERMES_HOME` so all downstream path resolution is
profile-scoped.

### TUI (`ui-tui/` + `tui_gateway/`)

Full replacement for the classic CLI, activated by `hermes --tui`:

```text
hermes --tui
  └─ Node (Ink/React) ──stdio JSON-RPC── Python (tui_gateway/server.py)
       │                                   └─ AIAgent + tools + sessions
       └─ renders transcript, composer, prompts, activity
```

TypeScript owns the screen; Python owns sessions, tools, model calls, and
slash-command logic. Transport is newline-delimited JSON-RPC over stdio
(requests from Ink, events from Python — `prompt.submit` →
`message.delta/complete`, `tool.start/progress/complete`,
`approval.request/respond`, `session.list/resume`, `complete.slash`, …).
Built-in client commands (`/help`, `/quit`, `/clear`, `/resume`, …) are
handled locally in `app.tsx`; everything else goes through `slash.exec` (a
persistent `_SlashWorker` subprocess) with `command.dispatch` fallback.

### Web dashboard (`hermes dashboard` → `web/`)

The dashboard **embeds the real `hermes --tui`** rather than re-implementing
chat in React: `web/src/pages/ChatPage.tsx` mounts xterm.js, connects to the
`/api/pty` WebSocket (`hermes_cli/web_server.py` + `pty_bridge.py`), and the
server spawns the TUI under a POSIX PTY. Structured React UI *around* the
terminal (sidebars, inspectors, status panels) is fine; a second chat surface
is not — new chat features go into Ink so every surface gets them.

### Electron desktop app (`apps/desktop/`)

A separate chat surface with its own React composer/transcript
(`@assistant-ui/react` + nanostores). It spawns a headless `hermes serve`
backend and talks JSON-RPC over WebSocket via the shared `@hermes/shared`
transport package (`apps/shared/`, also used by the dashboard frontend). It
does **not** embed the TUI. Slash commands are curated client-side in
`apps/desktop/src/lib/desktop-slash-commands.ts` (hide terminal-/messaging-
only noise, always let skill and quick commands through) and dispatched to the
backend. A backward-compat fallback rewrites the spawn argv to
`dashboard --no-open` when the resolved runtime predates the `serve`
subcommand.

### ACP adapter (`acp_adapter/`)

Exposes Hermes as an editor-native agent over stdio JSON-RPC for VS Code,
Zed, and JetBrains — sessions, edit approvals, permissions, and provenance
mapped onto the same `AIAgent`.

### Batch runner (`batch_runner.py`)

Parallel batch processing for trajectory generation (ShareGPT-format
trajectories for training data), with `trajectory_compressor.py` for
compressing them.

---

## 7. The Messaging Gateway

`gateway/run.py` (`GatewayRunner`) is a long-running process that serves all
messaging platforms at once, plus the cron tick loop and the kanban
dispatcher.

### Platform adapters

Each platform implements an adapter over `gateway/platforms/base.py`. Core
adapters live in `gateway/platforms/` (webhook, api_server, signal, whatsapp,
weixin, yuanbao, bluebubbles, qqbot, msgraph_webhook, …); many others ship as
plugins in `plugins/platforms/` (telegram, discord, slack, matrix,
mattermost, email, sms, dingtalk, feishu, wecom, homeassistant, irc, line,
teams, google_chat, ntfy, simplex, photon, raft). See
`gateway/platforms/ADDING_A_PLATFORM.md` for the contract.

### Message flow

```text
Platform event → Adapter.on_message() → MessageEvent
  → GatewayRunner._handle_message()
      → authorize user (allowlists + DM pairing)
      → resolve session key (per platform/chat/thread)
      → intercept slash commands (COMMAND_REGISTRY dispatch)
      → create AIAgent with session history
      → run_conversation()
      → deliver response back through the adapter (gateway/delivery.py)
```

### The two message guards

When an agent is already running for a session, inbound messages pass through
**two sequential guards**: (1) the base adapter queues messages in
`_pending_messages` while the session is active, and (2) the gateway runner
intercepts control commands (`/stop`, `/new`, `/queue`, `/status`,
`/approve`, `/deny`) before they reach `running_agent.interrupt()`. Any new
command that must reach the runner while the agent is blocked (approval
prompts especially) must bypass **both** guards and be dispatched inline.

### Other gateway subsystems

- `gateway/session.py` — session persistence and keys
- `gateway/hooks.py` + `builtin_hooks/` — lifecycle hook extension point
- `gateway/status.py` — token locks (`acquire_scoped_lock()`) so two profiles
  cannot connect with the same bot credential
- `gateway/mirror.py` — cross-session message mirroring
- Background-process watchers, memory monitoring, drain control, and the
  in-gateway kanban dispatcher

Cron deliveries are **not** mirrored into gateway sessions — they land in
their own cron session with header/footer framing so the main conversation's
role alternation stays intact.

---

## 8. Configuration System

### The split: `config.yaml` vs `.env`

- **`~/.hermes/config.yaml`** — *all* behavioral settings: model/provider,
  timeouts, thresholds, feature flags, display preferences, toolset
  enablement, platform config. Top-level sections include `model`, `agent`,
  `terminal`, `compression`, `display`, `stt`, `tts`, `memory`, `security`,
  `delegation`, `smart_model_routing`, `checkpoints`, `auxiliary`, `curator`,
  `skills`, `gateway`, `logging`, `cron`, `profiles`, `plugins`, `honcho`.
- **`~/.hermes/.env`** — **secrets only** (API keys, tokens, passwords),
  described by `OPTIONAL_ENV_VARS` metadata in `hermes_cli/config.py` so the
  setup wizard can prompt for them.

New `HERMES_*` env vars for non-secret config are rejected in review. If a
mechanism needs an env var internally, bridge it from `config.yaml` in code
(e.g. `terminal.cwd` → `TERMINAL_CWD` for child tools).

### Defaults and migration

`DEFAULT_CONFIG` in `hermes_cli/config.py` is deep-merged with the user's
YAML. Adding a new key needs no version bump; `_config_version` is bumped only
for active migrations (renames, structure changes).

### Three config loaders — know which one you're in

| Loader | Used by | Location |
|---|---|---|
| `load_cli_config()` | CLI chat mode | `cli.py` |
| `load_config()` | `hermes tools`, `hermes setup`, most subcommands | `hermes_cli/config.py` |
| Direct YAML load | Gateway runtime | `gateway/run.py` + `gateway/config.py` |

If a new key is visible to the CLI but not the gateway (or vice versa),
you're on the wrong loader — check `DEFAULT_CONFIG` coverage.

### Working directory

CLI uses the process cwd; messaging uses `terminal.cwd` from `config.yaml`
(bridged to `TERMINAL_CWD` for child tools). The legacy `MESSAGING_CWD` /
`TERMINAL_CWD` `.env` settings are removed/deprecated.

---

## 9. Plugins

Hermes has several plugin surfaces. In-repo plugins live under `plugins/` so
they're discovered alongside user plugins in `~/.hermes/plugins/` and pip
entry points.

### General plugins (`hermes_cli/plugins.py`)

`PluginManager` discovers from `~/.hermes/plugins/`, `./.hermes/plugins/`,
and pip entry points. Each plugin exposes `register(ctx)` and can:

- register lifecycle hooks: `pre_tool_call`, `post_tool_call`,
  `pre_llm_call`, `post_llm_call`, `on_session_start`, `on_session_end`
  (invoked from `model_tools.py` and `run_agent.py`);
- register tools via `ctx.register_tool(...)` (discovered as toolsets,
  toggleable without touching core);
- register CLI subcommands via `ctx.register_cli_command(...)`.

**Discovery timing pitfall:** `discover_plugins()` runs as a side effect of
importing `model_tools.py`; code that reads plugin state without that import
must call it explicitly (idempotent).

**Hard rule:** plugins MUST NOT modify core files. If a plugin needs a
capability the framework doesn't expose, widen the generic plugin surface
(new hook / ctx method) — never hardcode plugin-specific logic in core.

### Model-provider plugins (`plugins/model-providers/<name>/`)

Every inference backend (nous, openrouter, anthropic, gemini, bedrock,
vertex, deepseek, ollama-cloud, copilot, openai-codex, …) is a plugin whose
`__init__.py` calls `providers.register_provider(ProviderProfile(...))` at
module load. Discovery is **lazy and separate** from the general
PluginManager (scanned on first `get_provider_profile()` /
`list_providers()`), and user plugins of the same name override bundled ones
(last-writer-wins) — third parties can swap out any built-in profile without
a repo patch.

### Memory-provider plugins (`plugins/memory/<name>/`)

Pluggable memory backends implementing the `MemoryProvider` ABC
(`agent/memory_provider.py`), orchestrated by `agent/memory_manager.py`
(lifecycle: `sync_turn`, `prefetch`, `shutdown`, optional `post_setup`).
Built-ins: honcho, mem0, supermemory, byterover, hindsight, holographic,
openviking, retaindb. **The in-tree set is closed** (policy, May 2026): new
memory backends ship as standalone plugin repos.

### Platform plugins (`plugins/platforms/`)

Messaging platform adapters packaged as plugins (telegram, discord, slack,
matrix, email, …) — same adapter contract as `gateway/platforms/`.

### Other plugin families

`plugins/context_engine/`, `plugins/image_gen/`, `plugins/video_gen/`,
`plugins/browser/`, `plugins/web/`, `plugins/cron_providers/` follow the same
ABC + orchestrator + per-plugin-directory pattern.

**Third-party-product policy (June 2026):** plugins that integrate someone
else's product (observability backends, vendor SaaS, analytics dashboards) do
not land in-tree — they ship as standalone plugin repos. This is a
maintenance-coupling decision, not a quality bar.

---

## 10. Skills and the Curator

Skills are procedural memory: markdown playbooks (SKILL.md + optional
`scripts/`, `references/`, `templates/`) that the agent loads on demand.

- **`skills/`** — bundled, active by default, organized by category.
- **`optional-skills/`** — shipped but opt-in
  (`hermes skills install official/<category>/<skill>`).
- **`~/.hermes/skills/`** — user- and agent-created skills; also where the
  Skills Hub ([agentskills.io](https://agentskills.io) standard) installs to.

SKILL.md frontmatter carries `name`, `description` (≤ 60 chars, hardline
rule), `platforms` OS gating, tags/category metadata, and optional
`metadata.hermes.config` keys the setup wizard prompts for. Skills are
invoked as slash commands and injected as **user messages** to preserve the
cached system prompt.

### Curator (`agent/curator.py`)

Background skill-lifecycle maintenance: tracks per-skill usage telemetry
(`tools/skill_usage.py` → `~/.hermes/skills/.usage.json`), reviews
agent-created skills with an LLM pass, and auto-archives stale ones to
`~/.hermes/skills/.archive/` (restorable — the curator never deletes).
Bundled/hub skills and pinned skills are off-limits. Driven by the `curator:`
config section and `hermes curator <verb>`.

---

## 11. Memory, Context, and Prompt Caching

### System prompt assembly

`agent/system_prompt.py` + `agent/prompt_builder.py` assemble ordered tiers —
**stable** (identity, tool guidance, skills) → **context** (project context
files like AGENTS.md) → **volatile** (memory, user profile, timestamp). The
prompt is **byte-stable for the life of a conversation**; everything volatile
is placed to keep the cacheable prefix maximal.

### Prompt caching

`agent/prompt_caching.py` applies Anthropic cache-control breakpoints to the
prefix. The caching invariant shapes everything: no mid-conversation toolset
swaps, no memory reloads, no prompt rebuilds. Slash commands that mutate
system-prompt state must default to *deferred* invalidation (takes effect next
session) with an opt-in `--now` flag.

### Context compression

When the conversation approaches the model's context limit,
`agent/context_compressor.py` (the default `ContextEngine`) summarizes middle
turns — the one sanctioned mutation of past context. Alternative engines plug
in via `agent/context_engine.py` + `plugins/context_engine/`.

### Memory

`agent/memory_manager.py` orchestrates the configured `MemoryProvider`
(agent-curated memory with periodic persistence nudges, user profile
modeling). Cron sessions skip memory by design (`skip_memory=True`).
Cross-session recall also comes from FTS5 session search with LLM
summarization (`session_search` toolset).

---

## 12. Sessions and State

`hermes_state.py` (`SessionDB`) is the SQLite session store with FTS5
full-text search, session lineage (parent/child across compressions),
per-platform isolation, and atomic writes. The gateway layers its own
session keying/persistence in `gateway/session.py`. Sessions can be resumed
(`/resume`, session pickers in TUI/desktop), searched by the agent
(`session_search` tools), and exported as training trajectories.

Logs go to `~/.hermes/logs/` (`agent.log`, `errors.log`, `gateway.log`) via
`hermes_logging.py`; browse with `hermes logs [--follow] [--level ...]`.

---

## 13. Delegation, Cron, and Kanban

### Delegation (`tools/delegate_tool.py`)

`delegate_task` spawns a subagent with isolated context + terminal session.
Single (`goal`) or batch (`tasks: [...]`, parallel, capped by
`delegation.max_concurrent_children`, default 3). Roles: `leaf` (default —
focused worker, cannot delegate further) and `orchestrator` (can spawn its own
workers, bounded by `delegation.max_spawn_depth`). `background=true` returns a
delegation id immediately and re-enters the conversation via the
async-completion queue. Background delegation is process-local — work that
must survive restarts belongs in cron or
`terminal(background=True, notify_on_complete=True)`.

### Cron (`cron/`)

`cron/jobs.py` (job store) + `cron/scheduler.py` (tick loop). Agents schedule
via the `cronjob` tool; users via `hermes cron` / `/cron`. Schedules:
durations (`"30m"`), "every" phrases (`"every monday 9am"`), 5-field cron
expressions, ISO one-shots. Jobs can attach skills, pin model/provider, run a
pre-run `script` (stdout injected into the prompt), chain outputs
(`context_from`), set a `workdir`, and deliver to any platform. Hardening: a
3-minute hard interrupt per cron session, catch-up and grace windows, a file
lock preventing duplicate ticks, and `skip_memory=True` by default.

### Kanban (`hermes_cli/kanban.py` + `tools/kanban_tools.py` + `plugins/kanban/`)

A durable SQLite-backed multi-agent work board. Users drive it via
`hermes kanban <verb>`; dispatcher-spawned workers get a dedicated `kanban_*`
toolset (zero schema footprint otherwise). The dispatcher (default: running
inside the gateway) reclaims stale claims, promotes ready tasks, claims
atomically, and spawns assigned profiles. **Board** is the hard isolation
boundary (pinned via env for workers); **tenant** is a soft namespace within a
board. Repeated failures on a task auto-block it.

---

## 14. Profiles (Multi-Instance)

`hermes -p <name>` runs a fully isolated instance: its own `HERMES_HOME`
(`~/.hermes/profiles/<name>/`) with separate config, keys, memory, sessions,
skills, and gateway PID. The mechanism: `_apply_profile_override()` in
`hermes_cli/main.py` sets the `HERMES_HOME` env var **before any module
imports**, so every `get_hermes_home()` call resolves profile-scoped.

Rules for profile-safe code:

1. Use `get_hermes_home()` (from `hermes_constants`) for all state paths —
   never hardcode `~/.hermes` or `Path.home() / ".hermes"`.
2. Use `display_hermes_home()` for user-facing messages.
3. Module-level constants are fine (import happens after the override).
4. Profile *operations* are HOME-anchored on purpose
   (`_get_profiles_root()` = `Path.home()/".hermes"/"profiles"`), so any
   profile can list all profiles.
5. Gateway adapters take scoped token locks so two profiles can't share one
   bot credential.

Profiles are **independent islands by design** — there is no live config
inheritance between them (copy-at-creation via `--clone` covers "start from
my default").

---

## 15. Testing

**Always run tests through `scripts/run_tests.sh`** — never bare `pytest`.
The wrapper enforces CI parity: credential env vars unset, `HERMES_HOME`
redirected to a temp dir, `TZ=UTC`, `LANG=C.UTF-8`, xdist `-n auto`, and
**subprocess-per-test-file isolation** (module-level globals and ContextVars
can't leak between test files).

```bash
scripts/run_tests.sh                          # full suite
scripts/run_tests.sh tests/gateway/           # one directory
scripts/run_tests.sh tests/agent/test_foo.py::test_x
scripts/run_tests.sh -v --tb=long             # pass-through pytest flags
```

Testing norms:

- The `_isolate_hermes_home` autouse fixture redirects `HERMES_HOME`; tests
  must never write to the real `~/.hermes/`. Profile tests also mock
  `Path.home()`.
- **No change-detector tests** — don't snapshot data expected to change
  (model catalogs, config version literals, enumeration counts). Assert
  *invariants* (how two pieces of data must relate) instead.
- Anything touching resolution chains, config propagation, security
  boundaries, or file/network I/O should get **E2E validation** with real
  imports against a temp `HERMES_HOME`, not just mocks.
- Skill tests live at `tests/skills/test_<skill>_skill.py`, stdlib + pytest +
  `unittest.mock` only, no live network.

TUI/desktop TypeScript: `npm run typecheck`, `npm run lint`, `npm test`
(vitest) in `ui-tui/`; desktop tests run via the repo-root vitest workspace.

---

## 16. Design Invariants and Known Pitfalls

The condensed checklist that reviews are conducted against:

| Invariant | Consequence of breaking it |
|---|---|
| System prompt byte-stable per conversation | Prompt cache invalidation → multiplied cost |
| Strict message-role alternation; no synthetic mid-loop user messages | Provider errors, broken transcripts |
| Only context compression may alter past context | Same as above |
| Every core tool schema ships on every API call | Core toolset growth is paid by everyone, always |
| Tools exposed only via toolset membership | Registering isn't enabling — wiring is deliberate |
| `get_hermes_home()` everywhere, never `~/.hermes` literals | Hardcoding breaks profiles |
| `.env` = secrets only; behavior lives in `config.yaml` | Raw env-var config is rejected in review |
| Plugins never touch core files | Widen the plugin surface instead |
| Both gateway guards must be bypassed for control/approval commands | Approvals deadlock while an agent runs |
| Handlers return JSON strings | Registry contract |

Additional pitfalls (full list in `AGENTS.md`):

- New interactive menus use `hermes_cli/curses_ui.py`, not
  `simple_term_menu` (rendering bugs in tmux/iTerm2).
- No `\033[K` in spinner code (leaks as literal text under
  prompt_toolkit's `patch_stdout`) — use space padding.
- `_last_resolved_tool_names` in `model_tools.py` is a process-global that
  delegation saves/restores — it may be stale during child agent runs.
- Tool schema descriptions must not name tools from *other* toolsets (they
  may be unavailable → hallucinated calls); add cross-references dynamically
  in `get_tool_definitions()`.
- Before wiring previously-dead code into a live path, E2E-test the real
  resolution chain — unused code was usually dead for a reason.
