# 🐢 paged-proxy (`v3.1` — Universal Whole-Block Cockpit & TurtleNet Swarm)

**`paged-proxy`** is a zero-dependency, single-binary Go reverse proxy and autonomous coding workstation engineered for **8 GB VRAM GPUs** running heavily quantized local LLMs (such as ternary / 1-bit `bonsai` GGUF builds via `llama-server`, LM Studio, or Ollama).

It preserves small-card VRAM with **Virtual Paged KV & Multi-Workspace Page 0 pinning**, runs a lean **8GB Native Coder** with **SAC State Cards**, **`batch_ops`**, **verify-triggered fork retries**, and **grounding receipts**, adds a **0.00 GB VRAM CPU voice stack** (offline Piper TTS + Whisper.cpp STT), **vision resizing**, **persistent BM25 memory & skill playbooks**, a **25-block modular UI** (`//go:embed ui/*`) with **Live Hot-Plug**, **TOTP 2FA + AES-256-GCM Secret Vault**, **Git sandbox + secret scanner**, and **TurtleNet Swarm** mesh discovery over Tailscale.

---

## ✨ Core Capabilities

### 1. Virtual Paged KV, Policies & Telemetry (`1. Live Monitor`)
* **Multi-Workspace Page 0 & Two-Tier Paging (`paging.go`):** Pins system prefixes and workspace symbol ledgers in `Page 0` (`max_cached_workspaces` LRU), archives overflow turns to **Hot RAM** and **Cold Gzip Disk** (`pages/page_*.bin.gz`), records continuity anchors (`pages/workspace_brief.json`), and supports KV checkpoints, pre-edit undo snapshots (`.paged_proxy_undo/`), speculative `<think>` read-ahead caching, and superseded traceback collapsing.
* **BM25 Cross-Page Recall (`recall.go`):** Automatically injects compact `[Recalled Context from Page ...]` snippets from inactive/evicted pages when BM25 score meets `min_score`.
* **Dynamic Policies & Loop Protection (`policies.go`):**
  * **Rule-Based Thinking Budget & Page Rotation:** Scales thinking tokens by VRAM fill ratio; rotates crowded multi-file sessions into the virtual pool.
  * **Dynamic Output Runway:** Raises `max_tokens` up to `attention_window_tokens - prompt_tokens - 256` during file writes to avoid mid-brace truncation.
  * **Semantic Schema Diet:** Pins core coding tools, drops QuickJS `execute` wrappers when direct tools are present, and prunes bulky excess MCP schemas.
  * **Loop Breaker & Pinball Nudge:** Detects repeated tool calls (non-streaming and streaming `delta.tool_calls`), detects `<think>` n-gram loops, and injects pivot cues.
  * **Tool-Call Repair & XML↔JSON Bridge:** Repairs malformed/truncated JSON arguments and bridges XML `<tool>` blocks when needed.
* **Anthropic Messages API Bridge (`anthropic.go`):** Exposes `/v1/messages` (non-streaming and streaming SSE via loopback pipe) routed through the same `/v1/chat/completions` pipeline.
* **Managed Watchdog & Debug Bundle (`watchdog.go`):** Optional `llama-server` process supervision (auto-spawn, exponential backoff 2s→30s, idle VRAM sleep/wake), 200-line ring buffer logs, and redacted diagnostic ZIP export (`/v1/debug-bundle`).

