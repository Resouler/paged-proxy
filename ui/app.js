const $ = (id) => document.getElementById(id);

let sleeping = false;
let latestCkpt = '';
let pendingUndoId = '';
let currentCfg = null;

let coderAbortCtrl = null;
let coderCurThinkEl = null;
let coderCurTextEl = null;
let coderStepStart = 0;
let coderTraceEvents = [];
let coderTraceMeta = { repo: '', model: '', prompt: '', startedAt: '' };
let coderJobs = [];
let coderSelectedJobId = '';
let inspirerMessages = [];
let inspirerAttachedImage = null;
let inspirerAttachedFiles = [];
let lastMasterPrompt = '';
let pendingTurtlePatch = null;

let studioLayout = null;
let studioSource = 'embedded';
let tabBannerTimer = null;
let turtleNetOnlineCount = 0;
let tamaReplaying = false;
let tamaLastTokensServed = null;
let tamaLastPrebakeCount = null;
let tamaLastPeerOnline = null;
let tamaSeenDoneJobs = new Set();

function escapeHtml(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function toast(msg) {
  const el = $('toast');
  if (!el) return;
  el.textContent = msg;
  setTimeout(() => {
    if (el.textContent === msg) el.textContent = '';
  }, 3500);
}

function showTabBanner(msg, kind = 'ok', ms = 4500) {
  const el = $('tabActionBanner');
  if (!el) return;
  const cls = kind === 'bad' ? '--bad' : (kind === 'accent' ? '--accent' : '--ok');
  el.className = 'tab-action-banner ' + cls;
  el.textContent = msg;
  el.style.display = 'inline-flex';
  if (tabBannerTimer) clearTimeout(tabBannerTimer);
  tabBannerTimer = setTimeout(() => {
    el.style.display = 'none';
    el.textContent = '';
  }, ms);
}

function formatUptime(sec) {
  const total = Math.max(0, Math.floor(Number(sec) || 0));
  const days = Math.floor(total / 86400);
  const hrs = Math.floor((total % 86400) / 3600);
  const mins = Math.floor((total % 3600) / 60);
  if (days > 0) return `${days}d ${hrs}h`;
  if (hrs > 0) return `${hrs}h ${mins}m`;
  return `${mins}m`;
}

function getCookie(name) {
  const m = document.cookie.match(new RegExp('(?:^|; )' + name.replace(/([.$?*|{}()[\]\\/+^])/g, '\\$1') + '=([^;]*)'));
  return m ? decodeURIComponent(m[1]) : '';
}

function isUiHotPlugOn() {
  return getCookie('ui_hotplug') === '1';
}

function syncHotPlugBadge() {
  const btn = $('hotplugToggleBtn');
  const on = isUiHotPlugOn();
  if (btn) {
    btn.textContent = on ? '🔌 Hot-Plug UI: ON' : '🔌 Hot-Plug UI: OFF';
    btn.classList.toggle('active', on);
  }
  const badge = $('studioSourceBadge');
  if (badge) {
    const label = studioSource === 'workspace-hotplug' ? 'workspace-hotplug' : (on ? 'workspace-hotplug (pending)' : 'embedded');
    badge.textContent = 'Source: ' + label;
    badge.className = 'hotplug-badge' + ((studioSource === 'workspace-hotplug' || on) ? ' active' : '');
  }
}

function toggleUiHotPlug() {
  if (isUiHotPlugOn()) {
    document.cookie = 'ui_hotplug=; path=/; max-age=0; SameSite=Lax';
    toast('Hot-Plug UI disabled — reloading embedded UI...');
  } else {
    document.cookie = 'ui_hotplug=1; path=/; SameSite=Lax';
    toast('Hot-Plug UI enabled — reloading workspace UI...');
  }
  setTimeout(() => window.location.reload(), 200);
}

function switchTab(tabId) {
  document.querySelectorAll('.tab-btn').forEach(b => b.classList.toggle('active', b.dataset.tab === tabId));
  document.querySelectorAll('.tab-panel').forEach(p => p.classList.toggle('active', p.id === tabId));
  if (typeof window.boostPageMatrix === 'function') {
    window.boostPageMatrix(1500);
  }
}

function jumpAskPage() {
  switchTab('tab6');
  const box = $('coderInspirerBox');
  if (box) box.open = true;
  setTimeout(() => {
    const inp = $('inspirerInput');
    if (inp) inp.focus();
  }, 60);
}
window.jumpAskTurtle = jumpAskPage;

function deepMergeObj(target, patch) {
  const out = Object.assign({}, target);
  for (const k of Object.keys(patch || {})) {
    const pv = patch[k];
    if (pv && typeof pv === 'object' && !Array.isArray(pv) && out[k] && typeof out[k] === 'object' && !Array.isArray(out[k])) {
      out[k] = deepMergeObj(out[k], pv);
    } else {
      out[k] = pv;
    }
  }
  return out;
}

/* ==================== LIVE MONITOR & TELEMETRY ==================== */

async function fetchStatus() {
  const r = await fetch('/v1/status');
  if (!r.ok) return;
  const s = await r.json();
  sleeping = !!s.gpu_sleeping;
  if ($('profileSub')) {
    $('profileSub').textContent = `Active Profile: ${s.active_profile || 'bonsai-27b-8gb'} · ${s.attention_window_tokens || 16384} VRAM -> ${s.max_virtual_tokens || 262144} Paged`;
  }
  if ($('modePill')) $('modePill').textContent = 'mode: ' + s.active_mode;
  if ($('phasePill')) $('phasePill').textContent = 'Phase: ' + (s.live_phase || 'Idle');
  if ($('gpuPill')) {
    $('gpuPill').textContent = sleeping ? 'GPU: SLEEPING' : (s.gpu_busy ? 'GPU: BUSY' : 'GPU: IDLE');
    $('gpuPill').className = 'pill ' + (sleeping ? 'bad' : (s.gpu_busy ? 'busy' : 'idle'));
  }
  if ($('qPill')) $('qPill').textContent = 'Queue: ' + (s.queue_depth || 0);
  if ($('nodePill')) $('nodePill').textContent = `Node: ${s.active_node || 'local'} (${turtleNetOnlineCount} online)`;
  if ($('uptimePill')) $('uptimePill').textContent = 'Uptime: ' + formatUptime(s.uptime_seconds);
  if ($('sleepBtn')) $('sleepBtn').textContent = sleeping ? 'Wake GPU' : 'Sleep GPU';

  const attMax = s.attention_window_tokens || 16384;
  const attPct = Math.min(100, Math.round((s.est_attention_tokens / attMax) * 100));
  if ($('attVal')) $('attVal').textContent = `${s.est_attention_tokens} / ${attMax} tok (${attPct}%)`;
  if ($('attBar')) {
    $('attBar').style.width = attPct + '%';
    $('attBar').className = 'bar-fill' + (attPct >= 75 ? ' warn' : '');
  }
  if ($('attSub')) {
    $('attSub').textContent = `Page 0: ${s.page0_tokens || 0} tok | Sinks: ${s.current_sink_chars}c | Window: ${s.current_sliding_window_chars}c`;
  }

  const x = s.last_turn_xray || {};
  if ($('xrayRule')) $('xrayRule').textContent = x.policy_rule || 'idle';
  if ($('xraySub')) {
    $('xraySub').textContent = `Pinned: ${x.pinned_prefix_tokens || 0} | Recalled: ${x.recalled_context_tokens || 0} | Chat: ${x.active_chat_tokens || 0} | Pruned MCP: ${x.pruned_schema_tokens || 0} | ThinkCap: ${x.thinking_cap_applied || 0}`;
  }

  const ls = s.lifetime_stats || {};
  if ($('lifeVal')) $('lifeVal').textContent = `${ls.tokens_served || 0} tok served`;
  if ($('lifeSub')) {
    $('lifeSub').textContent = `Prefill Saved: ${(ls.prefill_sec_saved || 0).toFixed(1)}s | Avg: ${(ls.avg_tok_per_sec || 0).toFixed(1)} tok/s | Nudges: ${s.nudge_events_triggered} | Tracebacks Cleaned: ${s.tracebacks_collapsed || 0}`;
  }

  const wss = s.workspaces || [];
  if ($('wsBody')) {
    $('wsBody').innerHTML = wss.length
      ? wss.map(w => `<tr><td>${escapeHtml(w.workspace_id)}</td><td><code>${escapeHtml((w.page0_hash || '').slice(0, 10))}</code></td><td>${w.page0_tokens}</td><td>${escapeHtml(w.latest_page_id || '-')}</td></tr>`).join('')
      : '<tr><td colspan="4" style="color:var(--muted)">No workspaces initialized yet.</td></tr>';
  }
  const pbf = s.prebaked_files || [];
  if ($('prebakedFilesBody')) {
    $('prebakedFilesBody').innerHTML = pbf.length
      ? pbf.map(f => `<tr><td><code>${escapeHtml(f.path)}</code></td><td>${f.tokens || 0}</td><td><span class="badge green">${escapeHtml(f.status || 'Pinned in Page 0')}</span></td></tr>`).join('')
      : '<tr><td colspan="3" style="color:var(--muted)">No pre-baked workspace files yet.</td></tr>';
  }

  const cks = s.checkpoints || [];
  latestCkpt = cks.length ? cks[0].name : '';
  if ($('ckptList')) {
    $('ckptList').textContent = cks.length ? 'Checkpoints: ' + cks.map(c => `${c.name} (${c.tokens} tok)`).join(', ') : 'Checkpoints: none';
  }

  const snaps = s.undo_snapshots || [];
  if ($('undoList')) {
    $('undoList').textContent = snaps.length ? 'Latest Undo Snapshot: ' + snaps[0].file_path + ' @ ' + snaps[0].created_at : 'Undo Snapshots: none';
  }

  if ($('twofaState')) {
    $('twofaState').textContent = s.remote_2fa_enabled ? '2FA: ENABLED' : '2FA: disabled';
    $('twofaState').className = 'pill ' + (s.remote_2fa_enabled ? 'idle' : '');
  }

  if (s.vault) renderVaultStatus(s.vault);
  if (s.support_url && $('supportLink')) $('supportLink').href = s.support_url;
  if (typeof window.tamaOnStatus === 'function') window.tamaOnStatus(s);
}

async function fetchPages() {
  const r = await fetch('/v1/pages');
  if (!r.ok) return;
  const d = await r.json();
  const pages = d.pages || [];
  const vMax = d.max_virtual_tokens || 262144;
  if ($('virtVal')) $('virtVal').textContent = `${d.virtual_tokens_used || 0} / ${vMax} tok`;

  let pinT = 0, hotT = 0, coldT = 0;
  for (const p of pages) {
    if (p.tier === 'pinned') pinT += p.est_tokens;
    else if (p.tier === 'hot_ram') hotT += p.est_tokens;
    else coldT += p.est_tokens;
  }
  if ($('mapPin')) $('mapPin').style.width = Math.min(100, (pinT / vMax) * 100) + '%';
  if ($('mapHot')) $('mapHot').style.width = Math.min(100, (hotT / vMax) * 100) + '%';
  if ($('mapCold')) $('mapCold').style.width = Math.min(100, (coldT / vMax) * 100) + '%';
  if ($('virtSub')) $('virtSub').textContent = `Pinned: ${pinT}t | Hot RAM: ${hotT}t | Cold Gzip: ${coldT}t`;

  if ($('pagesBody')) {
    $('pagesBody').innerHTML = pages.length
      ? pages.map(p => `<tr><td>${escapeHtml(p.id)}</td><td>${escapeHtml(p.workspace_id || 'default')}</td><td>${escapeHtml(p.label)}</td><td>${escapeHtml(p.tier)}</td><td>${p.est_tokens}</td><td>${p.hits}</td><td>${p.pinned ? 'pinned' : `<button onclick="evictPage('${escapeHtml(p.id)}')">Evict</button>`}</td></tr>`).join('')
      : '<tr><td colspan="7" style="color:var(--muted)">No virtual pages tracked yet.</td></tr>';
  }
}

function connectPhaseSSE() {
  if (!window.EventSource) return;
  const es = new EventSource('/v1/events');
  es.onmessage = (ev) => {
    try {
      const d = JSON.parse(ev.data);
      const phase = d.phase || 'Idle';
      if ($('phasePill')) $('phasePill').textContent = 'Phase: ' + phase;
      const tps = d.tokens_per_sec ? d.tokens_per_sec.toFixed(1) : '0.0';
      if ($('speedSub')) $('speedSub').textContent = `SSE Speedometer: ${phase} (${tps} tok/s)`;
      const low = phase.toLowerCase();
      if (low === 'thinking' || low === 'inspiring' || low === 'planning') {
        if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(true, phase);
        if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(true);
      } else if (low === 'idle' || low === 'writing' || low === 'aborted' || low === 'sleeping') {
        if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
        if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
      }
    } catch (_) {}
  };
}

/* ==================== CONFIG, ALERTS, PROFILES ==================== */

function populateCoderTuningFields(cfg) {
  const am = (cfg && cfg.agent_mode) || {};
  if ($('coderThinkCharLimit')) $('coderThinkCharLimit').value = am.coder_think_char_limit ?? 8500;
  if ($('coderStepsPerJob')) $('coderStepsPerJob').value = am.coder_steps_per_job ?? 10;
  if ($('coderMaxAttempts')) $('coderMaxAttempts').value = am.coder_max_attempts ?? 2;
  if ($('coderRepPenalty')) $('coderRepPenalty').value = am.coder_repetition_penalty ?? 1.12;
  if ($('coderPresPenalty')) $('coderPresPenalty').value = am.coder_presence_penalty ?? 0.4;
  if ($('coderPlannerMaxTokens')) $('coderPlannerMaxTokens').value = am.coder_planner_max_tokens ?? 4096;
  if ($('coderLoopChars')) $('coderLoopChars').value = am.coder_loop_chars ?? 120;
  if ($('coderLoopRepeats')) $('coderLoopRepeats').value = am.coder_loop_repeats ?? 4;
  if ($('coderEnablePlanner')) $('coderEnablePlanner').checked = am.coder_enable_planner !== false;
  if ($('coderEnableRunCmd')) $('coderEnableRunCmd').checked = !!am.coder_enable_run_cmd;
  if ($('coderWorkerStyle')) $('coderWorkerStyle').value = am.coder_worker_style || '';
  if ($('coderPlannerStyle')) $('coderPlannerStyle').value = am.coder_planner_style || '';
  if ($('coderRetryTemplate')) $('coderRetryTemplate').value = am.coder_retry_template || '';
}

async function saveCoderTuning() {
  if (!currentCfg) await loadConfig();
  if (!currentCfg.agent_mode) currentCfg.agent_mode = {};
  const am = currentCfg.agent_mode;
  am.coder_think_char_limit = Math.max(0, parseInt($('coderThinkCharLimit').value || '0', 10));
  am.coder_steps_per_job = Math.max(1, parseInt($('coderStepsPerJob').value || '10', 10));
  am.coder_max_attempts = Math.max(1, parseInt($('coderMaxAttempts').value || '2', 10));
  am.coder_repetition_penalty = parseFloat($('coderRepPenalty').value || '1.12');
  am.coder_presence_penalty = parseFloat($('coderPresPenalty').value || '0.4');
  am.coder_planner_max_tokens = Math.max(256, parseInt($('coderPlannerMaxTokens').value || '4096', 10));
  am.coder_loop_chars = Math.max(0, parseInt($('coderLoopChars').value || '0', 10));
  am.coder_loop_repeats = Math.max(2, parseInt($('coderLoopRepeats').value || '4', 10));
  am.coder_enable_planner = !!$('coderEnablePlanner').checked;
  am.coder_enable_run_cmd = !!$('coderEnableRunCmd').checked;
  am.coder_worker_style = $('coderWorkerStyle').value.trim();
  am.coder_planner_style = $('coderPlannerStyle').value.trim();
  am.coder_retry_template = $('coderRetryTemplate').value.trim();
  if ($('cfgBox')) $('cfgBox').value = JSON.stringify(currentCfg, null, 2);
  await saveConfig();
  if ($('coderTuningMsg')) $('coderTuningMsg').textContent = 'Coder tuning saved.';
}

async function resetCoderTier2Templates() {
  if ($('coderWorkerStyle')) $('coderWorkerStyle').value = '';
  if ($('coderPlannerStyle')) $('coderPlannerStyle').value = '';
  if ($('coderRetryTemplate')) $('coderRetryTemplate').value = '';
  await saveCoderTuning();
  if ($('coderTuningMsg')) $('coderTuningMsg').textContent = 'Reset Tier-2 templates to server defaults.';
}

async function loadConfig() {
  const r = await fetch('/v1/config');
  if (!r.ok) return;
  currentCfg = await r.json();
  if ($('cfgBox')) $('cfgBox').value = JSON.stringify(currentCfg, null, 2);
  if (currentCfg.alerts) {
    if ($('alertProvider')) $('alertProvider').value = currentCfg.alerts.provider || 'ntfy';
    if ($('alertEnabled')) $('alertEnabled').checked = !!currentCfg.alerts.enabled;
    if ($('alertURL')) $('alertURL').value = currentCfg.alerts.webhook_url || '';
    if ($('alertTopic')) $('alertTopic').value = currentCfg.alerts.topic || '';
  }
  if (currentCfg.security && $('vaultTTLInput')) {
    $('vaultTTLInput').value = currentCfg.security.vault_unlock_ttl_minutes || 60;
  }
  if ($('cfgWorkspacesDir')) {
    $('cfgWorkspacesDir').value = currentCfg.workspaces_dir || 'workspaces';
  }
  if ($('tnGitHubRepo')) $('tnGitHubRepo').value = currentCfg.turtlenet_github_repo || '';
  if ($('tnGitHubToken')) $('tnGitHubToken').value = currentCfg.turtlenet_github_token || '';
  if ($('tnSwarmToken')) $('tnSwarmToken').value = currentCfg.turtlenet_token || '';
  if ($('tnManualPeers')) $('tnManualPeers').value = (currentCfg.turtlenet_peers || []).join('\n');
  populateCoderTuningFields(currentCfg);
  renderProfilesAndRoutes(currentCfg);
}

function renderProfilesAndRoutes(cfg) {
  const profs = (cfg && cfg.profiles) || {};
  const keys = Object.keys(profs).sort();
  if ($('profilesBody')) {
    $('profilesBody').innerHTML = keys.map(k => {
      const p = profs[k];
      return `<tr><td><strong>${escapeHtml(k)}</strong></td><td><code>${escapeHtml(p.model_match_regex || '')}</code></td><td>${p.chars_per_token || 3.2}</td><td>${p.fast_path ? 'yes' : 'no'}</td><td><button onclick="cloneProfile('${escapeHtml(k)}')">Clone</button></td></tr>`;
    }).join('');
  }

  const routes = (cfg && cfg.routes) || [];
  if ($('routesBody')) {
    $('routesBody').innerHTML = routes.length
      ? routes.map(rt => `<tr><td><code>${escapeHtml(rt.pattern)}</code></td><td>${escapeHtml(rt.backend)}</td><td>${escapeHtml(rt.profile || '-')}</td><td>${escapeHtml(rt.fallback_backend || '-')}</td></tr>`).join('')
      : '<tr><td colspan="4" style="color:var(--muted)">No custom routes; using auto-discovered/default backend.</td></tr>';
  }
}

async function cloneProfile(name) {
  if (!currentCfg || !currentCfg.profiles || !currentCfg.profiles[name]) return;
  const newName = prompt('New profile name:', name + '-custom');
  if (!newName) return;
  currentCfg.profiles[newName] = JSON.parse(JSON.stringify(currentCfg.profiles[name]));
  if ($('cfgBox')) $('cfgBox').value = JSON.stringify(currentCfg, null, 2);
  await saveConfig();
  toast('Cloned profile ' + newName);
}

async function saveConfig() {
  try {
    const parsed = JSON.parse($('cfgBox').value);
    const r = await fetch('/v1/config', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(parsed) });
    if (!r.ok) throw new Error(await r.text());
    currentCfg = await r.json();
    $('cfgBox').value = JSON.stringify(currentCfg, null, 2);
    if ($('cfgWorkspacesDir')) {
      $('cfgWorkspacesDir').value = currentCfg.workspaces_dir || 'workspaces';
    }
    populateCoderTuningFields(currentCfg);
    renderProfilesAndRoutes(currentCfg);
    toast('Config saved & hot-reloaded.');
    fetchStatus();
    loadRepos();
  } catch (e) {
    toast('Config error: ' + e.message);
  }
}

