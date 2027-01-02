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