### 2. 8GB Native Coder, SAC & `batch_ops` (`coder.go`, `6. 8GB Coder`)
* **Planner → Worker → Verifier → Auto-Requeue:** Splits tasks into scoped `EDIT` / `READ` subtasks (`JobTask` queue) with structural line-map injection and deterministic syntax/token verification (`.go` AST parse, `.html` `<script>` balance & duplicate `id` checks). Includes deterministic **4–5 file batch fallback** when the planner times out or emits invalid JSON *(after applying `patch_coder.ps1`)*.
* **Surgical Toolset:** `scan_file`, `read_lines`, `replace_lines`, `patch_file` (3-tier exact / whitespace / line-anchor fuzzy matcher), `map_symbols`, `who_calls_this`, `snap_ui` (headless Edge/Chrome screenshot downscaled to 896px), optional `run_cmd` (gated by `coder_enable_run_cmd`), and **`batch_ops`** (up to 7 sequential ops in one turn with short-circuiting on `verify_edit` syntax error or non-zero `run_cmd` exit).
* **SAC State Compaction & Ring-0 Prefix:** When `sac_mode` is enabled, maintains a compact `[SAC STATE CARD]` (goal, verified facts, applied diffs, grounding receipt, next action, live voice steering) and collapses old tool dumps while caching a Ring-0 workshop prefix.
* **Verify-Triggered Fork Retries & Grounding Receipts:** Restores pre-edit snapshots on `verify_edit` failure, forks retries at `temperature` `0.35` and `0.65`, and emits `[GROUNDING RECEIPT]` cards with mood tags (`[happy]`, `[thinking]`, `[alert]`).
* **Prompt Architect — Ask Page (`POST /v1/coder/inspire`):** Supports both `architect` (`<master_prompt>`) and `self_tune` (`<config_patch>`) modes, plus image screenshots and file attachments.
* **Tiered Voice Steering:** Voice chat requests (`X-Voice-Mode: true` or `"voice_mode": true`) hit **Tier-0** (0 GPU tokens for status/test/undo queries), **Tier-1** (preemptive check-in & live steering queued into an active Coder run), or **Tier-2** (direct reply with `thinking_budget: 0`).

### 3. 0.00 GB VRAM Voice & Vision (`audio.go`, `vision.go`)
* **Offline CPU Audio:** Uses local **Piper TTS** (`audio_bin/piper/piper.exe` + `en_US-lessac-medium.onnx`) and **Whisper.cpp STT** (`audio_bin/whisper/whisper-cli.exe` + `ggml-base.en.bin`) on CPU so **0.00 GB VRAM** is consumed. Automatically strips `<think>`, fenced code blocks, mood tags, and markdown before speech synthesis.
* **Optional API Audio Mode:** Switch `audio_mode` to `"api"` to forward `/v1/audio/speech` and `/v1/audio/transcriptions` to any OpenAI-compatible audio server using a secret from Vault or environment (`audio_api_key_secret`).
* **Pure-Go Vision Preprocessing:** Proportionally bilinear-resizes PNG/JPEG data URLs and re-encodes as JPEG (quality 85; max **896px** for Coder/Architect/Watch Screen and **1024px** for outbound chat), while `StripOldImages` scrubs earlier turns' `image_url` blocks to protect KV context.

### 4. Persistent Memory, Lessons & Skill Playbooks (`memory.go`)
* **Workshop Memory (`pages/memory.json`):** BM25-ranked, secret-scrubbed long-term facts (up to 500 entries) with automatic extraction of `"remember that ..."` and `"note that ..."` statements.
* **Per-Workspace Lessons & Skill Playbooks:** Logs failure/verification lessons to `.paged_proxy_undo/lessons.md`, distills reusable workflows into `.paged_proxy_undo/skills/*.md` with trigger keywords and usage tracking, and supports memory curation (Jaccard `>= 0.78` deduplication and 14-day stale skill archival to `skills/archive/`).

### 5. Whole-Block Modular UI, Tamagotchi & Page Avatar (`ui/`)
* **25 Atomic Blocks Across 7 Tabs:** Loaded from `ui/blocks/layout.json` and composed by Go from `//go:embed ui/*` (with legacy `dashboard.html` fallback).
* **Live Workspace Hot-Plug:** Toggle via `?ui_hotplug=1` / `?ui_hotplug=0` (or the `ui_hotplug=1` cookie) and optional `?ui_repo=<name>` to serve `ui/` directly from disk with `Cache-Control: no-store`.
* **UI Block Studio (`2. Settings & Tuning`):** Toggle, reorder, move blocks across zones/tabs, apply presets (`Full Cockpit`, `Focused Coder`, `Swarm Ops`), or bake/remove HTML blocks on disk.
* **Interactive Companions:** Includes `shell-tamagotchi.html` (Fuel/Energy/XP terrarium), `matrix.js` (4-state think-stream canvas), and `page-avatar.html` (tri-mode docked 2D ghost-turtle / optional 3D VRM avatar served from disk at `ui/avatar/` with Hold-to-Talk voice, Watch Screen, and Memory Drawer).

