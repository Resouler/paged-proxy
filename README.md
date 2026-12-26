# 🐢 `paged_proxy` (`v3.1` — Universal Lego Block)

**OS-Style Paged KV-Cache Middleware, 4-Tab Control Console & Sovereign Security Layer for Local LLMs (`llama.cpp`, LM Studio, Ollama)**

`paged_proxy` gives consumer GPUs (`8 GB` VRAM and up) a **`262k–1M+` virtual KV context window** while keeping active attention locked inside a fast local VRAM slot (`16k` default for `Bonsai-2.5 27B`). Built as a single, zero-dependency Go binary with an embedded 4-tab web dashboard.

---

## ✨ Key Capabilities (`v3.1`)

- **Paged Virtual KV Memory (`262k–1M+` Tokens):** Pins `Page 0` (system prompt + repo map) in VRAM, swaps conversation pages to Hot RAM + async `gzip` disk tiers, and retrieves relevant history via cross-page BM25 associative recall.
- **Modular Model Profiles & Multi-Backend Routing:** Ships zero-config for `Bonsai-2.5 27B` (`8 GB` VRAM) with built-in presets (`Qwen3-Coder`, `DeepSeek-R1`, `Gemma / Llama / Mistral`, `Fast Small Model`), proportional `n_ctx` auto-scaling, and concurrent multi-model routing.
- **Agent Reliability & "Invisible Magic" Shields:**
  - **Semantic MCP Schema Diet:** Prunes unused tool definitions per turn to save thousands of prompt tokens.
  - **XML <-> OpenAI JSON Tool Bridge & JSON Auto-Repair:** Prevents local model formatting crashes in Cline, Roo Code, and OpenCode.
  - **Streaming Loop Circuit Breaker & Pinball Nudge:** Detects repetitive reasoning or tool-call loops in real time and pivots automatically.
  - **Superseded Traceback Cleaner & 2-Step Confirmed File Undo:** Keeps active context razor-sharp and snapshots files before agent edits.
  - **Ask Turtle 🐢 (`POST /v1/ask-turtle`):** Tune settings in plain English with live config diff previews.
- **Sovereign Security & Mobile Universal Remote:**
  - **GGUF Chat-Template Security Auditor (`GET /v1/inspect-template`):** Scans embedded Jinja2 templates for hidden instructions or jailbreak prefills.
  - **Tailscale + RFC 6238 TOTP 2FA Lock Screen:** Control your home rig safely from your phone (`Wake/Sleep GPU`, `Abort Generation`, `Checkpoints`) with inline SVG QR setup.
  - **Timed 2FA-Locked AES-256-GCM Secret Vault:** Protects `.env` and API keys behind a rolling authenticator code (hardcoded `>= 5` min floor) and scrubs secrets from KV caches and logs.

---

## 🚀 Quickstart

1. Download **`paged_proxy.exe`** from [Releases](../../releases) (or build from source with `go build -ldflags="-s -w" -o paged_proxy.exe .`).
2. Start your local model server (`llama-server`, LM Studio, or Ollama) and launch `paged_proxy.exe`.
3. Open the **4-Tab Dashboard** at **`http://127.0.0.1:8080`**.
4. Point your coding agent (**OpenCode**, **Cline**, **Roo Code**, or **Claude Code**) to:
   - **OpenAI-Compatible Base URL:** `http://127.0.0.1:8080`
   - **Anthropic-Compatible Base URL:** `http://127.0.0.1:8080`

### Verify Build & All 23 Subsystems
```bash
.\paged_proxy.exe --self-test
```

---

## 🌐 Roadmap: `TurtleNet` (`v4.0`)
Next up: opt-in peer-to-peer citizen-science AI research, collaborative indie game & anime episode shards, and **HELP WANTED 🐢📋** human-specialist bounty boards. See `docs/TURTLENET_V4_VISION.md`.

---

## ☕ Support the Project
Enjoying `paged_proxy`? [**Turtle Me a Coffee 🐢☕**](https://resouler.github.io)