async function applyQuickTuning() {
  if (!currentCfg) await loadConfig();
  currentCfg.alerts.provider = $('alertProvider').value;
  currentCfg.alerts.enabled = $('alertEnabled').checked;
  currentCfg.alerts.webhook_url = $('alertURL').value.trim();
  currentCfg.alerts.topic = $('alertTopic').value.trim();
  currentCfg.security.vault_unlock_ttl_minutes = Math.max(5, parseInt($('vaultTTLInput').value || '60', 10));
  if ($('cfgWorkspacesDir')) {
    currentCfg.workspaces_dir = $('cfgWorkspacesDir').value.trim() || 'workspaces';
  }
  $('cfgBox').value = JSON.stringify(currentCfg, null, 2);
  await saveConfig();
}

async function sendTestAlert() {
  const r = await fetch('/v1/alerts/test', { method: 'POST' });
  const d = await r.json();
  if ($('alertResult')) {
    $('alertResult').textContent = d.sent ? 'Test alert delivered!' : ('Alert error: ' + (d.error || 'failed'));
  }
}

/* ==================== ASK PAGE (SELF-TUNING) ==================== */

async function askTurtle(apply) {
  const query = $('turtleQuery').value.trim();
  if (!query) return;
  const r = await fetch('/v1/ask-turtle', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ query, apply }) });
  const d = await r.json();
  $('turtlePreview').style.display = 'block';
  $('turtleSummary').textContent = `[${d.tier}] ${d.summary}`;
  $('turtleDiffBox').textContent = JSON.stringify(d.diff || {}, null, 2);
  if (apply && d.applied) {
    toast('Ask Page tuning applied!');
    await loadConfig();
    fetchStatus();
  }
}

async function askPageSelfTune() {
  const query = $('turtleQuery').value.trim();
  if (!query) return;
  pendingTurtlePatch = null;
  const includeRun = $('turtleIncludeLastRun') && $('turtleIncludeLastRun').checked;
  const model = ($('coderModelInput') && $('coderModelInput').value) || 'bonsai';
  if (typeof window.setMatrixThinking === 'function') {
    window.setMatrixThinking(true, 'self_tune ' + query);
  }
  try {
    const r = await fetch('/v1/coder/inspire', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        model,
        target_node: 'local',
        purpose: 'self_tune',
        last_run_summary: includeRun ? buildLastCoderRunSummary() : '',
        messages: [{ role: 'user', content: query }]
      })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    $('turtlePreview').style.display = 'block';
    $('turtleSummary').textContent = d.reply || 'Self-tuning suggestion ready.';
    $('turtleDiffBox').textContent = d.config_patch || '{}';
    if (d.config_patch) {
      try { pendingTurtlePatch = JSON.parse(d.config_patch); } catch (_) { pendingTurtlePatch = null; }
    }
  } catch (_) {
    await askTurtle(false);
  } finally {
    if (typeof window.setMatrixThinking === 'function') {
      window.setMatrixThinking(false);
    }
  }
}
window.askTurtleSelfTune = askPageSelfTune;

async function applyPageSelfTune() {
  if (!pendingTurtlePatch) { await askTurtle(true); return; }
  if (!currentCfg) await loadConfig();
  const merged = deepMergeObj(currentCfg, pendingTurtlePatch);
  $('cfgBox').value = JSON.stringify(merged, null, 2);
  await saveConfig();
  pendingTurtlePatch = null;
  toast('Self-tuning patch applied!');
}
window.applyTurtleSelfTune = applyPageSelfTune;

/* ==================== UI BLOCK STUDIO ==================== */

async function loadBlockStudio() {
  try {
    const r = await fetch('/v1/ui/blocks', { credentials: 'same-origin' });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    studioSource = d.source || 'embedded';
    studioLayout = d.layout || { active_preset: 'default', tabs: [], blocks: [] };
    if ($('studioPresetSelect') && studioLayout.active_preset) {
      $('studioPresetSelect').value = studioLayout.active_preset;
    }
    syncHotPlugBadge();
    renderBlockStudioList();
  } catch (e) {
    if ($('studioStatusMsg')) $('studioStatusMsg').textContent = 'Load failed: ' + e.message;
  }
}