### 6. Security, Vault, Git Sandbox & GGUF Audit (`remote_auth.go`, `vault.go`, `template_audit.go`, `alerts.go`)
* **TOTP 2FA Remote Gate:** RFC 6238 TOTP with pure-Go QR SVG generator (Versions 1–10, ECC-L), non-localhost lock screen, 5-failure / 5-minute rate limiter, and HMAC-signed 24h cookies persisted in `2fa_sessions.json`.
* **AES-256-GCM Secret Vault:** Encrypted at rest in `vault.enc` (key derived via `SHA-256(totp_secret + ":vault")`), gated by 2FA, with a **hardcoded 5-minute minimum unlock TTL floor** and live KV-page secret scrubbing.
* **Git Repo Sandbox (`turtle-agent-work`):** Clones (or forks via `gh`) repos into `workspaces_dir`, supports sync to `origin`, hard reset, commit, and push. Pre-commit/diff scanner blocks private keys, OpenAI/API keys (`sk-`), Stripe live keys, GitHub PATs, AWS `AKIA` keys, Google `AIza` keys, and long `Bearer` tokens (excluding `selftest.go` and `*_test.go`).
* **GGUF Chat-Template Auditor:** Reads `tokenizer.chat_template` from `/api/v0/models`, `/props`, `/v1/models`, or directly from local GGUF headers in LM Studio model folders; detects dialect (`ChatML / Qwen / Bonsai`, `Llama-3`, `Gemma`, `Mistral`, `DeepSeek`, `Custom`) and flags jailbreak/override phrases, assistant prefills, markdown image links, and external URLs.
* **Mobile Push Alerts:** Dispatches `ntfy`, `discord`, or `telegram` alerts on `on_task_complete`, `on_blocked_or_loop`, `on_watchdog_restart`, and `on_2fa_or_vault_access`.

### 7. `TurtleNet Swarm` (`turtlenet.go`, `7. TurtleNet`)
* **Hybrid Mesh Discovery:** Combines a private self-owned GitHub beacon (`turtlenet-peers.json`), local `tailscale status --json`, and manual peer URLs.
* **Direct Offload & Peer Sandboxing:** Delegates `/v1/coder/run` and `/v1/coder/inspire` via `target_node`. Requests from Tailscale CGNAT (`100.64.0.0/10`) presenting `Authorization: Bearer <turtlenet_token>` are sandboxed strictly to `/v1/turtlenet/ping`, `/v1/coder/run`, `/v1/coder/inspire`, and `/v1/chat/completions` (all other routes return `403 Forbidden`).

---

## 🛠️ Windows Build & Launch Instructions

**Requirements:** Go **1.22+** (`go.mod`), `git` (for repo sandbox / pre-bake). Zero external Go module dependencies.

> **Note:** A `build.bat` script is not currently committed to the repository. You can build directly with `go build` or create the helper `build.bat` below.

