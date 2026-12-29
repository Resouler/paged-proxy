(() => {
  const GLYPHS = ['0', '1', 'A', 'F', '7', 'C', 'T', 'U', 'R', 'L', 'E', 'PAGE', '🐢'];
  const THINK_PALETTE = ['#38bdf8', '#34d399', '#fde047'];
  const SURGE_MS = 2200;
  const COL_W = 18;

  let rafId = 0;
  let lastFrame = 0;
  let surgeUntil = 0;
  let boostUntil = 0;
  let thinking = false;
  let thinkGlow = 0;
  let boostBlend = 0;
  let mode = 'idle'; // 'surge' | 'ambient'
  let cols = [];
  let surgeCols = [];
  let width = 0;
  let height = 0;
  let thinkTokens = [];
  const MAX_THINK_TOKENS = 48;

  function getCanvas() {
    return document.getElementById('turtleMatrixCanvas');
  }

  function layoutColumns() {
    const canvas = getCanvas();
    if (!canvas) return;
    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    width = window.innerWidth;
    height = window.innerHeight;
    canvas.width = Math.max(1, Math.floor(width * dpr));
    canvas.height = Math.max(1, Math.floor(height * dpr));
    canvas.style.width = width + 'px';
    canvas.style.height = height + 'px';
    const ctx = canvas.getContext('2d');
    if (ctx) ctx.setTransform(dpr, 0, 0, dpr, 0, 0);

    surgeCols = [];
    for (let x = 4; x < width - 8; x += COL_W) {
      surgeCols.push({
        x,
        y: -Math.random() * height,
        spd: 2.8 + Math.random() * 4.4,
        token: '',
        colorIdx: Math.floor(Math.random() * THINK_PALETTE.length),
      });
    }

    const wrap = document.querySelector('.wrap');
    const rect = wrap ? wrap.getBoundingClientRect() : { left: width * 0.1, right: width * 0.9 };
    cols = [];
    for (let x = 4; x < rect.left - 8; x += COL_W) {
      cols.push({
        x,
        y: -Math.random() * height,
        spd: 2.0 + Math.random() * 3.4,
        token: '',
        colorIdx: Math.floor(Math.random() * THINK_PALETTE.length),
      });
    }
    for (let x = rect.right + 8; x < width - 12; x += COL_W) {
      cols.push({
        x,
        y: -Math.random() * height,
        spd: 2.0 + Math.random() * 3.4,
        token: '',
        colorIdx: Math.floor(Math.random() * THINK_PALETTE.length),
      });
    }
  }

  function pushThinkSnippet(snippet) {
    if (!snippet) return;
    const parts = String(snippet)
      .replace(/[\r\n\t]+/g, ' ')
      .split(/\s+/)
      .map(t => t.trim())
      .filter(t => t.length >= 2 && t.length <= 16);
    for (const tok of parts) {
      thinkTokens.push(tok);
      if (thinkTokens.length > MAX_THINK_TOKENS) thinkTokens.shift();
    }
  }

  function pickGlyph(col, isEnlightened) {
    if (isEnlightened && thinkTokens.length > 0 && Math.random() < 0.24) {
      return thinkTokens[Math.floor(Math.random() * thinkTokens.length)];
    }
    const r = Math.random();
    if (r < 0.03) return '🐢';
    if (r < 0.07) return 'PAGE';
    return GLYPHS[Math.floor(Math.random() * 11)];
  }

  function startLoop() {
    if (rafId) return;
    lastFrame = performance.now();
    rafId = requestAnimationFrame(frame);
  }

  function frame(now) {
    const canvas = getCanvas();
    if (!canvas) {
      rafId = 0;
      return;
    }
    const ctx = canvas.getContext('2d');
    if (!ctx) {
      rafId = 0;
      return;
    }
    const dt = Math.min(2.5, Math.max(0.25, (now - lastFrame) / 16.67));
    lastFrame = now;

    const isSurge = now < surgeUntil;
    if (isSurge && mode !== 'surge') {
      mode = 'surge';
      canvas.style.zIndex = '9999';
      canvas.style.opacity = '0.88';
      ctx.clearRect(0, 0, width, height);
    } else if (!isSurge && mode === 'surge') {
      mode = 'ambient';
      canvas.style.zIndex = '0';
      ctx.clearRect(0, 0, width, height);
    }

    const boostTarget = now < boostUntil ? 1 : 0;
    boostBlend += (boostTarget - boostBlend) * Math.min(1, 0.14 * dt);

    const thinkTarget = thinking ? 1 : 0;
    thinkGlow += (thinkTarget - thinkGlow) * Math.min(1, 0.08 * dt);

    if (mode === 'surge') {
      canvas.style.opacity = '0.88';
      ctx.fillStyle = 'rgba(13, 17, 23, 0.16)';
      ctx.fillRect(0, 0, width, height);
      ctx.shadowBlur = 6;
      ctx.shadowColor = '#22c55e';
      ctx.fillStyle = '#22c55e';
      ctx.font = 'bold 12px ui-monospace, monospace';
      for (const c of surgeCols) {
        const g = pickGlyph(c, false);
        ctx.fillText(g, c.x, c.y);
        c.y += c.spd * 3.8 * dt;
        if (c.y > height + 24 && Math.random() > 0.90) c.y = -20;
      }
      ctx.shadowBlur = 0;
      rafId = requestAnimationFrame(frame);
      return;
    }

    // Ambient side-gutter rain strictly outside .wrap
    const targetOpacity = Math.max(0.45, 0.45 + boostBlend * 0.40, thinkGlow * 0.37);
    canvas.style.zIndex = '0';
    canvas.style.opacity = cols.length ? targetOpacity.toFixed(3) : '0';

    if (!cols.length) {
      ctx.clearRect(0, 0, width, height);
      rafId = requestAnimationFrame(frame);
      return;
    }

    const fadeAlpha = thinkGlow > 0.25 ? 0.14 : 0.18;
    ctx.fillStyle = `rgba(13, 17, 23, ${fadeAlpha})`;
    ctx.fillRect(0, 0, width, height);

    const speedMult = 1 + Math.max(boostBlend * 1.5, thinkGlow * 1.2);
    const enlightened = thinkGlow > 0.15;
    ctx.font = 'bold 12px ui-monospace, monospace';

    for (const c of cols) {
      if (enlightened) {
        const colColor = THINK_PALETTE[c.colorIdx % THINK_PALETTE.length];
        ctx.fillStyle = colColor;
        ctx.shadowColor = colColor;
        ctx.shadowBlur = 4 + thinkGlow * 8;
        if (Math.random() < 0.04) c.colorIdx = (c.colorIdx + 1) % THINK_PALETTE.length;
      } else {
        ctx.fillStyle = boostBlend > 0.2 ? '#4ade80' : '#22c55e';
        ctx.shadowColor = '#22c55e';
        ctx.shadowBlur = boostBlend * 6;
      }
      const g = pickGlyph(c, enlightened);
      ctx.fillText(g, c.x, c.y);
      c.y += c.spd * 2.1 * speedMult * dt;
      if (c.y > height + 24 && Math.random() > 0.92) c.y = -20;
    }
    ctx.shadowBlur = 0;
    rafId = requestAnimationFrame(frame);
  }

  function runPageMatrix() {
    layoutColumns();
    mode = 'surge';
    surgeUntil = performance.now() + SURGE_MS;
    const canvas = getCanvas();
    if (canvas) {
      canvas.style.zIndex = '9999';
      canvas.style.opacity = '0.88';
    }
    startLoop();
  }

  function boostPageMatrix(ms = 1500) {
    if (!cols.length) layoutColumns();
    boostUntil = Math.max(boostUntil, performance.now() + Math.max(200, ms));
    startLoop();
  }

  function setMatrixThinking(active, snippet = '') {
    thinking = !!active;
    if (thinking && snippet) pushThinkSnippet(snippet);
    if (!thinking && thinkTokens.length > 16) thinkTokens = thinkTokens.slice(-8);
    if (!cols.length) layoutColumns();
    startLoop();
  }

  let resizeTimer = 0;
  window.addEventListener('resize', () => {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(layoutColumns, 120);
  });

  window.runPageMatrix = runPageMatrix;
  window.runTurtleMatrix = runPageMatrix; // backwards-compatibility alias
  window.boostPageMatrix = boostPageMatrix;
  window.setMatrixThinking = setMatrixThinking;

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', runPageMatrix);
  } else {
    runPageMatrix();
  }
})();