function renderBlockStudioList() {
  const listEl = $('studioBlocksList');
  if (!listEl || !studioLayout) return;
  const blocks = (studioLayout.blocks || []).slice().sort((a, b) => (a.order || 0) - (b.order || 0));
  if (!blocks.length) {
    listEl.innerHTML = '<div class="sub" style="margin:0;">No blocks registered in layout.json.</div>';
    return;
  }
  const tabs = (studioLayout.tabs || []).slice().sort((a, b) => (a.order || 0) - (b.order || 0));
  listEl.innerHTML = blocks.map((b) => {
    const curTarget = b.zone === 'tab' ? ('tab:' + (b.tab || 'tab1')) : b.zone;
    const opts = [
      `<option value="top"${curTarget === 'top' ? ' selected' : ''}>top</option>`,
      `<option value="bottom"${curTarget === 'bottom' ? ' selected' : ''}>bottom</option>`,
      ...tabs.map(t => `<option value="tab:${escapeHtml(t.id)}"${curTarget === ('tab:' + t.id) ? ' selected' : ''}>${escapeHtml(t.id)}</option>`)
    ].join('');
    return `<div class="studio-row${b.enabled ? '' : ' disabled'}" data-block-id="${escapeHtml(b.id)}">
      <div class="studio-row-meta">
        <strong>${escapeHtml(b.title || b.id)}</strong>
        <span style="color:var(--muted);">${escapeHtml(b.file)}</span>
      </div>
      <div class="studio-row-controls">
        <label title="Enabled" style="display:flex;align-items:center;gap:3px;">
          <input type="checkbox"${b.enabled ? ' checked' : ''} onchange="updateStudioBlock('${escapeHtml(b.id)}','enabled',this.checked)" />
        </label>
        <select title="Zone / Tab" onchange="updateStudioBlock('${escapeHtml(b.id)}','target',this.value)">${opts}</select>
        <input type="number" title="Order" value="${b.order || 0}" style="width:54px;" onchange="updateStudioBlock('${escapeHtml(b.id)}','order',parseInt(this.value||'0',10))" />
        <button class="danger" title="Remove from layout" onclick="removeWholeBlock('${escapeHtml(b.id)}','${escapeHtml(b.file)}')">✕</button>
      </div>
    </div>`;
  }).join('');
}

function updateStudioBlock(id, field, val) {
  if (!studioLayout || !Array.isArray(studioLayout.blocks)) return;
  const blk = studioLayout.blocks.find(b => b.id === id);
  if (!blk) return;
  if (field === 'enabled') {
    blk.enabled = !!val;
  } else if (field === 'order') {
    blk.order = Number.isFinite(val) ? val : 0;
  } else if (field === 'target') {
    if (val === 'top' || val === 'bottom') {
      blk.zone = val;
      delete blk.tab;
    } else if (String(val).startsWith('tab:')) {
      blk.zone = 'tab';
      blk.tab = val.slice(4);
    }
  }
  renderBlockStudioList();
}

function applyStudioPreset() {
  if (!studioLayout || !Array.isArray(studioLayout.blocks)) return;
  const preset = ($('studioPresetSelect') && $('studioPresetSelect').value) || 'default';
  studioLayout.active_preset = preset;
  const coderKeep = new Set(['shell-header', 'shell-quickbar', 'shell-tabbar', 'shell-footer', 'coder-workbench', 'monitor-vram', 'monitor-xray', 'ui-block-studio', 'settings-ask-page', 'project-sandbox']);
  const swarmKeep = new Set(['shell-header', 'shell-quickbar', 'shell-tabbar', 'shell-footer', 'monitor-vram', 'monitor-paged', 'monitor-xray', 'monitor-savings', 'monitor-workspaces', 'monitor-kv-table', 'profiles-routes', 'ui-block-studio', 'settings-json']);
  for (const b of studioLayout.blocks) {
    if (preset === 'default') b.enabled = true;
    else if (preset === 'focused_coder') b.enabled = coderKeep.has(b.id);
    else if (preset === 'swarm_ops') b.enabled = swarmKeep.has(b.id);
  }
  renderBlockStudioList();
  if ($('studioStatusMsg')) $('studioStatusMsg').textContent = `Preset "${preset}" staged — click Save Layout to persist.`;
}

async function saveBlockLayout() {
  if (!studioLayout) await loadBlockStudio();
  try {
    const r = await fetch('/v1/ui/blocks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action: 'save_layout', layout: studioLayout })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    const note = d.restart_required ? 'Saved to ui/blocks/layout.json (enable Hot-Plug UI or rebuild to view).' : 'Saved & live in workspace hot-plug!';
    if ($('studioStatusMsg')) $('studioStatusMsg').textContent = note;
    toast(note);
  } catch (e) {
    if ($('studioStatusMsg')) $('studioStatusMsg').textContent = 'Save error: ' + e.message;
    toast('Layout save failed: ' + e.message);
  }
}

async function bakeWholeBlock() {
  const id = ($('bakeBlockId') && $('bakeBlockId').value.trim()) || '';
  const title = ($('bakeBlockTitle') && $('bakeBlockTitle').value.trim()) || id;
  const zone = ($('bakeBlockZone') && $('bakeBlockZone').value) || 'tab';
  const tab = ($('bakeBlockTab') && $('bakeBlockTab').value) || 'tab2';
  const order = parseInt(($('bakeBlockOrder') && $('bakeBlockOrder').value) || '90', 10);
  const html = ($('bakeBlockHtml') && $('bakeBlockHtml').value) || '';
  if (!id || !html.trim()) {
    toast('Block ID and HTML are required.');
    return;
  }
  try {
    const r = await fetch('/v1/ui/blocks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action: 'bake_block', id, title, zone, tab, order, enabled: true, html })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    studioLayout = d.layout;
    renderBlockStudioList();
    if ($('bakeBlockId')) $('bakeBlockId').value = '';
    if ($('bakeBlockTitle')) $('bakeBlockTitle').value = '';
    if ($('bakeBlockHtml')) $('bakeBlockHtml').value = '';
    const note = d.restart_required ? `Baked ${d.file} (enable Hot-Plug UI or rebuild to view).` : `Baked ${d.file} live!`;
    if ($('studioStatusMsg')) $('studioStatusMsg').textContent = note;
    toast(note);
  } catch (e) {
    if ($('studioStatusMsg')) $('studioStatusMsg').textContent = 'Bake error: ' + e.message;
    toast('Bake failed: ' + e.message);
  }
}

async function removeWholeBlock(id, file) {
  if (!confirm(`Remove block "${id}" (${file}) from layout.json?`)) return;
  try {
    const r = await fetch('/v1/ui/blocks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action: 'remove_block', id, file, delete_file: false })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    studioLayout = d.layout;
    renderBlockStudioList();
    toast(`Removed ${id} from layout.`);
  } catch (e) {
    toast('Remove failed: ' + e.message);
  }
}

/* ==================== UNDO MODAL ==================== */

async function requestUndoModal() {
  const r = await fetch('/v1/undo', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ confirm: false }) });
  if (!r.ok) { toast('No file edit snapshots available.'); return; }
  const d = await r.json();
  pendingUndoId = d.snapshot_id;
  $('undoModalText').textContent = `Restore ${d.file_path} from snapshot taken at ${d.timestamp}? Current file will be backed up to .paged_proxy_undo/redo/ first.`;
  $('undoModal').classList.add('open');
}

function closeUndoModal() {
  if ($('undoModal')) $('undoModal').classList.remove('open');
}

async function confirmUndo() {
  const r = await fetch('/v1/undo', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ snapshot_id: pendingUndoId, confirm: true }) });
  closeUndoModal();
  if (!r.ok) { toast('Undo failed'); return; }
  const d = await r.json();
  toast('Restored ' + d.file_path);
  fetchStatus();
}

/* ==================== TEMPLATE AUDITOR, 2FA, AUTOCONFIG ==================== */

async function inspectTemplate(ggufPath = '') {
  const q = ggufPath ? ('?gguf_path=' + encodeURIComponent(ggufPath)) : '';
  const r = await fetch('/v1/inspect-template' + q);
  const d = await r.json();
  $('tplBadge').textContent = d.status.toUpperCase();
  $('tplBadge').className = 'badge ' + (d.badge_color || 'gray');
  $('tplDialect').textContent = `Dialect: ${d.dialect} (via ${d.source})`;
  $('tplWarnings').innerHTML = (d.warnings || []).map(w => `<li>${escapeHtml(w)}</li>`).join('');
  $('tplRaw').textContent = d.template || '(no template returned by backend)';

  let wrap = $('tplPickerWrap');
  if (!wrap && $('tplDialect')) {
    wrap = document.createElement('div');
    wrap.id = 'tplPickerWrap';
    wrap.style.cssText = 'display:none;margin-top:8px;';
    wrap.innerHTML = `<label style="font-size:12px;color:#94a3b8;">Multiple GGUF files found — select loaded model:</label>
      <select id="tplCandidateSelect" onchange="inspectTemplate(this.value)" style="margin-top:4px;width:100%;background:#0f172a;color:#e2e8f0;border:1px solid #334155;border-radius:6px;padding:6px 8px;font-size:12px;"></select>`;
    $('tplDialect').insertAdjacentElement('afterend', wrap);
  }
  const sel = $('tplCandidateSelect');
  if (wrap && sel && Array.isArray(d.candidates) && d.candidates.length > 1) {
    wrap.style.display = 'block';
    sel.innerHTML = d.candidates.map(p => {
      const name = p.split(/[/\\]/).pop();
      const isSel = (d.selected === p) ? 'selected' : '';
      return `<option value="${escapeHtml(p)}" ${isSel}>${escapeHtml(name)}</option>`;
    }).join('');
  } else if (wrap) {
    wrap.style.display = 'none';
  }
}

async function setup2FA(force) {
  const r = await fetch('/v1/2fa/setup', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ force }) });
  const d = await r.json();
  $('qrBox').innerHTML = d.qr_svg || '';
  $('qrBox').style.display = d.qr_svg ? 'block' : 'none';
  $('totpSecretText').textContent = d.secret || '-';
  toast(force ? 'Rotated TOTP secret.' : '2FA QR ready.');
}

async function verifyAndEnable2FA() {
  const code = $('totpVerifyCode').value.trim();
  const r = await fetch('/v1/2fa/verify', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ code, enable_remote: true }) });
  const d = await r.json();
  if (!r.ok || !d.verified) { toast('Invalid 6-digit code'); return; }
  toast('2FA verified & remote gate enabled!');
  fetchStatus();
}

async function scanAutoConfig() {
  const r = await fetch('/v1/autoconfig');
  $('autoCfgOut').textContent = JSON.stringify(await r.json(), null, 2);
}

async function applyAutoConfig() {
  const r = await fetch('/v1/autoconfig', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({}) });
  $('autoCfgOut').textContent = JSON.stringify(await r.json(), null, 2);
  toast('Agent auto-config complete (.bak created).');
}

/* ==================== GIT REPO SANDBOX ==================== */

async function loadRepos() {
  const r = await fetch('/v1/projects/import');
  if (!r.ok) return;
  const d = await r.json();
  const repos = d.repos || [];
  const opts = repos.length
    ? repos.map(n => `<option value="${escapeHtml(n)}">${escapeHtml(n)}</option>`).join('')
    : '<option value="">(no imported repos)</option>';
  if ($('repoSelect')) $('repoSelect').innerHTML = opts;
  if ($('coderRepoSelect')) $('coderRepoSelect').innerHTML = opts;
}

function toggleRawDiff() {
  const el = $('repoDiffOut');
  if (!el) return;
  el.style.display = (el.style.display === 'none' || !el.style.display) ? 'block' : 'none';
}

function populateRepoDiff(d) {
  if (!d || typeof d !== 'object') return;
  if ($('repoBranchBadge')) $('repoBranchBadge').textContent = d.branch || '-';
  if ($('repoPathText')) $('repoPathText').textContent = d.path || '-';
  if (d.remote_url && $('repoURLInput')) {
    $('repoURLInput').value = d.remote_url;
  }
  const statusLines = String(d.status || '').split(/\r?\n/).map(s => s.trim()).filter(Boolean);
  if ($('repoChangedFilesBadge')) {
    $('repoChangedFilesBadge').textContent = `${statusLines.length} ${statusLines.length === 1 ? 'file' : 'files'} changed`;
  }
  const findings = Array.isArray(d.secret_findings) ? d.secret_findings : [];
  const secEl = $('repoSecretsBadge');
  if (secEl) {
    secEl.textContent = `${findings.length} ${findings.length === 1 ? 'secret' : 'secrets'}`;
    secEl.className = 'badge ' + (findings.length > 0 ? '--bad' : '--ok');
  }
  if ($('repoPrettyDiff')) {
    const parts = [];
    if (d.error) parts.push('Error:\n' + d.error);
    if (statusLines.length) parts.push('Changed files:\n' + statusLines.join('\n'));
    if (d.diff) parts.push(d.diff);
    if (findings.length) parts.push('Secret findings:\n' + JSON.stringify(findings, null, 2));
    $('repoPrettyDiff').textContent = parts.length ? parts.join('\n\n') : 'Working tree clean (0 changes).';
  }
  if ($('repoDiffOut')) $('repoDiffOut').textContent = JSON.stringify(d, null, 2);
}