### Direct Commands (PowerShell / cmd)
```powershell
# Optional: regenerate turtle.ico and Windows resource_windows_amd64.syso
go generate

# Build single binary
go build -o paged_proxy.exe .

# Run the built-in 30-check end-to-end self-test suite
.\paged_proxy.exe -self-test

# Launch (auto-discovers :8081 llama-server, :1234 LM Studio, or :11434 Ollama)
.\paged_proxy.exe


Optional build.bat Helper
Bat
@echo off
setlocal
echo [paged-proxy] Running go generate (icon resource)...
go generate
if errorlevel 1 exit /b %errorlevel%

echo [paged-proxy] Building paged_proxy.exe...
go build -o paged_proxy.exe .
if errorlevel 1 exit /b %errorlevel%

echo [paged-proxy] Running 30-check self-test...
.\paged_proxy.exe -self-test
if errorlevel 1 exit /b %errorlevel%

echo [paged-proxy] Build and self-tests passed! Run paged_proxy.exe to start.
CLI Flags (main.go)
Flag	Default	Description
-listen	"" (uses config :8080)	Override HTTP listen address from paged_proxy.json
-backend	"" (uses config "auto")	Override upstream backend URL from paged_proxy.json
-config	"" (./paged_proxy.json or beside .exe)	Explicit path to paged_proxy.json
-self-test	false	Run the 30-check built-in self-test suite in selftest.go and exit
Open http://localhost:8080 after launch.
🌐 HTTP Endpoints
Category	Method(s) & Path	Notes
UI & Assets	GET /, GET /manifest.json, GET /ui/*, GET|HEAD /ui/avatar/*	Modular cockpit; ?ui_hotplug=1|0 & ?ui_repo=<name> toggle disk hot-plug; /ui/avatar/* serves local VRM/Three.js files
UI Block Studio	GET|POST /v1/ui/blocks	action: save_layout, bake_block, remove_block
Inference Proxy	POST /v1/chat/completions, POST /chat/completions	Map-Reduce, Agent, FastPath/Passthrough, Voice Tiers 0/1/2
Anthropic Bridge	POST /v1/messages	Translates to/from /v1/chat/completions (sync & SSE)
Health & Telemetry	GET /health, GET /stats, GET /v1/status, GET /v1/events	/v1/events is the live SSE phase & speedometer stream
Paging & Undo	GET|POST /v1/pages, GET /v1/workspace/files, GET|POST /v1/checkpoints, GET|POST /v1/undo	/v1/pages actions: evict, restore, prebake; /v1/checkpoints: save, rewind
Control & Diagnostics	GET|POST /v1/sleep, GET|POST /v1/wake, POST /v1/abort, POST /nudge, GET /v1/debug-bundle, POST /v1/alerts/test	Sleep/wake GPU, cancel active requests, trigger loop nudge, download redacted ZIP
Config & Tuning	GET|POST|PUT /v1/config, POST /v1/ask-turtle, GET|POST /v1/autoconfig, GET /v1/inspect-template	/v1/config redacts totp_secret, turtlenet_github_token, turtlenet_token; /v1/inspect-template takes ?backend=&gguf_path=
8GB Native Coder	POST /v1/coder/run, POST /v1/coder/stop, POST /v1/coder/inspire, GET /v1/coder/last-run, POST /v1/coder/clear	run streams SSE; run/inspire accept target_node for TurtleNet offload; last-run/clear mounted on outer mux in main.go
Voice (CPU)	GET /v1/audio/status, POST /v1/audio/speech, POST /v1/audio/transcriptions	Offline Piper/Whisper or API mode; transcriptions accept multipart or JSON base64
Memory & Skills	GET|POST|DELETE /v1/memory	GET params: q, repo, kind, limit; POST accepts action: "curate" or kind: "memory"|"lesson"|"skill"
2FA & Vault	GET|POST /v1/2fa/setup, POST /v1/2fa/verify, GET /v1/vault/status, POST /v1/vault/unlock, POST /v1/vault/lock, GET|POST /v1/vault/secrets	Timed AES-256-GCM vault requires active TOTP 2FA
Git Sandbox	GET|POST /v1/projects/import, GET|POST /v1/projects/diff, POST /v1/projects/push	push body supports push, reset, sync, confirm
TurtleNet Swarm	GET|HEAD /v1/turtlenet/ping, POST /v1/turtlenet/announce, GET /v1/turtlenet/peers, POST /v1/turtlenet/config	Tailscale bearer-token peers sandboxed to ping, coder/run, coder/inspire, chat/completions
Catch-All	* (e.g. GET /v1/models)	Reverse-proxied to resolved backend (GET /v1/models triggers background cold-page restore)
Note: handleMemory checks r.URL.Path == "/v1/memory/curate", though Routes() only registers /v1/memory; invoke curation via POST /v1/memory with {"action":"curate","repo":"<name>"}.
⚙️ paged_proxy.json Configuration Reference
Auto-created on first run and hot-reloaded whenever the file's modification time changes (config.go).
Section / Key	Default	Purpose
listen	":8080"	HTTP bind address
backend / backends	"auto" / []	Single backend ("auto" probes :8081, :1234, :11434) or pool
active_profile	"bonsai-27b-8gb"	Fallback model profile (bonsai-27b-8gb, qwen3-coder, deepseek-r1-distill, gemma-llama-mistral, fast-small-model)
attention_window_tokens	16384	Active VRAM context ("auto" or 0 auto-detects via /props or /slots)
virtual_pool_multiplier / max_virtual_tokens	16 / 262144	Virtual paged pool size (attention_window_tokens * multiplier)
attention_sinks_tokens / max_pinned_chars	2048 / 3000	Pinned Page 0 / system prompt budget
page_chars / overlap_chars / max_hit_pages / max_merge_chars	18000 / 1500 / 4 / 16500	Map-Reduce document pagination and extract merge limits
page_max_tokens / max_tokens / disable_page_thinking	1536 / -1 / true	Generation caps for map-reduce & proxy requests
temperature / timeout_seconds	0.0 / 600	Upstream sampling & HTTP header/request timeout
sac_mode	true	Enables [SAC STATE CARD] compaction in 8GB Coder
tool_format_bridge	"auto"	"auto", "native_json", "xml_to_json", "json_to_xml"
max_cached_workspaces / workspaces_dir	4 / "workspaces"	LRU workspace pools & Git sandbox directory
max_full_write_lines / idle_prebake_seconds	150 / 15	Full-file rewrite guard & idle git-diff pre-baking interval
dashboard_file / support_url	"" / "https://resouler.github.io"	Optional legacy HTML override & footer link
profiles / routes	5 built-ins / []	Regex model profiles & pattern-based routing with fallback & API keys
security	remote_2fa_enabled: false, vault_unlock_ttl_minutes: 60, vault_file: "vault.enc"	TOTP 2FA gate & Vault settings (TTL has a hardcoded >= 5 min floor)
alerts	enabled: false, provider: "ntfy", webhook_url: "https://ntfy.sh"	Push notifications (ntfy, discord, telegram) & 4 event toggles
agent_mode	enabled: true, expose_paged_scan_tool: true, sliding_window_char_budget: 16500, tool_output_max_chars: 4500, workspace_map_max_chars: 1200, routine_think_budget: 1536, debug_think_budget: 4096, nudge_on_loop: true, nudge_ngram_size: 8, nudge_repeat_threshold: 3, max_self_heal_retries: 2	Plus 8GB Coder tuning: coder_max_steps (60), coder_think_char_limit (8500), coder_steps_per_job (10), coder_max_attempts (2), coder_repetition_penalty (1.12), coder_presence_penalty (0.4), coder_loop_chars (120), coder_loop_repeats (4), coder_planner_max_tokens (2048), coder_enable_planner (true), coder_enable_run_cmd (false), coder_worker_style, coder_planner_style, coder_retry_template
v3_part2	pinned_page0: true, hot_ram_pages: 2, cold_disk_zstd: true, pages_dir: "pages", stats_file: "stats.json", passthrough_mode: false, server_exe: "", server_args: [], idle_vram_sleep_minutes: 15	Plus nested bm25_cross_page_recall, thinking_policy, semantic_schema_diet, loop_breaker
simulacrum_oracle	enabled: false, daily_limit: 20, lessons_file: "LESSONS.md"	Optional oracle quota/lessons config fields
turtlenet_*	empty	turtlenet_github_repo, turtlenet_github_token, turtlenet_peers, turtlenet_token
audio_*	audio_mode: "offline", audio_bin/piper/..., audio_bin/whisper/...	Offline Piper/Whisper paths + optional audio_api_base_url, audio_api_key_secret, audio_api_voice
📁 Project Architecture & Module Map
paged-proxy/
├── go.mod                  # module paged_proxy (go 1.22, zero external deps)
├── main.go                 # CLI flags, backend auto-discovery, server & graceful shutdown
├── config.go               # paged_proxy.json hot-reload persistence, profiles, StatsStore
├── handlers.go             # Router, //go:embed ui/* composer, Hot-Plug, FIFOQueue, SSE, proxy
├── paging.go               # Map-Reduce, Page 0, Hot/Cold gzip paging, checkpoints, undo, prebake
├── policies.go             # Thinking/rotation, output runway, schema diet, loop breaker, JSON/XML bridge
├── coder.go                # 8GB Coder, Planner/Verifier, batch_ops, SAC, fork retries, voice steering
├── anthropic.go            # /v1/messages Anthropic-to-OpenAI bridge (sync & SSE)
├── audio.go                # 0.00 GB VRAM CPU Piper TTS & Whisper.cpp STT (+ API audio mode)
├── vision.go               # Pure-Go bilinear resize/JPEG encode & history image scrubbing
├── memory.go               # BM25 memory store, lessons, skill playbooks & curator
├── recall.go               # Cross-page BM25 associative recall
├── remote_auth.go          # RFC 6238 TOTP 2FA, pure-Go QR SVG, rate limiter & lock middleware
├── vault.go                # AES-256-GCM secret vault, Git sandbox & pre-commit secret scanner
├── turtlenet.go            # Tailscale mesh probe, GitHub beacon registry & peer sandboxing
├── template_audit.go       # GGUF header metadata reader & chat_template security auditor
├── alerts.go               # ntfy / Discord / Telegram push alert dispatcher
├── watchdog.go             # Managed llama-server supervisor, LogRing & debug bundle ZIP
├── selftest.go             # 30-check built-in end-to-end self-test suite (-self-test)
├── gen_icon.go             # //go:build ignore generator for turtle.ico & Windows .syso
├── dashboard.html          # Embedded legacy single-file fallback dashboard
└── ui/
    ├── index.html          # Structural shell & Page Matrix canvas
    ├── styles.css          # Dark cockpit, Tamagotchi, hood drawers & Avatar dock styles
    ├── matrix.js           # 4-state Enlightened Think-Stream Page Matrix
    ├── app.js              # Frontend controller, SSE, Coder, Block Studio, TurtleNet, Tamagotchi
    └── blocks/
        ├── layout.json     # Active preset, 7 tabs & ordered 25-block manifest
        └── *.html          # 25 atomic whole-block UI modules (incl. page-avatar & shell-tamagotchi)
🧪 Built-In 30-Check Self-Test Suite (-self-test)
This repository ships an embedded self-test runner in selftest.go (run via .\paged_proxy.exe -self-test; there are no *_test.go files):
01 Config load & hot-reload · 02 Map-Reduce compatibility · 03 Page 0 pinned prefix & rotation · 04 Two-tier Hot RAM & gzip cold disk · 05 BM25 cross-page recall · 06 Rule-based thinking budget & rotation · 07 Semantic MCP schema diet · 08 Loop breaker & Pinball Nudge · 09 FIFO queue & disconnect cancel · 10 Anthropic /v1/messages bridge · 11 Checkpoints, sleep/wake & debug ZIP · 12 Modular profiles & proportional n_ctx · 13 Multi-model routing & fast path · 14 XML↔JSON tool bridge & JSON repair · 15 Streaming delta.tool_calls loop breaker · 16 Multi-workspace Page 0 & emergency abort · 17 Chat-template security auditor · 18 Traceback collapse, 2-step undo & output runway · 19 Ask Turtle NL config tuner · 20 TOTP 2FA QR & remote gate · 21 Git sandbox & secret scanner · 22 2FA-locked AES-256-GCM vault & TTL floor · 23 Mobile push alert dispatcher · 24 Streaming paged_scan_file & tool whitelist · 25 Early SSE keepalive headers · 26 Sandbox remote sync & selftest.go exclusion · 27 batch_ops pipeline & short-circuit · 28 SAC state compaction · 29 Tier-0 voice fast path (0 GPU hits) · 30 Skill playbook distillation & recall.
