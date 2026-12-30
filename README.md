# 🐢 paged-proxy (`v3.1` — Universal Whole-Block Cockpit & TurtleNet Swarm)

**`paged-proxy`** is a zero-dependency, single-binary Go reverse proxy and autonomous coding workstation engineered for **8 GB VRAM GPUs** running extreme-quantization local models (such as 1-bit `PTQ1_0` / `bonsai` GGUF builds via `llama.cpp` / `ik_llama.cpp`).

It eliminates KV-cache thrashing with **Page 0 Workspace Pre-baking**, orchestrates multi-step **Planner → Verifier → Auto-Requeue** coding runs natively on 8 GB cards, embeds a **100% Whole-Block Modular UI** (`//go:embed ui/*`) with **Live Workspace Hot-Plug**, and connects multiple rigs over **Tailscale + Private GitHub Beacon Discovery (`TurtleNet Swarm`)**.

---

## ✨ Core Architecture & Features

### 1. Virtual Paged KV & VRAM Telemetry (`1. Live Monitor`)
* **262K+ Virtual Paged Context:** Pins static repository trees and structural line maps in **Page 0** so consecutive turns reuse cached KV prefixes instead of re-prefilling thousands of tokens.
* **Turn X-Ray & Lifetime Savings:** Real-time TTFT, tokens/sec, prompt-cache hit rates, and cumulative token/time savings.
* **Multi-Workspace Page 0 & Checkpoints:** Switch active workspace slots, inspect virtual KV pages, and trigger one-click GPU sleep/wake or generation aborts from the sticky quickbar.

### 2. 8GB Native Coder & `Ask Page 🐢` Prompt Architect (`6. 8GB Coder`)
* **4-Tool Surgical Engine (Zero Heavy Agent Bloat):** Equips small local models with `list_files`, `read_file`, `search_text`, and `replace_lines` / `patch_file`, bounded by live `<think>` loop guards and character budgets.
* **Multi-Job Planner, Verifier & Auto-Requeue:** Breaks complex requests into scoped subtasks (`EDIT` and `READ` modes) with a horizontal **Job Slider** (`⏳ Queued`, `⚡ Running`, `🔄 Retrying`, `✅ Done`, `❌ Failed`) and deterministic line-level verification.
* **`✨ Prompt Architect — Ask Page 🐢`:** Conversational prompt-engineering drawer injected with live workspace structure and last-run error traces—emitting ready-to-run `<master_prompt>` blocks with one-click **Load into Master Prompt** or **Load & Run Now**.
* **2-Tier `Under the Hood` Tuning:** Live inspection and persistence of Planner, Worker, and Architect system prompts, token limits, and loop thresholds in `paged_proxy.json`.

### 3. 100% Whole-Block Modular UI & Hot-Plug Studio (`ui/blocks/`)
* **Atomic Lego Architecture:** Every header, quickbar, tab bar, card, and footer (`23` blocks across `7` tabs) lives in `ui/blocks/*.html`, composed by Go from `ui/blocks/layout.json`.
* **Live Workspace UI Hot-Plug (`🔌 Hot-Plug UI: ON`):** Serves `ui/` directly from your active sandbox workspace on disk—allowing `8GB Coder` to modify UI modules and preview changes on browser refresh without recompiling `paged_proxy.exe`.
* **UI Block Studio (`2. Settings & Tuning`):** Toggle blocks on/off, reorder across tabs, switch layout presets, or bake/remove whole HTML blocks on disk.
* **Enlightened Page Matrix:** Interactive 4-state canvas animation (full-screen surge on refresh, side-gutter boost on tab switch, and luminescent cyan-gold rain fed by live `<think>` stream tokens).

### 4. Git Repo Sandbox & AES-256-GCM Secret Vault (`4. Project` & `5. Vault`)
* **Isolated Sandbox Branch (`turtle-agent-work`):** Clones repositories into dedicated workspaces, auto-detects `origin` URLs, scans diffs for accidental API keys/secrets before pushing, and supports one-click **Sync to Origin**, **Reset Branch**, **Commit Locally**, and **Commit & Push**.
* **Timed 2FA-Locked Secret Vault:** Stores API keys and tokens encrypted at rest with **AES-256-GCM**, gated by TOTP 2FA and configurable auto-lock TTL.

### 5. `TurtleNet Swarm` — Hybrid Tailscale & GitHub Beacon Mesh (`7. TurtleNet`)
* **Zero-Config Self-Owned Discovery:** Your own nodes publish encrypted Tailscale endpoints, GPU/VRAM headroom, active models, and `.exe` uptime to a private GitHub beacon (`turtlenet-peers.json`).
* **Direct Tailscale WireGuard Offload:** Prompts, status probes, and `target_node` Coder delegations travel directly peer-to-peer over Tailscale.
* **Strict Remote Peer Sandboxing:** Authenticated Tailscale peers (`Authorization: Bearer <TurtleNetToken>`) can query `/v1/turtlenet/ping` and offload inference/coder jobs, while `/v1/vault/*`, `/v1/projects/*`, `/v1/config`, and `/v1/ui/blocks` remain strictly locked (`403 Forbidden`) to localhost/2FA.

---

## 🚀 Quick Start

### Build from Source (Go 1.24+)
```bash
git clone https://github.com
cd paged-proxy
go build -o paged_proxy.exe .
./paged_proxy.exe
```

### Run Automated Self-Tests
```bash
go test -v ./...
```

### Open the Cockpit
Navigate to **`http://localhost:8080`** in your browser:
1. Configure your upstream `llama.cpp` / OpenAI-compatible server URL and model profiles in **`3. Profiles, Security & Guide`**.
2. Clone or select a repository in **`4. Project`** (checks out `turtle-agent-work` safely).
3. Open **`6. 8GB Coder`**, click **`Ask Page 🐢`** to architect a scoped prompt, and click **`⚡ Load & Run Now`**.

---

## 📁 Project Structure

```text
paged-proxy/
├── main.go                 # Entry point & server lifecycle
├── config.go               # Single-source-of-truth config persistence (paged_proxy.json)
├── handlers.go             # HTTP router, //go:embed ui/* composer, Hot-Plug & telemetry
├── proxy.go                # Paged KV prefix cache & upstream streaming proxy
├── coder.go                # 8GB Native Coder, Planner/Verifier loop & Ask Page Architect
├── turtlenet.go            # Tailscale mesh probe, GitHub beacon registry & peer sandboxing
├── vault.go                # AES-256-GCM secret vault, TOTP 2FA & Git workspace sandbox
├── selftest.go             # End-to-end HTTP, security & regression test suite
└── ui/
    ├── index.html          # Structural shell & Page Matrix canvas
    ├── styles.css          # Dark cockpit theme, .hood-drawer glow & job slider styles
    ├── matrix.js           # 4-state Enlightened Think-Stream Page Matrix
    ├── app.js              # Frontend controller, SSE streams & Block Studio client
    └── blocks/
        ├── layout.json     # Active presets, tab definitions & ordered block manifest
        └── *.html          # 23 atomic whole-block UI modules
```

---

## 🛡️ Security Model
* **Local-First Control Plane:** Vault management, configuration writes, Git push/reset actions, and UI block baking require local access + TOTP 2FA unlock.
* **Pre-Push Secret Scanner:** Every workspace diff is scanned for high-entropy tokens, private keys, and credentials before `git push` is allowed.
* **Zero-Identity Friend Sharing:** Remote Tailscale peers authenticate solely with a scoped swarm bearer token and cannot access your Vault, local config, or GitHub credentials.