async function importRepo() {
  const repo_url = $('repoURLInput').value.trim();
  if (!repo_url) return;
  const r = await fetch('/v1/projects/import', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ repo_url, use_fork: $('repoForkChk').checked }) });
  const txt = await r.text();
  let parsed = null;
  try { parsed = JSON.parse(txt); populateRepoDiff(parsed); } catch (_) {
    populateRepoDiff({ error: txt });
    if ($('repoDiffOut')) $('repoDiffOut').textContent = txt;
  }
  if (!r.ok) {
    showTabBanner('Import failed: ' + ((parsed && parsed.error) || txt).slice(0, 90), 'bad', 4500);
    return;
  }
  await loadRepos();
  toast('Repository imported to turtle-agent-work.');
  showTabBanner(`Imported ${parsed ? (parsed.repo || 'repo') : 'repo'} to turtle-agent-work`, 'accent', 4500);
}

async function refreshRepoDiff() {
  const repo = $('repoSelect') && $('repoSelect').value;
  if (!repo) return;
  const r = await fetch('/v1/projects/diff?repo=' + encodeURIComponent(repo));
  const d = await r.json();
  populateRepoDiff(d);
}

async function commitAndPush(push) {
  const repo = $('repoSelect') && $('repoSelect').value;
  if (!repo) return;
  const message = $('commitMsgInput').value.trim();
  const r = await fetch('/v1/projects/push', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ repo, message, push }) });
  const d = await r.json();
  populateRepoDiff(d);
  if (d.blocked) {
    toast('BLOCKED: Secret detected!');
    showTabBanner('BLOCKED: Secret detected in staged diff!', 'bad', 4500);
  } else if (!r.ok || d.error) {
    showTabBanner((push ? 'Push failed: ' : 'Commit failed: ') + (d.error || 'error'), 'bad', 4500);
  } else {
    toast(push ? 'Committed & pushed!' : 'Committed locally.');
    showTabBanner(push ? `Committed & pushed ${repo}` : `Committed ${repo} locally`, 'ok', 4500);
  }
}

async function resetRepo() {
  const repo = $('repoSelect') && $('repoSelect').value;
  if (!repo) return;
  if (!confirm(`Confirm hard reset of ${repo} (turtle-agent-work)?`)) return;
  const r = await fetch('/v1/projects/push', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ repo, reset: true, confirm: true }) });
  const txt = await r.text();
  let parsed = null;
  try { parsed = JSON.parse(txt); populateRepoDiff(parsed); } catch (_) {
    populateRepoDiff({ error: txt });
    if ($('repoDiffOut')) $('repoDiffOut').textContent = txt;
  }
  if (!r.ok) {
    showTabBanner('Reset failed: ' + ((parsed && parsed.error) || txt).slice(0, 90), 'bad', 4500);
    return;
  }
  await refreshRepoDiff();
  toast('Branch reset.');
  showTabBanner(`Reset ${repo} (turtle-agent-work)`, 'accent', 4500);
}

async function syncRepoOrigin() {
  const repo = $('repoSelect') && $('repoSelect').value;
  if (!repo) return;
  if (!confirm('Sync turtle-agent-work with origin/main?')) return;
  const r = await fetch('/v1/projects/push', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ repo, sync: true, confirm: true }) });
  const txt = await r.text();
  let d = null;
  try { d = JSON.parse(txt); populateRepoDiff(d); } catch (_) { populateRepoDiff({ error: txt }); }
  if (!r.ok || (d && d.error)) {
    showTabBanner('Sync failed: ' + ((d && d.error) || txt).slice(0, 90), 'bad', 4500);
    return;
  }
  toast('Synced turtle-agent-work with origin/main.');
  showTabBanner(`Synced ${repo} with origin/main`, 'ok', 4500);
}

/* ==================== SECRET VAULT ==================== */

function renderVaultStatus(v) {
  if ($('vaultStatusSub')) {
    $('vaultStatusSub').textContent = `2FA Active: ${v.twofa_active} | Unlocked: ${v.unlocked} | TTL: ${v.ttl_minutes}m (min ${v.min_ttl_floor}m) | Remaining: ${v.remaining_seconds}s`;
  }
  if (v.unlocked) loadVaultSecrets();
  else if ($('vaultBody')) $('vaultBody').innerHTML = '<tr><td colspan="3" style="color:var(--muted)">Vault locked.</td></tr>';
}

async function unlockVault() {
  const code = $('vaultUnlockCode').value.trim();
  const r = await fetch('/v1/vault/unlock', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ code }) });
  const d = await r.json();
  if (!r.ok || !d.unlocked) { toast('Vault unlock denied: ' + (d.error || 'bad code')); return; }
  toast(`Vault unlocked for ${d.ttl_minutes}m.`);
  fetchStatus();
}

async function lockVault() {
  await fetch('/v1/vault/lock', { method: 'POST' });
  toast('Vault locked.');
  fetchStatus();
}

async function loadVaultSecrets() {
  const r = await fetch('/v1/vault/secrets');
  if (!r.ok) return;
  const d = await r.json();
  const keys = d.keys || [];
  if ($('vaultBody')) {
    $('vaultBody').innerHTML = keys.length
      ? keys.map(k => `<tr><td>${escapeHtml(k)}</td><td><code>${escapeHtml(d.masked[k])}</code></td><td><button class="danger" onclick="deleteVaultSecret('${escapeHtml(k)}')">Delete</button></td></tr>`).join('')
      : '<tr><td colspan="3" style="color:var(--muted)">No secrets stored yet.</td></tr>';
  }
}

async function saveVaultSecret() {
  const name = $('secretNameInput').value.trim();
  const value = $('secretValInput').value;
  const r = await fetch('/v1/vault/secrets', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ action: 'set', name, value }) });
  if (!r.ok) { toast('Unlock vault first!'); return; }
  $('secretValInput').value = '';
  toast('Encrypted & saved ' + name);
  loadVaultSecrets();
}

async function deleteVaultSecret(name) {
  await fetch('/v1/vault/secrets', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ action: 'delete', name }) });
  loadVaultSecrets();
}

/* ==================== QUICKBAR, CHECKPOINTS & GPU ==================== */

async function triggerNudge() {
  await fetch('/nudge', { method: 'POST' });
  toast('Pinball Nudge armed.');
}

async function prebake() {
  const r = await fetch('/v1/pages', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ action: 'prebake' }) });
  if (r.ok) {
    try {
      const d = await r.json();
      if (Array.isArray(d.prebaked_files) && $('prebakedFilesBody')) {
        $('prebakedFilesBody').innerHTML = d.prebaked_files.length
          ? d.prebaked_files.map(f => `<tr><td><code>${escapeHtml(f.path)}</code></td><td>${f.tokens || 0}</td><td><span class="badge green">${escapeHtml(f.status || 'Pinned in Page 0')}</span></td></tr>`).join('')
          : '<tr><td colspan="3" style="color:var(--muted)">No pre-baked workspace files yet.</td></tr>';
      }
    } catch (_) {}
  }
  toast('Workspace pre-baked.');
  if (typeof window.tamaOnPrebake === 'function') window.tamaOnPrebake();
  fetchPages();
}

async function prebakeWorkspace() {
  return prebake();
}

async function evictPage(id) {
  await fetch('/v1/pages', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ action: 'evict', id }) });
  fetchPages();
}

async function saveCheckpoint() {
  const name = prompt('Checkpoint name:', 'ckpt_' + Math.floor(Date.now() / 1000));
  if (!name) return;
  await fetch('/v1/checkpoints', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ action: 'save', name }) });
  toast('Saved checkpoint ' + name);
  fetchStatus();
}

async function rewindLatest() {
  if (!latestCkpt) { toast('No checkpoints saved.'); return; }
  await fetch('/v1/checkpoints', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ action: 'rewind', name: latestCkpt }) });
  toast('Rewound to ' + latestCkpt);
}

async function sleepGPU() {
  await fetch('/v1/sleep', { method: 'POST' });
  toast('GPU sleeping.');
  fetchStatus();
}

async function wakeGPU() {
  await fetch('/v1/wake', { method: 'POST' });
  toast('GPU woken.');
  fetchStatus();
}

async function abortGeneration() {
  const r = await fetch('/v1/abort', { method: 'POST' });
  const d = await r.json();
  toast('Aborted active generations: ' + (d.aborted || 0));
  if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
  fetchStatus();
}

/* ==================== 8GB NATIVE CODER & PROMPT ARCHITECT ==================== */

function clearCoderFeed(clearServer = true) {
  if ($('coderFeed')) $('coderFeed').innerHTML = '';
  coderCurThinkEl = null;
  coderCurTextEl = null;
  coderTraceEvents = [];
  coderJobs = [];
  coderSelectedJobId = '';
  renderJobQueue(coderJobs, 'coderJobSlider');
  if (clearServer) {
    fetch('/v1/coder/clear', { method: 'POST', credentials: 'same-origin' }).catch(() => {});
  }
}

function renderJobQueue(jobs, containerId) {
  const el = $(containerId);
  const detailEl = $('coderJobDetail');
  if (!el) return;
  if (!Array.isArray(jobs) || !jobs.length) {
    el.style.display = 'none';
    el.innerHTML = '';
    if (detailEl) { detailEl.style.display = 'none'; detailEl.textContent = ''; }
    return;
  }
  el.style.display = 'flex';
  const colorMap = {
    queued: 'var(--muted)',
    running: 'var(--accent)',
    retrying: 'var(--warn)',
    done: 'var(--good)',
    failed: 'var(--bad)'
  };
  const iconMap = {
    queued: '⏳',
    running: '⚡',
    retrying: '🔄',
    done: '✅',
    failed: '❌'
  };
  el.innerHTML = jobs.map((j, i) => {
    const st = (j.status || 'queued').toLowerCase();
    const col = colorMap[st] || 'var(--muted)';
    const icon = iconMap[st] || '⏳';
    const modeLabel = (j.mode || (j.require_edit === false ? 'read' : 'edit')).toUpperCase();
    const selClass = coderSelectedJobId === j.id ? ' class="selected"' : '';
    const meta = [j.target_file || '', j.line_hint ? ('L' + j.line_hint) : ''].filter(Boolean).join(' · ');
    return `<button type="button"${selClass} onclick="selectCoderJob('${escapeHtml(j.id)}')">
      <div style="display:flex;justify-content:space-between;align-items:center;gap:6px;">
        <span style="font-weight:700;font-size:11px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;">${icon} #${i + 1} ${escapeHtml(j.title || j.id)}</span>
        <span style="font-size:10px;font-weight:700;color:${col};border:1px solid ${col};border-radius:999px;padding:1px 6px;">${escapeHtml(modeLabel)}</span>
      </div>
      ${meta ? `<div style="font-size:10px;color:var(--muted);margin-top:4px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;">${escapeHtml(meta)}</div>` : ''}
    </button>`;
  }).join('');
  const active = jobs.find(j => j.id === coderSelectedJobId);
  if (detailEl && active && (active.last_error || active.summary)) {
    detailEl.style.display = 'block';
    detailEl.style.color = active.last_error ? 'var(--bad)' : 'var(--good)';
    detailEl.textContent = `[${active.id}] ${active.last_error || active.summary}`;
  } else if (detailEl) {
    detailEl.style.display = 'none';
    detailEl.textContent = '';
  }
}

function buildLastCoderRunSummary() {
  if (!Array.isArray(coderJobs) || !coderJobs.length) return '';
  return coderJobs.map(j => {
    const err = j.last_error ? ` | error: ${j.last_error}` : '';
    const sum = j.summary ? ` | ${j.summary}` : '';
    return `- ${j.id} [${(j.status || 'queued').toUpperCase()}] ${j.title} (${j.target_file || '-'})${err}${sum}`;
  }).join('\n');
}

function renderInspirerChat() {
  const log = $('inspirerChatLog');
  if (!log) return;
  log.innerHTML = inspirerMessages.map(m => {
    const isUser = m.role === 'user';
    const bg = isUser ? 'rgba(47,129,247,0.14)' : 'rgba(63,185,80,0.10)';
    const lbl = isUser ? 'You' : 'Page Architect 🐢';
    const extra = m.attachNote ? `\n<span style="font-size:11px;color:var(--muted);">${escapeHtml(m.attachNote)}</span>` : '';
    return `<div style="background:${bg};border:1px solid var(--border);border-radius:6px;padding:6px 8px;white-space:pre-wrap;"><strong>${lbl}:</strong> ${escapeHtml(m.content)}${extra}</div>`;
  }).join('');
  log.scrollTop = log.scrollHeight;
}

function attachLastRunToInspirer() {
  const summary = buildLastCoderRunSummary();
  if (!summary) { toast('No last coder run jobs to attach.'); return; }
  const inp = $('inspirerInput');
  inp.value = (inp.value ? inp.value + '\n' : '') + 'Last run summary:\n' + summary;
  inp.focus();
}

function formatBytesCompact(bytes) {
  const n = Math.max(0, Number(bytes) || 0);
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

function renderInspirerAttachTray() {
  const tray = $('inspirerAttachTray');
  if (!tray) return;
  const pills = [];
  if (inspirerAttachedImage) {
    const dims = (inspirerAttachedImage.width && inspirerAttachedImage.height)
      ? ` · ${inspirerAttachedImage.width}×${inspirerAttachedImage.height}`
      : '';
    const toks = inspirerAttachedImage.estTokens ? ` (~${inspirerAttachedImage.estTokens} vision toks)` : '';
    pills.push(
      `<div style="display:inline-flex;align-items:center;gap:6px;background:var(--card2);border:1px solid var(--border);border-radius:6px;padding:3px 6px;font-size:11px;">` +
      `<img src="${escapeHtml(inspirerAttachedImage.dataUrl)}" alt="attachment" title="Click to preview" onclick="openInspirerLightbox()" style="width:24px;height:24px;object-fit:cover;border-radius:4px;border:1px solid var(--border);cursor:zoom-in;" />` +
      `<span>🖼️ ${escapeHtml(inspirerAttachedImage.name)}${escapeHtml(dims + toks)}</span>` +
      `<button type="button" style="padding:0 5px;font-size:10px;" onclick="removeInspirerImage()">✕</button>` +
      `</div>`
    );
  }
  inspirerAttachedFiles.forEach((f, idx) => {
    pills.push(
      `<div style="display:inline-flex;align-items:center;gap:6px;background:var(--card2);border:1px solid var(--border);border-radius:6px;padding:3px 8px;font-size:11px;">` +
      `<span>📄 ${escapeHtml(f.name)} (${escapeHtml(formatBytesCompact(f.size))})</span>` +
      `<button type="button" style="padding:0 5px;font-size:10px;" onclick="removeInspirerFile(${idx})">✕</button>` +
      `</div>`
    );
  });
  if (!pills.length) {
    tray.style.display = 'none';
    tray.innerHTML = '';
    return;
  }
  tray.style.display = 'flex';
  tray.innerHTML = pills.join('');
}

function openInspirerLightbox() {
  if (!inspirerAttachedImage || !$('inspirerLightbox') || !$('inspirerLightboxImg')) return;
  $('inspirerLightboxImg').src = inspirerAttachedImage.dataUrl;
  if ($('inspirerLightboxMeta')) {
    const dims = (inspirerAttachedImage.width && inspirerAttachedImage.height)
      ? ` · ${inspirerAttachedImage.width}×${inspirerAttachedImage.height}`
      : '';
    const toks = inspirerAttachedImage.estTokens ? ` (~${inspirerAttachedImage.estTokens} vision toks)` : '';
    $('inspirerLightboxMeta').textContent = `🖼️ ${inspirerAttachedImage.name}${dims}${toks}`;
  }
  $('inspirerLightbox').classList.add('open');
}

function closeInspirerLightbox() {
  if ($('inspirerLightbox')) $('inspirerLightbox').classList.remove('open');
}

function removeInspirerImage() {
  inspirerAttachedImage = null;
  renderInspirerAttachTray();
}

function removeInspirerFile(idx) {
  inspirerAttachedFiles.splice(idx, 1);
  renderInspirerAttachTray();
}

function clearInspirerAttachments() {
  inspirerAttachedImage = null;
  inspirerAttachedFiles = [];
  renderInspirerAttachTray();
}

function resizeImageToDataURL(file, maxDim = 896, quality = 0.85) {
  return new Promise((resolve) => {
    const reader = new FileReader();
    reader.onload = () => {
      const rawUrl = typeof reader.result === 'string' ? reader.result : '';
      if (!rawUrl) { resolve(null); return; }
      const img = new Image();
      img.onload = () => {
        let w = img.naturalWidth || img.width || 1;
        let h = img.naturalHeight || img.height || 1;
        if (w > maxDim || h > maxDim) {
          if (w >= h) {
            h = Math.max(1, Math.round((h * maxDim) / w));
            w = maxDim;
          } else {
            w = Math.max(1, Math.round((w * maxDim) / h));
            h = maxDim;
          }
        }
        let outUrl = rawUrl;
        try {
          const canvas = document.createElement('canvas');
          canvas.width = w;
          canvas.height = h;
          const ctx = canvas.getContext('2d');
          ctx.drawImage(img, 0, 0, w, h);
          outUrl = canvas.toDataURL('image/jpeg', quality);
        } catch (_) {}
        const estTokens = Math.ceil((w * h) / (28 * 28));
        resolve({ dataUrl: outUrl, width: w, height: h, estTokens });
      };
      img.onerror = () => resolve({ dataUrl: rawUrl, width: 0, height: 0, estTokens: 0 });
      img.src = rawUrl;
    };
    reader.onerror = () => resolve(null);
    reader.readAsDataURL(file);
  });
}

function handleInspirerAttachFiles(fileList) {
  const files = Array.from(fileList || []);
  for (const file of files) {
    if (file.type && file.type.startsWith('image/')) {
      resizeImageToDataURL(file, 896, 0.85).then((res) => {
        if (!res) return;
        inspirerAttachedImage = { name: file.name || 'screenshot.jpg', ...res };
        renderInspirerAttachTray();
      });
    } else {
      const reader = new FileReader();
      reader.onload = () => {
        const text = typeof reader.result === 'string' ? reader.result : '';
        inspirerAttachedFiles.push({
          name: file.name || 'attachment.txt',
          content: text.slice(0, 64000),
          size: file.size || text.length
        });
        renderInspirerAttachTray();
      };
      reader.readAsText(file);
    }
  }
}

function initInspirerAttachHandlers() {
  const inp = $('inspirerInput');
  const box = $('coderInspirerBox');
  if (inp) {
    inp.addEventListener('paste', (e) => {
      const items = e.clipboardData && e.clipboardData.items;
      if (!items) return;
      const imgFiles = [];
      for (const it of items) {
        if (it.type && it.type.startsWith('image/')) {
          const f = it.getAsFile();
          if (f) imgFiles.push(f);
        }
      }
      if (imgFiles.length) {
        e.preventDefault();
        handleInspirerAttachFiles(imgFiles);
        toast('Screenshot attached.');
      }
    });
  }
  if (box) {
    let dragDepth = 0;
    const hasFiles = (e) => !!(e.dataTransfer && Array.from(e.dataTransfer.types || []).includes('Files'));
    box.addEventListener('dragenter', (e) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      dragDepth++;
      box.classList.add('drag-active');
    });
    box.addEventListener('dragover', (e) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = 'copy';
      box.classList.add('drag-active');
    });
    box.addEventListener('dragleave', (e) => {
      if (!hasFiles(e)) return;
      dragDepth = Math.max(0, dragDepth - 1);
      if (dragDepth === 0) box.classList.remove('drag-active');
    });
    box.addEventListener('drop', (e) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      dragDepth = 0;
      box.classList.remove('drag-active');
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length) {
        box.open = true;
        handleInspirerAttachFiles(e.dataTransfer.files);
      }
    });
  }
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeInspirerLightbox();
  });
}

function clearInspirerChat() {
  inspirerMessages = [];
  clearInspirerAttachments();
  lastMasterPrompt = '';
  renderInspirerChat();
  if ($('inspirerActions')) $('inspirerActions').style.display = 'none';
}

function loadMasterPrompt(runNow) {
  if (!lastMasterPrompt) return;
  const drawer = $('coderMasterDrawer');
  if (drawer) drawer.open = true;
  $('coderPromptInput').value = lastMasterPrompt;
  try { localStorage.setItem('coderPromptDraft', lastMasterPrompt); } catch (_) {}
  if (runNow) startCoderRun();
  else toast('Loaded into Master Prompt.');
}

async function sendInspirerMsg() {
  const inp = $('inspirerInput');
  const text = inp ? inp.value.trim() : '';
  const attachedImg = inspirerAttachedImage;
  const attachedFiles = inspirerAttachedFiles.slice();
  if (!text && !attachedImg && !attachedFiles.length) return;
  if (inp) inp.value = '';
  const attachLabels = [];
  if (attachedImg) attachLabels.push('🖼️ ' + attachedImg.name);
  for (const f of attachedFiles) attachLabels.push('📄 ' + f.name);
  const msgContent = text || 'Analyze the attached item(s).';
  const attachNote = attachLabels.length ? `[${attachLabels.join(' · ')}]` : '';
  clearInspirerAttachments();
  inspirerMessages.push({ role: 'user', content: msgContent, attachNote });
  renderInspirerChat();
  const repo = ($('coderRepoSelect') && $('coderRepoSelect').value) || '';
  const model = ($('coderModelInput') && $('coderModelInput').value) || 'bonsai';
  const target_node = ($('coderTargetNode') && $('coderTargetNode').value) || 'local';
  const system_prompt = ($('architectSysPrompt') && $('architectSysPrompt').value.trim()) || '';
  const tempRaw = $('architectTemp') ? parseFloat($('architectTemp').value) : NaN;
  if (typeof window.setMatrixThinking === 'function') {
    window.setMatrixThinking(true, msgContent);
  }
  if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(true);
  try {
    const payload = {
      repo,
      model,
      target_node,
      purpose: 'architect',
      last_run_summary: buildLastCoderRunSummary(),
      messages: inspirerMessages.map(m => ({ role: m.role, content: m.content }))
    };
    if (attachedImg && attachedImg.dataUrl) payload.image_data_url = attachedImg.dataUrl;
    if (attachedFiles.length) payload.attached_files = attachedFiles.map(f => ({ name: f.name, content: f.content }));
    if (system_prompt) payload.system_prompt = system_prompt;
    if (Number.isFinite(tempRaw)) payload.temperature = tempRaw;
    const r = await fetch('/v1/coder/inspire', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    inspirerMessages.push({ role: 'assistant', content: d.reply || '(empty response)' });
    renderInspirerChat();
    if (typeof window.pageAvatarOnReply === 'function') {
      window.pageAvatarOnReply(d.reply || '');
    }
    if (typeof window.tamaAwardXP === 'function') {
      window.tamaAwardXP(d.master_prompt ? 20 : 10, d.master_prompt ? 'Prompt architected! +20 XP!' : 'Brainstormed with Page! +10 XP!');
    }
    if (d.master_prompt) {
      lastMasterPrompt = d.master_prompt;
      if ($('inspirerActions')) $('inspirerActions').style.display = 'flex';
    }
  } catch (e) {
    inspirerMessages.push({ role: 'assistant', content: 'Error: ' + e.message });
    renderInspirerChat();
  } finally {
    if (typeof window.setMatrixThinking === 'function') {
      window.setMatrixThinking(false);
    }
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
  }
}

function selectCoderJob(id) {
  coderSelectedJobId = coderSelectedJobId === id ? '' : id;
  renderJobQueue(coderJobs, 'coderJobSlider');
}

function initCoderPromptDraft() {
  const el = $('coderPromptInput');
  if (!el) return;
  try {
    const saved = localStorage.getItem('coderPromptDraft');
    if (saved && !el.value) el.value = saved;
  } catch (_) {}
  el.addEventListener('input', () => {
    try { localStorage.setItem('coderPromptDraft', el.value); } catch (_) {}
  });
}

async function restoreCoderLastRun() {
  try {
    const r = await fetch('/v1/coder/last-run', { credentials: 'same-origin' });
    if (!r.ok) return;
    const d = await r.json();
    if (d.prompt && $('coderPromptInput') && !$('coderPromptInput').value.trim()) {
      $('coderPromptInput').value = d.prompt;
    }
    if (d.model && $('coderModelInput')) {
      $('coderModelInput').value = d.model;
    }
    if (d.repo && $('coderRepoSelect')) {
      const opts = Array.from($('coderRepoSelect').options);
      if (opts.some(o => o.value === d.repo)) $('coderRepoSelect').value = d.repo;
    }
    coderTraceMeta = {
      repo: d.repo || '',
      model: d.model || '',
      prompt: d.prompt || '',
      startedAt: d.started_at || ''
    };
    if (Array.isArray(d.events) && d.events.length) {
      clearCoderFeed(false);
      tamaReplaying = true;
      for (const ev of d.events) handleCoderEvent(ev);
      tamaReplaying = false;
    }
    if (Array.isArray(d.jobs) && d.jobs.length) {
      coderJobs = d.jobs;
      renderJobQueue(coderJobs, 'coderJobSlider');
    } else if (d.status && $('coderStatusPill')) {
      $('coderStatusPill').textContent = d.status;
    }
    if (d.active && $('coderStatusPill')) {
      $('coderStatusPill').textContent = '● ' + (d.status || 'Working');
      $('coderStatusPill').style.color = 'var(--good)';
    }
  } catch (_) {}
}

function exportCoderTrace() {
  if (!coderTraceEvents.length) {
    toast('No coder trace events to export.');
    return;
  }
  const lines = [
    '# 8GB Coder Trace',
    '',
    `- **Repo:** ${coderTraceMeta.repo || '(unknown)'}`,
    `- **Model:** ${coderTraceMeta.model || '(unknown)'}`,
    `- **Started:** ${coderTraceMeta.startedAt || ''}`,
    `- **Events:** ${coderTraceEvents.length}`,
    '',
    '## Prompt',
    '',
    coderTraceMeta.prompt || '',
    '',
    '## Event Log',
    ''
  ];
  if (coderJobs.length) {
    lines.splice(lines.length - 2, 0, '## Job Queue', '');
    for (const j of coderJobs) {
      const note = j.last_error ? ` — Error: ${j.last_error}` : (j.summary ? ` — ${j.summary}` : '');
      lines.splice(lines.length - 2, 0, `- **${j.id} [${(j.status || 'queued').toUpperCase()}]** ${j.title} (\`${j.target_file || '-'}\`${j.line_hint ? ` L${j.line_hint}` : ''})${note}`);
    }
    lines.splice(lines.length - 2, 0, '');
  }
  let curType = '', curStep = null, curBuf = '';
  const flushBuf = () => {
    if (!curType) return;
    const hdr = curType === 'think' ? `### Thought (Step ${curStep || '?'})` : `### Assistant (Step ${curStep || '?'})`;
    lines.push(hdr, '', curType === 'think' ? '```text\n' + curBuf + '\n```' : curBuf, '');
    curType = ''; curStep = null; curBuf = '';
  };
  for (const ev of coderTraceEvents) {
    if (ev.type === 'think' || ev.type === 'text') {
      if (curType !== ev.type || curStep !== ev.step) { flushBuf(); curType = ev.type; curStep = ev.step; }
      curBuf += ev.delta || '';
      continue;
    }
    flushBuf();
    if (ev.type === 'status') lines.push(`- **[${ev.ts}] Status:** ${ev.phase || ''}${ev.workdir ? ` (${ev.workdir})` : ''}`);
    else if (ev.type === 'tool_start') lines.push(`### Tool Start: \`${ev.tool || ''}\` (Step ${ev.step || '?'})`, '```json', ev.args || '', '```', '');
    else if (ev.type === 'tool_done') {
      lines.push(`### Tool Done: \`${ev.tool || ''}\` (${ev.ok ? 'OK' : 'FAILED'}, Step ${ev.step || '?'})`, '', ev.summary || '');
      if (ev.diff) lines.push('', '```diff', ev.diff, '```');
      lines.push('');
    } else if (ev.type === 'error') lines.push('### Error', '', ev.message || '', '');
    else if (ev.type === 'done') lines.push(`- **[${ev.ts}] Done:** ${ev.reason || 'done'}${ev.steps != null ? ` (${ev.steps} steps)` : ''}`);
    else lines.push(`- **[${ev.ts}] ${ev.type}:** ${JSON.stringify(ev)}`);
  }
  flushBuf();
  const url = URL.createObjectURL(new Blob([lines.join('\n')], { type: 'text/markdown;charset=utf-8' }));
  const a = document.createElement('a');
  a.href = url; a.download = 'coder-trace.md';
  document.body.appendChild(a); a.click(); a.remove(); URL.revokeObjectURL(url);
}

function appendCoderCard(html) {
  const div = document.createElement('div');
  div.className = 'card';
  div.style.padding = '10px 12px';
  div.innerHTML = html;
  $('coderFeed').appendChild(div);
  div.scrollIntoView({ behavior: 'smooth', block: 'end' });
  return div;
}

async function stopCoderRun() {
  if (coderAbortCtrl) coderAbortCtrl.abort();
  await fetch('/v1/coder/stop', { method: 'POST' });
  if ($('coderStatusPill')) $('coderStatusPill').textContent = 'Stopped';
  if ($('coderRunBtn')) $('coderRunBtn').disabled = false;
  if ($('coderStopBtn')) $('coderStopBtn').disabled = true;
  if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
  if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
}

async function startCoderRun() {
  const prompt = $('coderPromptInput').value.trim();
  if (!prompt) return;
  const repo = ($('coderRepoSelect').value || ($('repoSelect') && $('repoSelect').value) || 'paged-proxy').trim();
  const model = ($('coderModelInput').value || 'bonsai').trim();
  const target_node = ($('coderTargetNode') && $('coderTargetNode').value) || 'local';

  clearCoderFeed(false);
  tamaSeenDoneJobs = new Set();
  coderTraceMeta = { repo, model, prompt, startedAt: new Date().toISOString() };
  $('coderRunBtn').disabled = true;
  $('coderStopBtn').disabled = false;
  $('coderStatusPill').textContent = '● Connecting...';
  $('coderStatusPill').style.color = 'var(--warn)';
  coderAbortCtrl = new AbortController();

  try {
    const resp = await fetch('/v1/coder/run', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        repo,
        prompt,
        model,
        max_steps: parseInt(($('coderMaxSteps') && $('coderMaxSteps').value) || '0', 10),
        target_node
      }),
      signal: coderAbortCtrl.signal
    });
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buf = '';

    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      const lines = buf.split('\n');
      buf = lines.pop();
      for (const ln of lines) {
        if (!ln.startsWith('data: ')) continue;
        let ev;
        try { ev = JSON.parse(ln.slice(6)); } catch { continue; }
        handleCoderEvent(ev);
      }
    }
  } catch (e) {
    if (e.name !== 'AbortError') {
      appendCoderCard(`<div style="color:var(--bad);font-size:12px;">Error: ${escapeHtml(e.message)}</div>`);
    }
  } finally {
    $('coderRunBtn').disabled = false;
    $('coderStopBtn').disabled = true;
    if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
  }
}

function handleCoderEvent(ev) {
  coderTraceEvents.push({ ts: new Date().toISOString(), ...ev });
  const pill = $('coderStatusPill');
  if (ev.type === 'status') {
    if (pill) {
      pill.textContent = '● ' + (ev.phase || 'Working');
      pill.style.color = 'var(--good)';
    }
    coderCurThinkEl = null;
    coderCurTextEl = null;
    coderStepStart = Date.now();
    if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
  } else if (ev.type === 'job_plan') {
    coderJobs = Array.isArray(ev.jobs) ? ev.jobs : [];
    renderJobQueue(coderJobs, 'coderJobSlider');
  } else if (ev.type === 'job_update' && ev.job) {
    const idx = coderJobs.findIndex(j => j.id === ev.job.id);
    if (idx >= 0) coderJobs[idx] = ev.job;
    else coderJobs.push(ev.job);
    renderJobQueue(coderJobs, 'coderJobSlider');
    if (!tamaReplaying && (ev.job.status || '').toLowerCase() === 'done' && !tamaSeenDoneJobs.has(ev.job.id)) {
      tamaSeenDoneJobs.add(ev.job.id);
      if (typeof window.tamaAwardXP === 'function') {
        window.tamaAwardXP(15, `Job ${ev.job.id} done! +15 XP!`);
      }
    }
  } else if (ev.type === 'think') {
    if (typeof window.setMatrixThinking === 'function') {
      window.setMatrixThinking(true, ev.delta || '');
    }
    if (typeof window.pageAvatarSetMood === 'function') {
      window.pageAvatarSetMood('thinking', 0);
    }
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(true);
    if (!coderCurThinkEl) {
      const card = appendCoderCard(`
        <details open style="font-size:12px;">
          <summary style="cursor:pointer;color:var(--muted);font-weight:600;">💭 Thinking (Step ${ev.step || 1})</summary>
          <pre class="coder-think-body" style="white-space:pre-wrap;color:var(--muted);margin-top:6px;max-height:180px;overflow:auto;font-size:11px;"></pre>
        </details>
      `);
      coderCurThinkEl = card.querySelector('.coder-think-body');
      coderCurThinkEl.dataset.summaryEl = '1';
    }
    coderCurThinkEl.textContent += ev.delta || '';
    coderCurThinkEl.scrollTop = coderCurThinkEl.scrollHeight;
    const sec = ((Date.now() - coderStepStart) / 1000).toFixed(1);
    const tps = ev.tps ? ` · ${ev.tps.toFixed(1)} tok/s` : '';
    coderCurThinkEl.parentElement.querySelector('summary').textContent = `💭 Thought ${sec}s${tps} (Step ${ev.step || 1})`;
  } else if (ev.type === 'text') {
    if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
    if (!coderCurTextEl) {
      const card = appendCoderCard(`<div class="coder-text-body" style="white-space:pre-wrap;font-size:13px;line-height:1.45;"></div>`);
      coderCurTextEl = card.querySelector('.coder-text-body');
    }
    coderCurTextEl.textContent += ev.delta || '';
  } else if (ev.type === 'tool_start') {
    if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
    coderCurThinkEl = null;
    coderCurTextEl = null;
    const icons = { scan_file: '🔍', read_lines: '📄', replace_lines: '📝', patch_file: '✏️', run_cmd: '⚡' };
    const icon = icons[ev.tool] || '🔧';
    const card = appendCoderCard(`
      <div style="display:flex;justify-content:space-between;align-items:center;font-size:12px;">
        <span><strong>${icon} ${escapeHtml(ev.tool)}</strong> <code style="color:var(--muted);">${escapeHtml((ev.args || '').slice(0, 120))}</code></span>
        <span class="coder-tool-badge" style="color:var(--warn);">running...</span>
      </div>
      <div class="coder-tool-out" style="font-size:11px;color:var(--muted);margin-top:4px;"></div>
    `);
    card.dataset.toolCallId = ev.tool_call_id || '';
    card.classList.add('coder-tool-running');
  } else if (ev.type === 'tool_done') {
    const running = document.querySelectorAll('.coder-tool-running');
    let card = null;
    if (ev.tool_call_id) {
      for (const el of running) {
        if (el.dataset.toolCallId === ev.tool_call_id) { card = el; break; }
      }
    }
    if (!card && running.length) card = running[0];
    if (card) {
      card.classList.remove('coder-tool-running');
      const badge = card.querySelector('.coder-tool-badge');
      if (badge) {
        badge.textContent = ev.ok ? '✓ done' : '✗ failed';
        badge.style.color = ev.ok ? 'var(--good)' : 'var(--bad)';
      }
      const outEl = card.querySelector('.coder-tool-out');
      if (outEl) outEl.textContent = ev.summary || '';
      if (ev.diff) {
        const pre = document.createElement('pre');
        pre.style.cssText = 'margin-top:6px;padding:8px;border-radius:6px;background:rgba(15,23,42,0.65);font-size:11px;overflow:auto;max-height:220px;';
        pre.textContent = ev.diff;
        card.appendChild(pre);
      }
      if (typeof window.pageAvatarSetSnippet === 'function' && (ev.diff || !ev.ok)) {
        window.pageAvatarSetSnippet(`${ev.tool} ${ev.ok ? 'OK' : 'FAILED'}`, ev.diff || ev.summary || '', ev.ok ? 'happy' : 'alert');
      }
    }
  } else if (ev.type === 'done') {
    if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
    if (!tamaReplaying && typeof window.tamaOnCoderDone === 'function') window.tamaOnCoderDone(ev);
    if (typeof window.pageAvatarSetSnippet === 'function') {
      window.pageAvatarSetSnippet('Coder ' + (ev.reason || 'done'), '', ev.reason === 'completed_with_failures' ? 'alert' : 'happy');
    }
    if (pill) {
      pill.textContent = '✓ Finished (' + (ev.reason || 'done') + ')';
      pill.style.color = 'var(--good)';
    }
    if (typeof refreshRepoDiff === 'function') refreshRepoDiff();
  } else if (ev.type === 'error') {
    if (typeof window.setMatrixThinking === 'function') window.setMatrixThinking(false);
    if (typeof window.tamaSetThinking === 'function') window.tamaSetThinking(false);
    if (pill) {
      pill.textContent = '✗ Error';
      pill.style.color = 'var(--bad)';
    }
    appendCoderCard(`<div style="color:var(--bad);font-size:12px;">${escapeHtml(ev.message)}</div>`);
  }
}

/* ==================== TURTLENET SWARM ==================== */

async function saveTurtleNetConfig() {
  const repo = ($('tnGitHubRepo') && $('tnGitHubRepo').value.trim()) || '';
  const ghToken = ($('tnGitHubToken') && $('tnGitHubToken').value.trim()) || '';
  const swarmToken = ($('tnSwarmToken') && $('tnSwarmToken').value.trim()) || '';
  const peers = (($('tnManualPeers') && $('tnManualPeers').value) || '')
    .split(/\r?\n/)
    .map(s => s.trim())
    .filter(Boolean);
  try {
    const r = await fetch('/v1/turtlenet/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        turtlenet_github_repo: repo,
        turtlenet_github_token: ghToken,
        turtlenet_token: swarmToken,
        turtlenet_peers: peers
      })
    });
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json();
    if ($('tnStatusMsg')) $('tnStatusMsg').textContent = d.message || 'TurtleNet config saved.';
    showTabBanner('TurtleNet Swarm config saved', 'ok', 4500);
    await loadConfig();
  } catch (e) {
    if ($('tnStatusMsg')) $('tnStatusMsg').textContent = 'Save error: ' + e.message;
    showTabBanner('TurtleNet config error: ' + e.message, 'bad', 4500);
  }
}

async function announceTurtleNetNode() {
  try {
    const r = await fetch('/v1/turtlenet/announce', { method: 'POST' });
    const txt = await r.text();
    if (!r.ok) throw new Error(txt);
    const d = JSON.parse(txt);
    if ($('tnStatusMsg')) $('tnStatusMsg').textContent = `Announced ${d.entry && d.entry.hostname} -> ${d.repo} (${d.peers_count} entries)`;
    showTabBanner(`Beacon published to ${d.repo}`, 'accent', 4500);
    await loadTurtleNetPeers();
  } catch (e) {
    if ($('tnStatusMsg')) $('tnStatusMsg').textContent = 'Announce error: ' + e.message;
    showTabBanner('Beacon announce failed: ' + e.message.slice(0, 80), 'bad', 4500);
  }
}

function useTurtleNetPeer(url) {
  const sel = $('coderTargetNode');
  if (sel) {
    if (!Array.from(sel.options).some(o => o.value === url)) {
      const opt = document.createElement('option');
      opt.value = url;
      opt.textContent = url;
      sel.appendChild(opt);
    }
    sel.value = url;
  }
  switchTab('tab6');
  showTabBanner('Coder routed to ' + url, 'accent', 4500);
}

async function loadTurtleNetPeers() {
  try {
    const r = await fetch('/v1/turtlenet/peers');
    if (!r.ok) return;
    const d = await r.json();
    const peers = Array.isArray(d.peers) ? d.peers : [];
    turtleNetOnlineCount = d.online_count || 0;
    if (tamaLastPeerOnline !== null && turtleNetOnlineCount > tamaLastPeerOnline && typeof window.tamaAwardXP === 'function') {
      window.tamaAwardXP(15, `TurtleNet peer joined (${turtleNetOnlineCount} online)! +15 XP!`);
    }
    tamaLastPeerOnline = turtleNetOnlineCount;
    if ($('nodePill')) $('nodePill').textContent = `Node: local (${turtleNetOnlineCount} online)`;
    if ($('tnOnlineBadge')) $('tnOnlineBadge').textContent = `${turtleNetOnlineCount} / ${peers.length} online`;
    if ($('tnPeersBody')) {
      $('tnPeersBody').innerHTML = peers.length
        ? peers.map(p => {
            const st = p.online ? '<span class="badge --ok">ONLINE</span>' : '<span class="badge --bad">OFFLINE</span>';
            const lat = p.online ? `${p.latency_ms} ms` : (escapeHtml(p.error || '-'));
            const act = p.online ? `<button class="primary" onclick="useTurtleNetPeer('${escapeHtml(p.url)}')">Use in Coder</button>` : '-';
            return `<tr><td><strong>${escapeHtml(p.hostname || '-')}</strong></td><td><code>${escapeHtml(p.url)}</code></td><td>${escapeHtml(p.source || '-')}</td><td>${st}</td><td>${lat}</td><td>${escapeHtml(p.active_model || '-')}</td><td>${escapeHtml(p.gpu || '-')}</td><td>${p.online ? formatUptime(p.uptime_seconds) : '-'}</td><td>${act}</td></tr>`;
          }).join('')
        : '<tr><td colspan="9" style="color:var(--muted)">No peers discovered yet. Configure GitHub repo or manual peers above.</td></tr>';
    }
    const sel = $('coderTargetNode');
    if (sel) {
      const prev = sel.value || 'local';
      const opts = ['<option value="local">local</option>'];
      for (const p of peers) {
        if (p.online) {
          opts.push(`<option value="${escapeHtml(p.url)}">${escapeHtml((p.hostname || p.url) + ' (' + p.latency_ms + 'ms)')}</option>`);
        }
      }
      sel.innerHTML = opts.join('');
      if (Array.from(sel.options).some(o => o.value === prev)) sel.value = prev;
    }
  } catch (_) {}
}

/* ==================== PAGE TAMAGOTCHI TERRARIUM ==================== */

const TAMA_KEY = 'page_tamagotchi_v1';
let tamaState = {
  fuel: 78,
  energy: 88,
  happiness: 80,
  xp: 0,
  napping: false,
  speech: 'Ready to page KV into 8GB VRAM!',
  lastTick: Date.now()
};
let tamaThinking = false;
let tamaGpuSleeping = false;
let tamaGpuBusy = false;
let tamaSpeechLockUntil = 0;
let tamaHappyUntil = 0;
let tamaYawnUntil = 0;
let tamaTurtle = { x: 96, vx: 0.35, dir: 1, step: 0 };
let tamaLeaf = null;
let tamaBall = null;
let tamaParticles = [];
let tamaRaf = 0;

function tamaClamp(v) { return Math.max(0, Math.min(100, v)); }
function tamaLevel() { return Math.max(1, Math.floor((tamaState.xp || 0) / 50) + 1); }
function tamaStageName(lvl) {
  if (lvl >= 20) return `Lv.${lvl} Enlightened 1-Bit Sage`;
  if (lvl >= 10) return `Lv.${lvl} Page Architect`;
  if (lvl >= 5) return `Lv.${lvl} Bonsai Shell`;
  return `Lv.${lvl} Hatchling`;
}

function tamaLoadState() {
  try {
    const raw = localStorage.getItem(TAMA_KEY);
    if (raw) {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object') {
        tamaState = Object.assign(tamaState, parsed);
      }
    }
  } catch (_) {}
  const mins = Math.max(0, Math.min(240, (Date.now() - (tamaState.lastTick || Date.now())) / 60000));
  if (mins > 0.5) {
    tamaState.fuel = tamaClamp(tamaState.fuel - mins * 0.25);
    if (tamaState.napping) tamaState.energy = tamaClamp(tamaState.energy + mins * 0.8);
    tamaState.lastTick = Date.now();
  }
}

function tamaSaveState() {
  tamaState.lastTick = Date.now();
  try { localStorage.setItem(TAMA_KEY, JSON.stringify(tamaState)); } catch (_) {}
}

function tamaSay(msg, lockMs = 0) {
  tamaState.speech = msg;
  if (lockMs > 0) tamaSpeechLockUntil = Date.now() + lockMs;
  if ($('tamaSpeech')) $('tamaSpeech').textContent = msg;
  tamaSaveState();
}

function tamaRenderUI() {
  const lvl = tamaLevel();
  const xpPct = Math.round(((tamaState.xp || 0) % 50) / 50 * 100);
  const f = Math.round(tamaClamp(tamaState.fuel));
  const e = Math.round(tamaClamp(tamaState.energy));
  if ($('tamaStageBadge')) $('tamaStageBadge').textContent = tamaStageName(lvl);
  if ($('tamaFuelBar')) $('tamaFuelBar').style.width = f + '%';
  if ($('tamaFuelVal')) $('tamaFuelVal').textContent = f;
  if ($('tamaEnergyBar')) $('tamaEnergyBar').style.width = e + '%';
  if ($('tamaEnergyVal')) $('tamaEnergyVal').textContent = e;
  if ($('tamaXpBar')) $('tamaXpBar').style.width = xpPct + '%';
  if ($('tamaXpVal')) $('tamaXpVal').textContent = tamaState.xp || 0;
  if ($('tamaSpeech')) $('tamaSpeech').textContent = tamaState.speech || '';
  if ($('tamaNapBtn')) $('tamaNapBtn').textContent = tamaState.napping ? '☀️ Wake' : '💤 Nap / Wake';
  const banner = $('pageTamaBanner');
  if (banner) banner.classList.toggle('thinking', tamaThinking);
}

function tamaSpawnParticles(x, y, kind, count = 4) {
  for (let i = 0; i < count; i++) {
    tamaParticles.push({
      x: x + (Math.random() - 0.5) * 18,
      y: y + (Math.random() - 0.5) * 8,
      vx: (Math.random() - 0.5) * 0.45,
      vy: -0.35 - Math.random() * 0.4,
      life: 1.0,
      kind
    });
  }
}

function tamaFeedLeaf(msg = 'Nom nom! Glowing KV leaf (+25 Fuel)!') {
  tamaState.napping = false;
  tamaState.fuel = tamaClamp(tamaState.fuel + 25);
  tamaState.happiness = tamaClamp(tamaState.happiness + 6);
  tamaHappyUntil = Date.now() + 2600;
  tamaLeaf = { x: Math.max(24, Math.min(196, tamaTurtle.x + tamaTurtle.dir * 38)), y: 12, vy: 1.1 };
  tamaSpawnParticles(tamaLeaf.x, 42, 'leaf', 4);
  tamaSay(msg, 6000);
  tamaRenderUI();
}

function tamaTossBall() {
  tamaState.napping = false;
  tamaState.happiness = tamaClamp(tamaState.happiness + 12);
  tamaState.energy = tamaClamp(tamaState.energy - 3);
  tamaHappyUntil = Date.now() + 3000;
  tamaBall = { x: tamaTurtle.x < 110 ? 195 : 24, y: 14, vx: tamaTurtle.x < 110 ? -2.2 : 2.2, vy: -1.4, life: 360 };
  tamaSay('Zoom! Chasing the token ball!', 5000);
  tamaRenderUI();
}

function tamaToggleNap() {
  tamaState.napping = !tamaState.napping;
  tamaSay(tamaState.napping ? 'Cozy shell nap... recharging!' : '*stretch* Wide awake and ready!', 5000);
  tamaRenderUI();
}

function tamaAwardXP(amount, msg) {
  const prevLvl = tamaLevel();
  tamaState.xp = (tamaState.xp || 0) + Math.max(0, amount || 0);
  const nextLvl = tamaLevel();
  tamaSpawnParticles(tamaTurtle.x, 30, 'spark', 5);
  const text = nextLvl > prevLvl ? `LEVEL UP! ${tamaStageName(nextLvl)}!` : (msg || `+${amount} XP!`);
  tamaSay(text, 7000);
  tamaRenderUI();
}

function tamaSetThinking(on) {
  tamaThinking = !!on;
  const banner = $('pageTamaBanner');
  if (banner) banner.classList.toggle('thinking', tamaThinking);
  if (tamaThinking && Date.now() > tamaSpeechLockUntil) {
    tamaSay('Zen mode... actively <think>-ing ✨');
  }
}

function tamaOnPrebake() {
  tamaFeedLeaf('Yum! Page 0 pre-baked (+25 KV Fuel)!');
}

function tamaOnCoderDone(ev) {
  tamaAwardXP(40, 'Coder finished! +40 XP!');
  if ((ev && ev.steps >= 4) || coderJobs.length >= 2) {
    tamaState.energy = tamaClamp(tamaState.energy - 8);
    tamaYawnUntil = Date.now() + 3500;
    tamaRenderUI();
  }
}

function tamaOnStatus(s) {
  tamaGpuSleeping = !!s.gpu_sleeping;
  tamaGpuBusy = !!s.gpu_busy;
  const ls = s.lifetime_stats || {};
  if (tamaLastTokensServed !== null && (ls.tokens_served || 0) > tamaLastTokensServed) {
    tamaState.fuel = tamaClamp(tamaState.fuel + 6);
    tamaSaveState();
  }
  tamaLastTokensServed = ls.tokens_served || 0;
  const pb = s.prebake_cache_warmed_pages || 0;
  if (tamaLastPrebakeCount !== null && pb > tamaLastPrebakeCount) {
    tamaFeedLeaf('Yum! Page 0 pre-baked (+25 KV Fuel)!');
  }
  tamaLastPrebakeCount = pb;
  if (Date.now() > tamaSpeechLockUntil) {
    if (tamaGpuSleeping) tamaSay('GPU is sleeping—recharging shell...');
    else if (tamaThinking) tamaSay('Zen mode... actively <think>-ing ✨');
    else if (tamaState.fuel < 20) tamaSay('Getting hungry... feed a KV leaf or pre-bake!');
    else if (tamaGpuBusy) tamaSay('Streaming tokens cleanly inside VRAM!');
  }
  tamaRenderUI();
}

function tamaDrawScene(now) {
  const canvas = $('pageTamaCanvas');
  if (!canvas) { tamaRaf = requestAnimationFrame(tamaDrawScene); return; }
  const ctx = canvas.getContext('2d');
  const W = canvas.width, H = canvas.height;
  const asleep = tamaState.napping || tamaGpuSleeping;
  const lvl = tamaLevel();

  // Terrarium background + mossy floor
  ctx.fillStyle = '#07110e';
  ctx.fillRect(0, 0, W, H);
  ctx.fillStyle = '#0e1f18';
  ctx.fillRect(0, 38, W, 20);
  ctx.fillStyle = '#143326';
  ctx.fillRect(0, 44, W, 14);
  ctx.fillStyle = '#23593f';
  for (let i = 0; i < W; i += 10) {
    ctx.fillRect(i, 44 + ((i / 10) % 2), 6, 3);
  }
  // Subtle pebbles & moss tufts
  ctx.fillStyle = '#2d6a4f';
  ctx.fillRect(18, 41, 4, 3); ctx.fillRect(68, 42, 6, 2); ctx.fillRect(156, 41, 4, 3); ctx.fillRect(198, 42, 4, 2);
  ctx.fillStyle = '#334155';
  ctx.fillRect(42, 50, 8, 4); ctx.fillRect(128, 51, 10, 4); ctx.fillRect(182, 49, 6, 4);
  // Firefly shimmer
  ctx.fillStyle = `rgba(125,211,252,${0.2 + 0.25 * Math.sin(now * 0.004)})`;
  ctx.fillRect(30, 12 + Math.round(Math.sin(now * 0.002) * 3), 2, 2);
  ctx.fillRect(178, 16 + Math.round(Math.cos(now * 0.0025) * 3), 2, 2);

  // Update turtle movement
  if (!asleep) {
    let targetX = null;
    if (tamaBall) targetX = tamaBall.x;
    else if (tamaLeaf) targetX = tamaLeaf.x;
    if (targetX !== null) {
      const dx = targetX - tamaTurtle.x;
      tamaTurtle.dir = dx >= 0 ? 1 : -1;
      if (Math.abs(dx) > 4) tamaTurtle.x += tamaTurtle.dir * 1.15;
    } else {
      tamaTurtle.x += tamaTurtle.vx;
      if (tamaTurtle.x < 22) { tamaTurtle.x = 22; tamaTurtle.vx = 0.35; tamaTurtle.dir = 1; }
      if (tamaTurtle.x > 198) { tamaTurtle.x = 198; tamaTurtle.vx = -0.35; tamaTurtle.dir = -1; }
    }
    tamaTurtle.step += 0.14;
  }

  const tx = Math.round(tamaTurtle.x);
  const ty = asleep ? 39 : 37 - Math.abs(Math.round(Math.sin(tamaTurtle.step) * 1.2));

  // Zen Aura when thinking
  if (tamaThinking) {
    const r = 18 + Math.sin(now * 0.008) * 3;
    const grad = ctx.createRadialGradient(tx, ty - 2, 2, tx, ty - 2, r + 8);
    grad.addColorStop(0, 'rgba(250,204,21,0.38)');
    grad.addColorStop(0.55, 'rgba(56,189,248,0.28)');
    grad.addColorStop(1, 'rgba(56,189,248,0)');
    ctx.fillStyle = grad;
    ctx.beginPath();
    ctx.arc(tx, ty - 2, r + 8, 0, Math.PI * 2);
    ctx.fill();
    ctx.fillStyle = '#fde047';
    const sx = tx + Math.round(Math.cos(now * 0.006) * 18);
    const sy = ty - 6 + Math.round(Math.sin(now * 0.006) * 10);
    ctx.fillRect(sx, sy, 2, 2);
    ctx.fillRect(tx * 2 - sx, ty - 12 - (sy - ty), 2, 2);
  }

  // Draw pixel-art turtle Page
  const shellMain = lvl >= 20 ? '#eab308' : (lvl >= 10 ? '#06b6d4' : (lvl >= 5 ? '#10b981' : '#2ea043'));
  const shellDark = lvl >= 20 ? '#854d0e' : (lvl >= 10 ? '#0e7490' : '#166534');
  // Legs
  if (!asleep) {
    const stride = Math.round(Math.sin(tamaTurtle.step * 2) * 2);
    ctx.fillStyle = '#4ade80';
    ctx.fillRect(tx - 9 + stride, ty + 6, 4, 4);
    ctx.fillRect(tx + 5 - stride, ty + 6, 4, 4);
    // Tail
    ctx.fillRect(tx - tamaTurtle.dir * 13, ty + 3, 3, 2);
  }
  // Shell
  ctx.fillStyle = shellDark;
  ctx.fillRect(tx - 11, ty - 1, 22, 8);
  ctx.fillRect(tx - 8, ty - 5, 16, 4);
  ctx.fillStyle = shellMain;
  ctx.fillRect(tx - 9, ty, 18, 5);
  ctx.fillRect(tx - 6, ty - 4, 12, 4);
  ctx.fillStyle = '#bbf7d0';
  ctx.fillRect(tx - 4, ty - 2, 3, 2);
  ctx.fillRect(tx + 2, ty, 3, 2);
  // Bonsai sprout for Lv.5+
  if (lvl >= 5) {
    ctx.fillStyle = '#78350f';
    ctx.fillRect(tx - 1, ty - 8, 2, 3);
    ctx.fillStyle = '#4ade80';
    ctx.fillRect(tx - 3, ty - 10, 6, 2);
  }
  // Head
  if (!asleep) {
    const hx = tx + tamaTurtle.dir * 11;
    ctx.fillStyle = '#4ade80';
    ctx.fillRect(hx - 3, ty - 3, 7, 6);
    ctx.fillStyle = '#0d1117';
    if (Date.now() < tamaHappyUntil) {
      ctx.fillRect(hx + (tamaTurtle.dir > 0 ? 1 : -2), ty - 1, 2, 1);
    } else if (Date.now() < tamaYawnUntil) {
      ctx.fillRect(hx + (tamaTurtle.dir > 0 ? 1 : -2), ty + 1, 2, 2);
    } else {
      ctx.fillRect(hx + (tamaTurtle.dir > 0 ? 1 : -2), ty - 2, 2, 2);
    }
  } else {
    // Floating Zzz
    ctx.fillStyle = '#93c5fd';
    ctx.font = 'bold 9px monospace';
    const zOff = (now * 0.015) % 14;
    ctx.fillText('z', tx + 8, ty - 6 - zOff);
  }

  // Leaf physics
  if (tamaLeaf) {
    if (tamaLeaf.y < 41) tamaLeaf.y += tamaLeaf.vy;
    ctx.fillStyle = '#4ade80';
    ctx.fillRect(Math.round(tamaLeaf.x) - 4, Math.round(tamaLeaf.y) - 2, 8, 4);
    ctx.fillStyle = '#bbf7d0';
    ctx.fillRect(Math.round(tamaLeaf.x) - 1, Math.round(tamaLeaf.y) - 1, 3, 2);
    if (Math.abs(tamaLeaf.x - tamaTurtle.x) < 14 && tamaLeaf.y >= 38) {
      tamaSpawnParticles(tamaLeaf.x, 40, 'spark', 6);
      tamaLeaf = null;
    }
  }

  // Ball physics
  if (tamaBall) {
    tamaBall.x += tamaBall.vx;
    tamaBall.y += tamaBall.vy;
    tamaBall.vy += 0.16;
    if (tamaBall.y > 42) { tamaBall.y = 42; tamaBall.vy *= -0.68; tamaBall.vx *= 0.96; }
    if (tamaBall.x < 8 || tamaBall.x > W - 8) { tamaBall.vx *= -0.85; tamaBall.x = Math.max(8, Math.min(W - 8, tamaBall.x)); }
    if (Math.abs(tamaBall.x - tamaTurtle.x) < 13 && Math.abs(tamaBall.y - ty) < 12) {
      tamaBall.vx = tamaTurtle.dir * 2.1;
      tamaBall.vy = -2.0;
      tamaSpawnParticles(tamaBall.x, tamaBall.y, 'heart', 2);
    }
    ctx.fillStyle = '#facc15';
    ctx.beginPath();
    ctx.arc(tamaBall.x, tamaBall.y, 4, 0, Math.PI * 2);
    ctx.fill();
    tamaBall.life--;
    if (tamaBall.life <= 0) tamaBall = null;
  }

  // Particles
  tamaParticles = tamaParticles.filter(p => {
    p.x += p.vx; p.y += p.vy; p.life -= 0.025;
    if (p.life <= 0) return false;
    ctx.globalAlpha = Math.max(0, p.life);
    ctx.fillStyle = p.kind === 'heart' ? '#fb7185' : (p.kind === 'leaf' ? '#4ade80' : '#38bdf8');
    ctx.fillRect(Math.round(p.x), Math.round(p.y), 3, 3);
    ctx.globalAlpha = 1;
    return true;
  });

  tamaRaf = requestAnimationFrame(tamaDrawScene);
}

function initPageTamagotchi() {
  tamaLoadState();
  tamaRenderUI();
  const canvas = $('pageTamaCanvas');
  if (canvas) {
    canvas.addEventListener('click', () => {
      tamaState.napping = false;
      tamaState.happiness = tamaClamp(tamaState.happiness + 10);
      tamaState.xp = (tamaState.xp || 0) + 2;
      tamaHappyUntil = Date.now() + 2600;
      tamaSpawnParticles(tamaTurtle.x, 28, 'heart', 4);
      tamaSay('*happy chirp* Thanks for the scritches! (+2 XP)', 4500);
      tamaRenderUI();
    });
  }
  setInterval(() => {
    if (tamaState.napping || tamaGpuSleeping) {
      tamaState.energy = tamaClamp(tamaState.energy + 3);
      tamaState.fuel = tamaClamp(tamaState.fuel - 0.3);
    } else if (tamaGpuBusy || tamaThinking) {
      tamaState.energy = tamaClamp(tamaState.energy - 0.6);
      tamaState.fuel = tamaClamp(tamaState.fuel - 0.8);
    } else {
      tamaState.fuel = tamaClamp(tamaState.fuel - 0.5);
      tamaState.energy = tamaClamp(tamaState.energy + 0.5);
    }
    tamaSaveState();
    tamaRenderUI();
  }, 15000);
  if (!tamaRaf) tamaRaf = requestAnimationFrame(tamaDrawScene);
}

window.tamaFeedLeaf = tamaFeedLeaf;
window.tamaTossBall = tamaTossBall;
window.tamaToggleNap = tamaToggleNap;
window.tamaAwardXP = tamaAwardXP;
window.tamaSetThinking = tamaSetThinking;
window.tamaOnPrebake = tamaOnPrebake;
window.tamaOnCoderDone = tamaOnCoderDone;
window.tamaOnStatus = tamaOnStatus;

/* ==================== BOOTSTRAP ==================== */

function refreshAll() {
  fetchStatus();
  fetchPages();
}

syncHotPlugBadge();
initPageTamagotchi();
initCoderPromptDraft();
initInspirerAttachHandlers();
loadConfig();
loadBlockStudio();
loadRepos().then(restoreCoderLastRun);
loadTurtleNetPeers();
connectPhaseSSE();
refreshAll();
setInterval(refreshAll, 2500);
