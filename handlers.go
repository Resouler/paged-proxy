package main

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed dashboard.html
var embeddedDashboardHTML string

//go:embed ui/*
var embeddedUIFS embed.FS

var proxyStartTime = time.Now()

type OracleQuota struct {
	Date string `json:"date"`
	Used int    `json:"used"`
}

type FIFOQueue struct {
	mu      sync.Mutex
	waiters []chan struct{}
	active  bool
	depth   atomic.Int64
}

func (q *FIFOQueue) Acquire(ctx context.Context) bool {
	q.mu.Lock()
	if !q.active && len(q.waiters) == 0 {
		q.active = true
		q.mu.Unlock()
		return true
	}
	ch := make(chan struct{}, 1)
	q.waiters = append(q.waiters, ch)
	q.depth.Store(int64(len(q.waiters)))
	q.mu.Unlock()

	select {
	case <-ch:
		return true
	case <-ctx.Done():
		q.mu.Lock()
		removed := false
		for i, w := range q.waiters {
			if w == ch {
				q.waiters = append(q.waiters[:i], q.waiters[i+1:]...)
				removed = true
				break
			}
		}
		q.depth.Store(int64(len(q.waiters)))
		q.mu.Unlock()
		if !removed {
			select {
			case <-ch:
				q.Release()
			default:
			}
		}
		return false
	}
}

func (q *FIFOQueue) Release() {
	q.mu.Lock()
	if len(q.waiters) > 0 {
		next := q.waiters[0]
		q.waiters = q.waiters[1:]
		q.depth.Store(int64(len(q.waiters)))
		q.mu.Unlock()
		next <- struct{}{}
		return
	}
	q.active = false
	q.depth.Store(0)
	q.mu.Unlock()
}

type PhaseEvent struct {
	Phase     string  `json:"phase"`
	Model     string  `json:"model,omitempty"`
	Backend   string  `json:"backend,omitempty"`
	TokensSec float64 `json:"tokens_per_sec,omitempty"`
	Timestamp string  `json:"timestamp"`
}

type ProxyServer struct {
	cfgStore        *ConfigStore
	pm              *PageManager
	stats           *StatsStore
	memory          *MemoryStore
	wd              *Watchdog
	alerts          *AlertDispatcher
	auth            *RemoteAuthManager
	vault           *VaultManager
	fifo            *FIFOQueue
	backendQueuesMu sync.Mutex
	backendQueues   map[string]*FIFOQueue
	activeCancelMu  sync.Mutex
	activeCancels   map[uint64]context.CancelFunc
	nextGenID       atomic.Uint64
	phaseMu         sync.Mutex
	phaseSubs       map[chan PhaseEvent]struct{}
	currentPhase    atomic.Value
	loopBreaker     *LoopBreaker
	gpuBusy         atomic.Bool
	activeMode      atomic.Value
	lastGPUActivity atomic.Int64
	nudgeFlag       atomic.Bool
	startTime       time.Time
	reqMapReduce    atomic.Uint64
	reqAgent        atomic.Uint64
	nudgeCount      atomic.Uint64
	coderQueueDepth atomic.Int64
	oracleMu        sync.Mutex
	xrayMu          sync.RWMutex
	lastXRay        TurnXRay
}

func NewProxyServer(cs *ConfigStore, pm *PageManager, ss *StatsStore, wd *Watchdog) *ProxyServer {
	alerts := NewAlertDispatcher(cs)
	auth := NewRemoteAuthManager(cs, alerts)
	vault := NewVaultManager(cs, auth, alerts)
	pm.SetScrubber(vault.ScrubSecrets)

	s := &ProxyServer{
		cfgStore:      cs,
		pm:            pm,
		memory:        NewMemoryStore(pm.DataDir(), pm.ScrubText),
		stats:         ss,
		wd:            wd,
		alerts:        alerts,
		auth:          auth,
		vault:         vault,
		fifo:          &FIFOQueue{},
		backendQueues: make(map[string]*FIFOQueue),
		activeCancels: make(map[uint64]context.CancelFunc),
		phaseSubs:     make(map[chan PhaseEvent]struct{}),
		loopBreaker:   NewLoopBreaker(),
		startTime:     time.Now(),
	}
	s.activeMode.Store("idle")
	s.currentPhase.Store("Idle")
	s.lastGPUActivity.Store(time.Now().UnixNano())
	return s
}

func (s *ProxyServer) SetSecurityManagers(alerts *AlertDispatcher, auth *RemoteAuthManager, vault *VaultManager) {
	if alerts != nil {
		s.alerts = alerts
	}
	if auth != nil {
		s.auth = auth
	}
	if vault != nil {
		s.vault = vault
		s.pm.SetScrubber(vault.ScrubSecrets)
		if s.memory != nil {
			s.memory.SetScrubber(vault.ScrubSecrets)
		}
	}
}

func (s *ProxyServer) queueForBackend(backend string) *FIFOQueue {
	b := strings.TrimRight(strings.TrimSpace(backend), "/")
	s.backendQueuesMu.Lock()
	defer s.backendQueuesMu.Unlock()
	if q, ok := s.backendQueues[b]; ok {
		return q
	}
	q := &FIFOQueue{}
	s.backendQueues[b] = q
	return q
}

func (s *ProxyServer) totalQueueDepth() int64 {
	total := s.fifo.depth.Load() + s.coderQueueDepth.Load()
	s.backendQueuesMu.Lock()
	for _, q := range s.backendQueues {
		total += q.depth.Load()
	}
	s.backendQueuesMu.Unlock()
	return total
}

func (s *ProxyServer) setPhase(phase, model, backend string, tokSec float64) {
	s.currentPhase.Store(phase)
	ev := PhaseEvent{
		Phase:     phase,
		Model:     model,
		Backend:   backend,
		TokensSec: tokSec,
		Timestamp: time.Now().Format(time.RFC3339),
	}
	s.phaseMu.Lock()
	for ch := range s.phaseSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	s.phaseMu.Unlock()
}

func (s *ProxyServer) registerActiveCancel(cancel context.CancelFunc) uint64 {
	id := s.nextGenID.Add(1)
	s.activeCancelMu.Lock()
	s.activeCancels[id] = cancel
	s.activeCancelMu.Unlock()
	return id
}

func (s *ProxyServer) unregisterActiveCancel(id uint64) {
	s.activeCancelMu.Lock()
	delete(s.activeCancels, id)
	s.activeCancelMu.Unlock()
}

func (s *ProxyServer) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRootOrProxy)
	mux.HandleFunc("/manifest.json", s.handleManifest)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/stats", s.handleStatus)
	mux.HandleFunc("/v1/status", s.handleStatus)
	mux.HandleFunc("/v1/pages", s.handlePages)
	mux.HandleFunc("/v1/workspace/files", s.handleWorkspaceFiles)
	mux.HandleFunc("/v1/checkpoints", s.handleCheckpoints)
	mux.HandleFunc("/v1/config", s.handleConfig)
	mux.HandleFunc("/v1/messages", s.handleAnthropicMessages)
	mux.HandleFunc("/v1/sleep", s.handleSleep)
	mux.HandleFunc("/v1/wake", s.handleWake)
	mux.HandleFunc("/v1/abort", s.handleAbort)
	mux.HandleFunc("/v1/events", s.handlePhaseEvents)
	mux.HandleFunc("/v1/undo", s.handleUndo)
	mux.HandleFunc("/v1/ask-turtle", s.handleAskTurtle)
	mux.HandleFunc("/v1/autoconfig", s.handleAutoConfig)
	mux.HandleFunc("/v1/inspect-template", s.handleInspectTemplate)
	mux.HandleFunc("/v1/2fa/setup", s.auth.HandleSetup)
	mux.HandleFunc("/v1/2fa/verify", s.auth.HandleVerify)
	mux.HandleFunc("/v1/vault/status", s.vault.HandleVaultStatus)
	mux.HandleFunc("/v1/vault/unlock", s.vault.HandleVaultUnlock)
	mux.HandleFunc("/v1/vault/lock", s.vault.HandleVaultLock)
	mux.HandleFunc("/v1/vault/secrets", s.vault.HandleVaultSecrets)
	mux.HandleFunc("/v1/projects/import", s.vault.HandleProjectsImport)
	mux.HandleFunc("/v1/projects/diff", s.vault.HandleProjectsDiff)
	mux.HandleFunc("/v1/projects/push", s.vault.HandleProjectsPush)
	mux.HandleFunc("/v1/coder/run", s.handleCoderRun)
	mux.HandleFunc("/v1/coder/stop", s.handleCoderStop)
	mux.HandleFunc("/v1/coder/inspire", s.handleCoderInspire)
	mux.HandleFunc("/v1/ui/blocks", s.handleUIBlocks)
	mux.HandleFunc("/ui/avatar/", s.handleUIAvatarAsset)
	mux.HandleFunc("/ui/", s.handleUIAsset)
	mux.HandleFunc("/v1/alerts/test", s.alerts.HandleTestAlert)
	mux.HandleFunc("/v1/debug-bundle", s.handleDebugBundle)
	mux.HandleFunc("/nudge", s.handleNudge)
	mux.HandleFunc("/v1/turtlenet/ping", s.handleTurtleNetPing)
	mux.HandleFunc("/v1/turtlenet/announce", s.handleTurtleNetAnnounce)
	mux.HandleFunc("/v1/turtlenet/peers", s.handleTurtleNetPeers)
	mux.HandleFunc("/v1/turtlenet/config", s.handleTurtleNetConfig)
	mux.HandleFunc("/v1/memory", s.handleMemory)
	mux.HandleFunc("/v1/audio/status", s.handleAudioStatus)
	mux.HandleFunc("/v1/audio/speech", s.handleAudioSpeech)
	mux.HandleFunc("/v1/audio/transcriptions", s.handleAudioTranscriptions)
	return s.wrapTurtleNetSandbox(mux)
}

func (s *ProxyServer) StartIdlePrebaker(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cfg := s.cfgStore.Get()
			if s.gpuBusy.Load() || s.wd.IsSleeping() {
				continue
			}
			idleFor := time.Since(time.Unix(0, s.lastGPUActivity.Load()))
			if idleFor >= time.Duration(cfg.IdlePrebakeSeconds)*time.Second {
				s.pm.PrebakeWorkspace(cfg)
				s.lastGPUActivity.Store(time.Now().UnixNano())
			}
		}
	}
}

func (s *ProxyServer) loadOracleQuota(cfg ProxyConfig) (OracleQuota, int) {
	today := time.Now().Format("2006-01-02")
	q := OracleQuota{Date: today, Used: 0}
	if data, err := os.ReadFile(cfg.SimulacrumOracle.QuotaFile); err == nil {
		var parsed OracleQuota
		if json.Unmarshal(data, &parsed) == nil && parsed.Date == today {
			q = parsed
		}
	}
	rem := cfg.SimulacrumOracle.DailyLimit - q.Used
	if rem < 0 {
		rem = 0
	}
	return q, rem
}

func loadLessonsText(cfg ProxyConfig) string {
	data, err := os.ReadFile(cfg.SimulacrumOracle.LessonsFile)
	if err != nil {
		return ""
	}
	txt := strings.TrimSpace(string(data))
	if len(txt) > cfg.SimulacrumOracle.MaxLessonsChars {
		txt = txt[len(txt)-cfg.SimulacrumOracle.MaxLessonsChars:]
	}
	return txt
}

func matchRoutePattern(pattern, model string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return false
	}
	if p == "*" {
		return true
	}
	if strings.Contains(p, "*") {
		esc := regexp.QuoteMeta(p)
		esc = strings.ReplaceAll(esc, `\*`, `.*`)
		if re, err := regexp.Compile("(?i)^" + esc + "$"); err == nil {
			return re.MatchString(model)
		}
	}
	return strings.EqualFold(p, model)
}

func (s *ProxyServer) resolveRoute(cfg ProxyConfig, model string) (backend, fallback, apiKey, profName string, prof ModelProfile) {
	backend = cfg.Backend
	profName, prof = ResolveProfile(cfg, model)
	for _, rt := range cfg.Routes {
		if matchRoutePattern(rt.Pattern, model) {
			if rt.Backend != "" {
				backend = rt.Backend
			}
			fallback = rt.FallbackBackend
			apiKey = rt.APIKey
			if rt.Profile != "" {
				if p, ok := cfg.Profiles[rt.Profile]; ok {
					profName = rt.Profile
					prof = p
				}
			}
			break
		}
	}
	if backend == "" || backend == "auto" {
		if backs := cfg.ActiveBackends(); len(backs) > 0 {
			backend = backs[0]
		} else {
			backend = "http://127.0.0.1:8081"
		}
	}
	return strings.TrimRight(backend, "/"), strings.TrimRight(fallback, "/"), apiKey, profName, prof
}

func (s *ProxyServer) buildStatusMap() map[string]interface{} {
	cfg := s.cfgStore.Get()
	pages, virtToks, page0Toks := s.pm.ListPages()
	s.oracleMu.Lock()
	quota, rem := s.loadOracleQuota(cfg)
	s.oracleMu.Unlock()

	sinkChars := s.pm.lastSinkChars.Load()
	winChars := s.pm.lastWindowChars.Load()
	estAttToks := 0
	if attChars := sinkChars + winChars; attChars > 0 {
		estAttToks = int(math.Ceil(float64(attChars) / 3.2))
	}

	s.xrayMu.RLock()
	xray := s.lastXRay
	s.xrayMu.RUnlock()

	return map[string]interface{}{
		"uptime_seconds":               int64(time.Since(proxyStartTime).Seconds()),
		"active_mode":                  s.activeMode.Load(),
		"live_phase":                   s.currentPhase.Load(),
		"active_profile":               cfg.ActiveProfile,
		"gpu_busy":                     s.gpuBusy.Load(),
		"gpu_sleeping":                 s.wd.IsSleeping(),
		"queue_depth":                  s.totalQueueDepth(),
		"passthrough_mode":             cfg.V3Part2.PassthroughMode,
		"requests_map_reduce":          s.reqMapReduce.Load(),
		"requests_agent":               s.reqAgent.Load(),
		"current_sink_chars":           sinkChars,
		"current_sliding_window_chars": winChars,
		"est_attention_tokens":         estAttToks,
		"attention_window_tokens":      cfg.EffectiveAttentionWindowTokens(),
		"page0_tokens":                 page0Toks,
		"virtual_tokens_used":          virtToks,
		"max_virtual_tokens":           cfg.EffectiveMaxVirtualTokens(),
		"virtual_pages_count":          len(pages),
		"workspaces":                   s.pm.ListWorkspaces(),
		"prebaked_files":               s.pm.ListPrebakedFiles(),
		"undo_snapshots":               s.pm.ListUndoSnapshots(),
		"tracebacks_collapsed":         s.pm.tracebacksCleaned.Load(),
		"nudge_events_triggered":       s.nudgeCount.Load(),
		"full_write_guards_triggered":  s.pm.fullWriteGuards.Load(),
		"symbol_crosscheck_bounces":    s.pm.symbolBounces.Load(),
		"prebake_cache_warmed_pages":   s.pm.prebakeCount.Load(),
		"watchdog_restarts":            s.wd.restarts.Load(),
		"remote_2fa_enabled":           cfg.Security.Remote2FAEnabled,
		"vault":                        s.vault.Status(),
		"alerts_enabled":               cfg.Alerts.Enabled,
		"support_url":                  cfg.SupportURL,
		"last_turn_xray":               xray,
		"lifetime_stats":               s.stats.Get(),
		"checkpoints":                  s.pm.ListCheckpoints(),
		"oracle_quota": map[string]interface{}{
			"date":      quota.Date,
			"used":      quota.Used,
			"limit":     cfg.SimulacrumOracle.DailyLimit,
			"remaining": rem,
		},
	}
}

type UILayoutTab struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Order int    `json:"order"`
}

type UILayoutBlock struct {
	ID      string `json:"id"`
	File    string `json:"file"`
	Title   string `json:"title"`
	Zone    string `json:"zone"` // "top", "tab", "bottom"
	Tab     string `json:"tab,omitempty"`
	Order   int    `json:"order"`
	Enabled bool   `json:"enabled"`
}

type UILayout struct {
	ActivePreset string          `json:"active_preset"`
	Tabs         []UILayoutTab   `json:"tabs"`
	Blocks       []UILayoutBlock `json:"blocks"`
}

var safeUIBlockIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func safeUIBlockFile(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" || strings.Contains(n, "/") || strings.Contains(n, `\`) || strings.Contains(n, "..") {
		return false
	}
	return strings.HasSuffix(strings.ToLower(n), ".html")
}

func (s *ProxyServer) resolveActiveUIFS(w http.ResponseWriter, r *http.Request, cfg ProxyConfig) (fs.FS, string, bool) {
	wantHotplug := false
	if q := strings.TrimSpace(r.URL.Query().Get("ui_hotplug")); q == "1" {
		wantHotplug = true
		if w != nil {
			http.SetCookie(w, &http.Cookie{Name: "ui_hotplug", Value: "1", Path: "/", SameSite: http.SameSiteLaxMode})
		}
	} else if q == "0" {
		wantHotplug = false
		if w != nil {
			http.SetCookie(w, &http.Cookie{Name: "ui_hotplug", Value: "", Path: "/", MaxAge: -1, SameSite: http.SameSiteLaxMode})
		}
	} else if c, err := r.Cookie("ui_hotplug"); err == nil && c.Value == "1" {
		wantHotplug = true
	}

	if wantHotplug && strings.TrimSpace(cfg.WorkspacesDir) != "" {
		repo := strings.TrimSpace(r.URL.Query().Get("ui_repo"))
		if repo == "" {
			if c, err := r.Cookie("ui_repo"); err == nil {
				repo = strings.TrimSpace(c.Value)
			}
		}
		if repo == "" {
			activeCoder.mu.Lock()
			repo = strings.TrimSpace(activeCoder.lastRun.Repo)
			activeCoder.mu.Unlock()
		}
		if repo != "" {
			if workDir, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, repo); err == nil {
				idx := filepath.Join(workDir, "ui", "index.html")
				if info, statErr := os.Stat(idx); statErr == nil && !info.IsDir() {
					return os.DirFS(workDir), filepath.Join(workDir, "ui"), true
				}
			}
		}
		if entries, err := os.ReadDir(cfg.WorkspacesDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				workDir := filepath.Join(cfg.WorkspacesDir, e.Name())
				if info, statErr := os.Stat(filepath.Join(workDir, "ui", "index.html")); statErr == nil && !info.IsDir() {
					return os.DirFS(workDir), filepath.Join(workDir, "ui"), true
				}
			}
		}
	}
	return embeddedUIFS, "", false
}

func composeModularDashboard(fsys fs.FS) (string, error) {
	shellBytes, err := fs.ReadFile(fsys, "ui/index.html")
	if err != nil {
		return "", err
	}
	layoutBytes, err := fs.ReadFile(fsys, "ui/blocks/layout.json")
	if err != nil {
		return "", err
	}
	var layout UILayout
	if err := json.Unmarshal(layoutBytes, &layout); err != nil {
		return "", err
	}

	tabs := append([]UILayoutTab(nil), layout.Tabs...)
	sort.SliceStable(tabs, func(i, j int) bool { return tabs[i].Order < tabs[j].Order })

	blocks := append([]UILayoutBlock(nil), layout.Blocks...)
	sort.SliceStable(blocks, func(i, j int) bool { return blocks[i].Order < blocks[j].Order })

	readBlock := func(b UILayoutBlock) string {
		if !b.Enabled || !safeUIBlockFile(b.File) {
			return ""
		}
		data, rErr := fs.ReadFile(fsys, "ui/blocks/"+b.File)
		if rErr != nil {
			return ""
		}
		return string(data)
	}

	var topBuf, bottomBuf, tabBtnsBuf, tabPanelsBuf strings.Builder
	for _, b := range blocks {
		if b.Zone == "top" {
			if chunk := readBlock(b); chunk != "" {
				topBuf.WriteString(chunk)
				topBuf.WriteByte('\n')
			}
		} else if b.Zone == "bottom" {
			if chunk := readBlock(b); chunk != "" {
				bottomBuf.WriteString(chunk)
				bottomBuf.WriteByte('\n')
			}
		}
	}

	for i, t := range tabs {
		activeCls := ""
		if i == 0 {
			activeCls = " active"
		}
		escID := html.EscapeString(t.ID)
		escLabel := html.EscapeString(t.Label)
		fmt.Fprintf(&tabBtnsBuf, `<button class="tab-btn%s" data-tab="%s" onclick="switchTab('%s')">%s</button>`+"\n", activeCls, escID, escID, escLabel)
		fmt.Fprintf(&tabPanelsBuf, `<div id="%s" class="tab-panel%s">`+"\n", escID, activeCls)
		for _, b := range blocks {
			if b.Zone == "tab" && b.Tab == t.ID {
				if chunk := readBlock(b); chunk != "" {
					tabPanelsBuf.WriteString(chunk)
					tabPanelsBuf.WriteByte('\n')
				}
			}
		}
		tabPanelsBuf.WriteString("</div>\n")
	}

	out := string(shellBytes)
	out = strings.ReplaceAll(out, "{{TOP_BLOCKS}}", topBuf.String())
	out = strings.ReplaceAll(out, "{{TAB_PANELS}}", tabPanelsBuf.String())
	out = strings.ReplaceAll(out, "{{BOTTOM_BLOCKS}}", bottomBuf.String())
	out = strings.ReplaceAll(out, "{{TAB_BUTTONS}}", tabBtnsBuf.String())
	return out, nil
}

func (s *ProxyServer) handleUIAvatarAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cleanPath := path.Clean(r.URL.Path)
	if !strings.HasPrefix(cleanPath, "/ui/avatar/") || strings.Contains(r.URL.Path, "..") || strings.ContainsRune(r.URL.Path, '\\') {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(cleanPath, "/ui/avatar/")
	if rel == "" || rel == "." {
		http.NotFound(w, r)
		return
	}
	baseDir := filepath.Join("ui", "avatar"); if _, err := os.Stat(baseDir); err != nil { if exe, e2 := os.Executable(); e2 == nil { baseDir = filepath.Join(filepath.Dir(exe), "ui", "avatar") } }
	fullPath := filepath.Join(baseDir, filepath.FromSlash(rel))
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	absFull, err := filepath.Abs(fullPath)
	if err != nil || !strings.HasPrefix(absFull, absBase+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(absFull)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	switch strings.ToLower(path.Ext(rel)) {
	case ".js", ".mjs":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case ".vrm", ".glb":
		w.Header().Set("Content-Type", "model/gltf-binary")
	case ".gltf":
		w.Header().Set("Content-Type", "model/gltf+json; charset=utf-8")
	case ".json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	case ".wasm":
		w.Header().Set("Content-Type", "application/wasm")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-UI-Source", "disk-avatar")
	http.ServeFile(w, r, absFull)
}

func (s *ProxyServer) handleUIAsset(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	fsys, _, isHotplug := s.resolveActiveUIFS(nil, r, cfg)
	rel := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if !strings.HasPrefix(rel, "ui/") || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(fsys, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch strings.ToLower(path.Ext(rel)) {
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case ".js":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case ".json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if isHotplug {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-UI-Source", "workspace-hotplug")
	} else {
		w.Header().Set("X-UI-Source", "embedded")
	}
	_, _ = w.Write(data)
}

func (s *ProxyServer) handleUIBlocks(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	fsys, hotplugDir, isHotplug := s.resolveActiveUIFS(nil, r, cfg)
	source := "embedded"
	if isHotplug {
		source = "workspace-hotplug"
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-UI-Source", source)
	}

	if r.Method == http.MethodGet {
		layoutBytes, err := fs.ReadFile(fsys, "ui/blocks/layout.json")
		if err != nil {
			http.Error(w, "layout.json not found: "+err.Error(), http.StatusNotFound)
			return
		}
		var layout UILayout
		if err := json.Unmarshal(layoutBytes, &layout); err != nil {
			http.Error(w, "invalid layout.json: "+err.Error(), http.StatusInternalServerError)
			return
		}
		files := make(map[string]string)
		if entries, err := fs.ReadDir(fsys, "ui/blocks"); err == nil {
			for _, e := range entries {
				if e.IsDir() || !safeUIBlockFile(e.Name()) {
					continue
				}
				if b, rErr := fs.ReadFile(fsys, "ui/blocks/"+e.Name()); rErr == nil {
					files[e.Name()] = string(b)
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"source":      source,
			"hotplug_dir": hotplugDir,
			"layout":      layout,
			"files":       files,
		})
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Action     string    `json:"action"`
		Layout     *UILayout `json:"layout"`
		ID         string    `json:"id"`
		File       string    `json:"file"`
		Title      string    `json:"title"`
		Zone       string    `json:"zone"`
		Tab        string    `json:"tab"`
		Order      int       `json:"order"`
		Enabled    *bool     `json:"enabled"`
		HTML       string    `json:"html"`
		DeleteFile bool      `json:"delete_file"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}

	blocksDir := filepath.Join("ui", "blocks")
	if isHotplug && hotplugDir != "" {
		blocksDir = filepath.Join(hotplugDir, "blocks")
	}
	if err := os.MkdirAll(blocksDir, 0755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	layoutPath := filepath.Join(blocksDir, "layout.json")

	loadCurLayout := func() (UILayout, error) {
		var layout UILayout
		raw, err := os.ReadFile(layoutPath)
		if err != nil {
			raw, err = fs.ReadFile(fsys, "ui/blocks/layout.json")
			if err != nil {
				return layout, err
			}
		}
		if err := json.Unmarshal(raw, &layout); err != nil {
			return layout, err
		}
		return layout, nil
	}
	saveLayoutFile := func(layout UILayout) error {
		out, err := json.MarshalIndent(layout, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(layoutPath, append(out, '\n'), 0644)
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "save_layout":
		if req.Layout == nil {
			http.Error(w, "layout object required", http.StatusBadRequest)
			return
		}
		for _, b := range req.Layout.Blocks {
			if !safeUIBlockFile(b.File) {
				http.Error(w, "invalid block file name: "+b.File, http.StatusBadRequest)
				return
			}
		}
		if err := saveLayoutFile(*req.Layout); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":               true,
			"action":           "save_layout",
			"source":           source,
			"restart_required": !isHotplug,
			"layout":           req.Layout,
		})
		return

	case "bake_block":
		id := strings.TrimSpace(req.ID)
		if !safeUIBlockIDRe.MatchString(id) {
			http.Error(w, "invalid block id", http.StatusBadRequest)
			return
		}
		content := strings.TrimSpace(req.HTML)
		if content == "" {
			http.Error(w, "html required", http.StatusBadRequest)
			return
		}
		if len(htmlScriptOpenRe.FindAllStringIndex(content, -1)) != len(htmlScriptCloseRe.FindAllStringIndex(content, -1)) {
			http.Error(w, "unbalanced <script> tags in block html", http.StatusBadRequest)
			return
		}
		zone := strings.ToLower(strings.TrimSpace(req.Zone))
		if zone == "" {
			zone = "tab"
		}
		if zone != "top" && zone != "tab" && zone != "bottom" {
			http.Error(w, "zone must be top, tab, or bottom", http.StatusBadRequest)
			return
		}
		tab := strings.TrimSpace(req.Tab)
		if zone == "tab" && tab == "" {
			tab = "tab2"
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = id
		}
		fileName := id + ".html"
		if err := os.WriteFile(filepath.Join(blocksDir, fileName), []byte(content+"\n"), 0644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		layout, err := loadCurLayout()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		order := req.Order
		if order == 0 {
			order = 99
		}
		blk := UILayoutBlock{
			ID:      id,
			File:    fileName,
			Title:   title,
			Zone:    zone,
			Tab:     tab,
			Order:   order,
			Enabled: enabled,
		}
		updated := false
		for i := range layout.Blocks {
			if layout.Blocks[i].ID == id {
				layout.Blocks[i] = blk
				updated = true
				break
			}
		}
		if !updated {
			layout.Blocks = append(layout.Blocks, blk)
		}
		if err := saveLayoutFile(layout); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":               true,
			"action":           "bake_block",
			"source":           source,
			"restart_required": !isHotplug,
			"file":             fileName,
			"block":            blk,
			"layout":           layout,
		})
		return

	case "remove_block":
		id := strings.TrimSpace(req.ID)
		layout, err := loadCurLayout()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		removedFile := strings.TrimSpace(req.File)
		kept := make([]UILayoutBlock, 0, len(layout.Blocks))
		for _, b := range layout.Blocks {
			if (id != "" && b.ID == id) || (id == "" && removedFile != "" && b.File == removedFile) {
				if removedFile == "" {
					removedFile = b.File
				}
				continue
			}
			kept = append(kept, b)
		}
		layout.Blocks = kept
		if err := saveLayoutFile(layout); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if req.DeleteFile && safeUIBlockFile(removedFile) {
			_ = os.Remove(filepath.Join(blocksDir, removedFile))
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":               true,
			"action":           "remove_block",
			"source":           source,
			"restart_required": !isHotplug,
			"removed_id":       id,
			"removed_file":     removedFile,
			"layout":           layout,
		})
		return
	}

	http.Error(w, "unknown action: "+req.Action, http.StatusBadRequest)
}

func (s *ProxyServer) handleDashboard(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	fsys, _, isHotplug := s.resolveActiveUIFS(w, r, cfg)
	if isHotplug {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-UI-Source", "workspace-hotplug")
	} else {
		w.Header().Set("X-UI-Source", "embedded")
	}
	if composed, err := composeModularDashboard(fsys); err == nil && composed != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, composed)
		return
	}
	page := embeddedDashboardHTML
	if strings.TrimSpace(cfg.DashboardFile) != "" {
		if disk, err := os.ReadFile(cfg.DashboardFile); err == nil {
			page = string(disk)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, page)
}

func (s *ProxyServer) handleManifest(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"name":             "PagedProxy Turtle Cockpit",
		"short_name":       "TurtleProxy",
		"start_url":        "/",
		"display":          "standalone",
		"background_color": "#0d1117",
		"theme_color":      "#1f6feb",
	})
}

func (s *ProxyServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	beHealthy := false
	beURL, _, _, _, _ := s.resolveRoute(cfg, "")
	if !s.wd.IsSleeping() && beURL != "" {
		client := &http.Client{Timeout: 2 * time.Second}
		if resp, err := client.Get(beURL + "/health"); err == nil {
			resp.Body.Close()
			beHealthy = resp.StatusCode < 500
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":          "ok",
		"active_mode":     s.activeMode.Load(),
		"live_phase":      s.currentPhase.Load(),
		"backend_healthy": beHealthy,
		"gpu_busy":        s.gpuBusy.Load(),
		"gpu_sleeping":    s.wd.IsSleeping(),
	})
}

func (s *ProxyServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildStatusMap())
}

func (s *ProxyServer) handleWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	_, _, page0Toks := s.pm.ListPages()
	workspaces := s.pm.ListWorkspaces()
	wsID := "ws_default"
	wsHash := ""
	if len(workspaces) > 0 {
		latest := workspaces[len(workspaces)-1]
		wsID = latest.WorkspaceID
		wsHash = latest.Page0Hash
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"workspace_id": wsID,
		"page0_hash":   wsHash,
		"page0_tokens": page0Toks,
		"files":        s.pm.ListPrebakedFiles(),
	})
}

func (s *ProxyServer) handlePages(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	beURL, _, _, _, _ := s.resolveRoute(cfg, "")
	if r.Method == http.MethodPost {
		var body struct {
			Action string `json:"action"`
			ID     string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch body.Action {
		case "evict":
			ok := s.pm.EvictPage(body.ID, beURL)
			writeJSON(w, http.StatusOK, map[string]interface{}{"evicted": ok, "id": body.ID})
			return
		case "restore":
			_, tier, err := s.pm.RestorePageData(body.ID, beURL)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"restored": true, "id": body.ID, "tier": tier})
			return
		case "prebake":
			s.pm.PrebakeWorkspace(cfg)
			writeJSON(w, http.StatusOK, map[string]interface{}{"prebaked": true, "prebaked_files": s.pm.ListPrebakedFiles()})
			return
		}
	}
	pages, virtToks, page0Toks := s.pm.ListPages()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"virtual_tokens_used": virtToks,
		"max_virtual_tokens":  cfg.EffectiveMaxVirtualTokens(),
		"page0_tokens":        page0Toks,
		"pages":               pages,
	})
}

func (s *ProxyServer) handleCheckpoints(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	beURL, _, _, _, _ := s.resolveRoute(cfg, "")
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]interface{}{"checkpoints": s.pm.ListCheckpoints()})
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Action string `json:"action"`
			Name   string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(body.Name) == "" {
			body.Name = fmt.Sprintf("ckpt_%d", time.Now().Unix())
		}
		if body.Action == "rewind" {
			ck, ok := s.pm.RewindCheckpoint(body.Name, beURL)
			if !ok {
				http.Error(w, "checkpoint not found", http.StatusNotFound)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"rewound": true, "checkpoint": ck})
			return
		}
		ck := s.pm.SaveCheckpoint(body.Name, beURL)
		writeJSON(w, http.StatusOK, map[string]interface{}{"saved": true, "checkpoint": ck})
		return
	}
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func (s *ProxyServer) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cfg := s.cfgStore.Get()
		// Redact stored TOTP secret in GET responses.
		if cfg.Security.TOTPSecret != "" {
			cfg.Security.TOTPSecret = "[CONFIGURED]"
		}
		if cfg.TurtleNetGitHubToken != "" {
			cfg.TurtleNetGitHubToken = "[CONFIGURED]"
		}
		if cfg.TurtleNetToken != "" {
			cfg.TurtleNetToken = "[CONFIGURED]"
		}
		writeJSON(w, http.StatusOK, cfg)
		return
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		cur := s.cfgStore.Get()
		var updated ProxyConfig
		if err := json.NewDecoder(r.Body).Decode(&updated); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if updated.Security.TOTPSecret == "[CONFIGURED]" {
			updated.Security.TOTPSecret = cur.Security.TOTPSecret
		}
		if updated.TurtleNetGitHubToken == "[CONFIGURED]" {
			updated.TurtleNetGitHubToken = cur.TurtleNetGitHubToken
		}
		if updated.TurtleNetToken == "[CONFIGURED]" {
			updated.TurtleNetToken = cur.TurtleNetToken
		}
		if err := s.cfgStore.Save(updated); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		saved := s.cfgStore.Get()
		if saved.Security.TOTPSecret != "" {
			saved.Security.TOTPSecret = "[CONFIGURED]"
		}
		if saved.TurtleNetGitHubToken != "" {
			saved.TurtleNetGitHubToken = "[CONFIGURED]"
		}
		if saved.TurtleNetToken != "" {
			saved.TurtleNetToken = "[CONFIGURED]"
		}
		writeJSON(w, http.StatusOK, saved)
		return
	}
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func (s *ProxyServer) handleSleep(w http.ResponseWriter, r *http.Request) {
	s.wd.SleepGPU("manual_dashboard")
	s.setPhase("Sleeping", "", "", 0)
	writeJSON(w, http.StatusOK, map[string]interface{}{"gpu_sleeping": true})
}

func (s *ProxyServer) handleWake(w http.ResponseWriter, r *http.Request) {
	if err := s.wd.EnsureAwake(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setPhase("Idle", "", "", 0)
	writeJSON(w, http.StatusOK, map[string]interface{}{"gpu_sleeping": false})
}

func (s *ProxyServer) handleAbort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	s.activeCancelMu.Lock()
	count := len(s.activeCancels)
	for id, fn := range s.activeCancels {
		fn()
		delete(s.activeCancels, id)
	}
	s.activeCancelMu.Unlock()
	s.setPhase("Aborted", "", "", 0)
	writeJSON(w, http.StatusOK, map[string]interface{}{"aborted": count})
}

func (s *ProxyServer) handlePhaseEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)

	ch := make(chan PhaseEvent, 16)
	s.phaseMu.Lock()
	s.phaseSubs[ch] = struct{}{}
	s.phaseMu.Unlock()
	defer func() {
		s.phaseMu.Lock()
		delete(s.phaseSubs, ch)
		s.phaseMu.Unlock()
	}()

	initEv := PhaseEvent{
		Phase:     fmt.Sprint(s.currentPhase.Load()),
		Timestamp: time.Now().Format(time.RFC3339),
	}
	raw, _ := json.Marshal(initEv)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", string(raw))
	if flusher != nil {
		flusher.Flush()
	}

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
			if flusher != nil {
				flusher.Flush()
			}
		case <-keepAlive.C:
			_, _ = io.WriteString(w, ": ping\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *ProxyServer) handleUndo(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]interface{}{"snapshots": s.pm.ListUndoSnapshots()})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		SnapshotID string `json:"snapshot_id"`
		Confirm    bool   `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := s.pm.UndoFileEdit(req.SnapshotID, req.Confirm)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Ask Turtle: Two-Tier Natural-Language Config Tuner ---

func deterministicAskTurtle(query string, cur ProxyConfig) (bool, string, map[string]interface{}, ProxyConfig) {
	lq := strings.ToLower(strings.TrimSpace(query))
	next := cur
	diff := make(map[string]interface{})

	if strings.Contains(lq, "prune") || strings.Contains(lq, "pruning") || strings.Contains(lq, "always keep") || strings.Contains(lq, "keep tool") {
		words := strings.FieldsFunc(lq, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-'
		})
		stop := map[string]bool{"stop": true, "pruning": true, "prune": true, "keep": true, "always": true, "tool": true, "tools": true, "the": true, "my": true}
		targetTool := ""
		for i := len(words) - 1; i >= 0; i-- {
			if !stop[words[i]] && len(words[i]) >= 2 {
				targetTool = words[i]
				break
			}
		}
		if targetTool != "" {
			next.V3Part2.SemanticSchemaDiet.AlwaysKeepTools = append(append([]string(nil), cur.V3Part2.SemanticSchemaDiet.AlwaysKeepTools...), targetTool)
			diff["v3_part2.semantic_schema_diet.always_keep_tools"] = next.V3Part2.SemanticSchemaDiet.AlwaysKeepTools
			return true, fmt.Sprintf("Added '%s' to always_keep_tools so Semantic Schema Diet never prunes it.", targetTool), diff, next
		}
	}

	if strings.Contains(lq, "forget") || strings.Contains(lq, "earlier files") || strings.Contains(lq, "recall") || strings.Contains(lq, "remember") {
		next.V3Part2.BM25CrossPageRecall.Enabled = true
		next.V3Part2.BM25CrossPageRecall.MaxInjectedTokens = 600
		next.V3Part2.BM25CrossPageRecall.MinScore = 1.5
		diff["v3_part2.bm25_cross_page_recall.max_injected_tokens"] = 600
		diff["v3_part2.bm25_cross_page_recall.min_score"] = 1.5
		return true, "Boosted BM25 cross-page recall budget to 600 tokens and lowered min_score threshold to 1.5.", diff, next
	}

	if strings.Contains(lq, "thinking too long") || strings.Contains(lq, "think less") || strings.Contains(lq, "faster") || strings.Contains(lq, "cap thinking") {
		next.V3Part2.ThinkingPolicy.HighFillThinkingCap = 128
		next.V3Part2.ThinkingPolicy.NormalThinkingBudget = 1024
		diff["v3_part2.thinking_policy.high_fill_thinking_cap"] = 128
		diff["v3_part2.thinking_policy.normal_thinking_budget"] = 1024
		return true, "Reduced thinking budgets (normal: 1024, high-fill cap: 128) for faster turns.", diff, next
	}

	if strings.Contains(lq, "cutting off") || strings.Contains(lq, "truncat") || strings.Contains(lq, "longer output") || strings.Contains(lq, "mid-brace") {
		next.MaxFullWriteLines = 300
		next.MaxTokens = -1
		diff["max_full_write_lines"] = 300
		diff["max_tokens"] = -1
		return true, "Raised max_full_write_lines to 300 and set max_tokens=-1 for full-runway file outputs.", diff, next
	}

	if strings.Contains(lq, "32k") || strings.Contains(lq, "65k") || strings.Contains(lq, "bigger context") {
		att := 32768
		if strings.Contains(lq, "65k") || strings.Contains(lq, "64k") {
			att = 65536
		}
		next.AttentionWindowTokens = att
		next.MaxVirtualTokens = ProportionalVirtualPool(att, next.VirtualPoolMultiplier)
		diff["attention_window_tokens"] = next.AttentionWindowTokens
		diff["max_virtual_tokens"] = next.MaxVirtualTokens
		return true, fmt.Sprintf("Scaled attention_window_tokens to %d and virtual pool to %d.", next.AttentionWindowTokens, next.MaxVirtualTokens), diff, next
	}

	if strings.Contains(lq, "sleep") && (strings.Contains(lq, "vram") || strings.Contains(lq, "idle") || strings.Contains(lq, "minute")) {
		next.V3Part2.IdleVRAMSleepMinutes = 5
		diff["v3_part2.idle_vram_sleep_minutes"] = 5
		return true, "Set idle_vram_sleep_minutes to 5 minutes.", diff, next
	}

	return false, "", nil, cur
}

func (s *ProxyServer) handleAskTurtle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Query string `json:"query"`
		Apply bool   `json:"apply"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cur := s.cfgStore.Get()
	matched, summary, diff, preview := deterministicAskTurtle(req.Query, cur)
	tier := "tier1_deterministic"

	if !matched && !s.wd.IsSleeping() {
		beURL, _, _, _, _ := s.resolveRoute(cur, cur.ActiveProfile)
		if beURL != "" {
			tier = "tier2_local_model"
			prompt := fmt.Sprintf("Return ONLY a JSON object with keys {\"summary\": string, \"max_tokens\": int, \"high_fill_thinking_cap\": int}. User request: %s", req.Query)
			payload, _ := json.Marshal(map[string]interface{}{
				"model":                cur.ActiveProfile,
				"messages":             []map[string]string{{"role": "user", "content": prompt}},
				"temperature":          0.0,
				"max_tokens":           200,
				"chat_template_kwargs": map[string]interface{}{"thinking_budget": 0},
			})
			client := &http.Client{Timeout: 8 * time.Second}
			if resp, err := client.Post(beURL+"/v1/chat/completions", "application/json", bytes.NewReader(payload)); err == nil {
				var cr ChatResponse
				if json.NewDecoder(resp.Body).Decode(&cr) == nil && len(cr.Choices) > 0 {
					repaired := RepairJSONString(cr.Choices[0].Message.Content)
					var llmDiff map[string]interface{}
					if json.Unmarshal([]byte(repaired), &llmDiff) == nil {
						if sm, _ := llmDiff["summary"].(string); sm != "" {
							summary = sm
						} else {
							summary = "Suggested tuning via local model."
						}
						diff = llmDiff
						if capV, ok := llmDiff["high_fill_thinking_cap"].(float64); ok && capV > 0 {
							preview.V3Part2.ThinkingPolicy.HighFillThinkingCap = int(capV)
						}
						matched = true
					}
				}
				resp.Body.Close()
			}
		}
	}

	if !matched {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"matched": false,
			"tier":    tier,
			"summary": "No automatic rule matched that phrasing. Try e.g. 'stop pruning docker', 'forgetting earlier files', 'thinking too long', or 'cutting off code'.",
			"diff":    map[string]interface{}{},
		})
		return
	}

	applied := false
	if req.Apply {
		if err := s.cfgStore.Save(preview); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		applied = true
	}
	if preview.Security.TOTPSecret != "" {
		preview.Security.TOTPSecret = "[CONFIGURED]"
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"matched":        true,
		"applied":        applied,
		"tier":           tier,
		"summary":        summary,
		"diff":           diff,
		"preview_config": preview,
	})
}

func (s *ProxyServer) handleAutoConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	port := strings.TrimPrefix(cfg.Listen, ":")
	if port == "" {
		port = "8080"
	}
	proxyV1 := fmt.Sprintf("http://127.0.0.1:%s/v1", port)
	home, _ := os.UserHomeDir()
	appData := os.Getenv("APPDATA")
	if appData == "" {
		appData = filepath.Join(home, "AppData", "Roaming")
	}
	openCodeGlobal := filepath.Join(home, ".config", "opencode", "opencode.json")
	candidates := []string{
		openCodeGlobal,
		filepath.Join(appData, "Code", "User", "globalStorage", "saoudrizwan.claude-dev", "settings", "cline_mcp_settings.json"),
		filepath.Join(appData, "Code", "User", "globalStorage", "rooveterinaryinc.roo-cline", "settings", "cline_mcp_settings.json"),
		filepath.Join(home, ".config", "Code", "User", "globalStorage", "saoudrizwan.claude-dev", "settings", "cline_mcp_settings.json"),
		filepath.Join(home, ".config", "Code", "User", "globalStorage", "rooveterinaryinc.roo-cline", "settings", "cline_mcp_settings.json"),
	}

	var found []string
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		if _, err := exec.LookPath("opencode"); err == nil {
			found = append(found, openCodeGlobal)
		}
	}

	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"proxy_endpoint": proxyV1,
			"candidates":     candidates,
			"discovered":     found,
		})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Targets []string `json:"targets"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	targets := found
	if len(req.Targets) > 0 {
		targets = req.Targets
	}

	var updated []string
	backups := 0
	for _, p := range targets {
		_ = os.MkdirAll(filepath.Dir(p), 0755)
		var doc map[string]interface{}
		if raw, err := os.ReadFile(p); err == nil {
			_ = os.WriteFile(p+".bak", raw, 0644)
			backups++
			_ = json.Unmarshal(raw, &doc)
		}
		if doc == nil {
			doc = make(map[string]interface{})
		}
		delete(doc, "baseURL")
		delete(doc, "openaiBaseUrl")
		if strings.HasSuffix(strings.ToLower(p), "opencode.json") {
			if _, ok := doc["$schema"]; !ok {
				doc["$schema"] = "https://opencode.ai"
			}
			prov, _ := doc["provider"].(map[string]interface{})
			if prov == nil {
				prov = make(map[string]interface{})
			}
			prov["local-turtle"] = map[string]interface{}{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "Turtle Paged Proxy",
				"options": map[string]interface{}{
					"baseURL": proxyV1,
					"apiKey":  "local-turtle",
				},
				"models": map[string]interface{}{
					"bonsai": map[string]interface{}{
						"name": "Bonsai-2.5 27B (Paged 262k)",
					},
				},
			}
			doc["provider"] = prov
			doc["model"] = "local-turtle/bonsai"
		} else {
			doc["openaiBaseUrl"] = proxyV1
		}
		out, _ := json.MarshalIndent(doc, "", "  ")
		if os.WriteFile(p, out, 0644) == nil {
			updated = append(updated, p)
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"proxy_endpoint": proxyV1,
		"updated":        updated,
		"backups":        backups,
	})
}

func (s *ProxyServer) handleInspectTemplate(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	be := strings.TrimSpace(r.URL.Query().Get("backend"))
	if be == "" {
		be, _, _, _, _ = s.resolveRoute(cfg, "")
	}
	ggufPath := strings.TrimSpace(r.URL.Query().Get("gguf_path"))
	report := FetchAndAuditBackendTemplate(r.Context(), be, ggufPath)
	writeJSON(w, http.StatusOK, report)
}

func (s *ProxyServer) handleDebugBundle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="paged_proxy_debug_bundle.zip"`)
	_ = s.wd.WriteDebugBundleZip(w, s.buildStatusMap())
}

func (s *ProxyServer) handleNudge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	s.nudgeFlag.Store(true)
	writeJSON(w, http.StatusOK, map[string]interface{}{"nudge_armed": true})
}

func (s *ProxyServer) handleRootOrProxy(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" && r.Method == http.MethodGet {
		s.handleDashboard(w, r)
		return
	}
	if (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/chat/completions") && r.Method == http.MethodPost {
		s.handleChatCompletions(w, r)
		return
	}
	cfg := s.cfgStore.Get()
	beURL, _, apiKey, _, _ := s.resolveRoute(cfg, "")
	if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
		go func() {
			pages, _, _ := s.pm.ListPages()
			for i := len(pages) - 1; i >= 0; i-- {
				if pages[i].Tier == "cold_disk" {
					_, _, _ = s.pm.RestorePageData(pages[i].ID, beURL)
					break
				}
			}
		}()
	}
	target, err := url.Parse(beURL)
	if err != nil {
		http.Error(w, "invalid backend URL", http.StatusInternalServerError)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	if apiKey != "" {
		origDirector := proxy.Director
		proxy.Director = func(req *http.Request) {
			origDirector(req)
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	proxy.ServeHTTP(w, r)
}

func isMetadataShortCircuit(parsed ChatRequest) (string, bool) {
	if len(parsed.Tools) > 0 || len(parsed.Messages) == 0 {
		return "", false
	}
	last := strings.ToLower(extractText(parsed.Messages[len(parsed.Messages)-1].Content))
	if len(last) > 600 {
		return "", false
	}
	if strings.Contains(last, "3-5 word title") || strings.Contains(last, "concise title") || strings.Contains(last, "generate a title") {
		return "Coding Session", true
	}
	if strings.Contains(last, "follow-up questions") && strings.Contains(last, "json") {
		return `{"follow_ups":[]}`, true
	}
	return "", false
}

func injectVirtualPagedScanTool(generic map[string]interface{}) {
	virtualTool := map[string]interface{}{
		"type": "function",
		"function": map[string]interface{}{
			"name":        "paged_scan_file",
			"description": "Scan a large file page-by-page using verbatim map-reduce extraction without overflowing the active attention window.",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"file_path": map[string]interface{}{"type": "string"},
					"query":     map[string]interface{}{"type": "string"},
				},
				"required": []string{"file_path", "query"},
			},
		},
	}
	existing, _ := generic["tools"].([]interface{})
	for _, item := range existing {
		if m, ok := item.(map[string]interface{}); ok {
			if fn, ok := m["function"].(map[string]interface{}); ok && fn["name"] == "paged_scan_file" {
				return
			}
		}
	}
	generic["tools"] = append(existing, virtualTool)
}

func stripVirtualToolFromGeneric(generic map[string]interface{}, name string) {
	rawTools, ok := generic["tools"].([]interface{})
	if !ok {
		return
	}
	kept := make([]interface{}, 0, len(rawTools))
	for _, item := range rawTools {
		if m, ok := item.(map[string]interface{}); ok {
			if fn, ok := m["function"].(map[string]interface{}); ok && fn["name"] == name {
				continue
			}
		}
		kept = append(kept, item)
	}
	generic["tools"] = kept
}

func startSSEStream(w http.ResponseWriter) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	return flusher
}

func writeSSEKeepalive(w http.ResponseWriter, flusher http.Flusher) {
	_, _ = io.WriteString(w, ": keepalive\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func writeSSEAbort(w http.ResponseWriter, flusher http.Flusher, model, msg string) {
	emitSSEDelta(w, flusher, model, msg)
	emitSSEFinish(w, flusher, model)
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func runWithSSEKeepalive(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, sseStarted bool, fn func() error) error {
	if !sseStarted {
		return fn()
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- fn()
	}()
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-errCh:
			return err
		case <-ticker.C:
			writeSSEKeepalive(w, flusher)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func doRequestWithSSEKeepalive(ctx context.Context, client *http.Client, req *http.Request, w http.ResponseWriter, flusher http.Flusher, sseStarted bool) (*http.Response, error) {
	if !sseStarted {
		return client.Do(req)
	}
	type respResult struct {
		resp *http.Response
		err  error
	}
	ch := make(chan respResult, 1)
	go func() {
		r, e := client.Do(req)
		ch <- respResult{resp: r, err: e}
	}()
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case res := <-ch:
			return res.resp, res.err
		case <-ticker.C:
			writeSSEKeepalive(w, flusher)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *ProxyServer) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.Body.Close()

	var generic map[string]interface{}
	var parsed ChatRequest
	if json.Unmarshal(bodyBytes, &generic) != nil || json.Unmarshal(bodyBytes, &parsed) != nil || len(parsed.Messages) == 0 {
		beURL, _, apiKey, _, _ := s.resolveRoute(cfg, "")
		s.forwardRaw(w, r, beURL, apiKey, bodyBytes)
		return
	}

	beURL, fallbackURL, apiKey, _, prof := s.resolveRoute(cfg, parsed.Model)

	if isVoiceChatRequest(r, generic, parsed) {
		lastUserText := ""
		for i := len(parsed.Messages) - 1; i >= 0; i-- {
			if strings.EqualFold(parsed.Messages[i].Role, "user") {
				lastUserText = strings.TrimSpace(extractText(parsed.Messages[i].Content))
				break
			}
		}
		if ans, matched := s.handleTier0VoiceFastPath(lastUserText); matched {
			w.Header().Set("X-Voice-Tier", "tier0-fastpath")
			w.Header().Set("X-GPU-Tokens", "0")
			if parsed.Stream {
				s.writeShortCircuitResponse(w, parsed, ans)
			} else {
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"id": "paged-proxy-tier0", "object": "chat.completion", "model": parsed.Model,
					"choices": []map[string]interface{}{{"index": 0, "finish_reason": "stop", "message": map[string]interface{}{"role": "assistant", "content": ans}}},
					"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
				})
			}
			return
		}
		if isCoderRunActive() {
			if reply, ok := enqueueAndWaitVoiceSteer(r.Context(), lastUserText); ok {
				w.Header().Set("X-Voice-Tier", "tier1-preemptive")
				s.writeShortCircuitResponse(w, parsed, reply)
				return
			}
		}
		ring0 := s.buildRing0RootPrefix(activeCoderRepo(), lastUserText)
		if msgs, ok := generic["messages"].([]interface{}); ok && len(msgs) > 0 {
			if m0, ok := msgs[0].(map[string]interface{}); ok && strings.EqualFold(fmt.Sprint(m0["role"]), "system") {
				origSys := extractText(m0["content"])
				if !strings.HasPrefix(origSys, ring0) {
					combined := ring0 + "\n\n" + origSys
					m0["content"] = combined
					parsed.Messages[0].Content = combined
				}
			} else {
				msgs = append([]interface{}{map[string]interface{}{"role": "system", "content": ring0}}, msgs...)
				generic["messages"] = msgs
				parsed.Messages = append([]ChatMessage{{Role: "system", Content: ring0}}, parsed.Messages...)
			}
		}
		kwargs, _ := generic["chat_template_kwargs"].(map[string]interface{})
		if kwargs == nil { kwargs = make(map[string]interface{}) }
		kwargs["thinking_budget"] = 0
		generic["chat_template_kwargs"] = kwargs
		bodyBytes = coalesceLeadingSystemMessages(generic)
		w.Header().Set("X-Voice-Tier", "tier2-direct")
	}

	if cfg.V3Part2.PassthroughMode || prof.FastPath {
		if bytes.Contains(bodyBytes, []byte("image_url")) {
			sanitizeOutboundGeneric(generic)
			if b, mErr := json.Marshal(generic); mErr == nil {
				bodyBytes = b
			}
		}
		s.setPhase("FastPath", parsed.Model, beURL, 0)
		q := s.queueForBackend(beURL)
		if !q.Acquire(r.Context()) {
			http.Error(w, "request cancelled while queued", http.StatusRequestTimeout)
			return
		}
		defer q.Release()
		s.forwardRawWithFallback(w, r, beURL, fallbackURL, apiKey, bodyBytes)
		s.setPhase("Idle", parsed.Model, beURL, 0)
		return
	}

	if reply, ok := isMetadataShortCircuit(parsed); ok {
		s.writeShortCircuitResponse(w, parsed, reply)
		return
	}

	var flusher http.Flusher
	sseStarted := false
	if parsed.Stream {
		flusher = startSSEStream(w)
		sseStarted = true
	}

	if err := runWithSSEKeepalive(r.Context(), w, flusher, sseStarted, func() error {
		return s.wd.EnsureAwake(r.Context())
	}); err != nil {
		if sseStarted {
			writeSSEAbort(w, flusher, parsed.Model, "\n[paged-proxy wake failed: "+err.Error()+"]")
			return
		}
		http.Error(w, "wake failed: "+err.Error(), http.StatusServiceUnavailable)
		return
	}

	q := s.queueForBackend(beURL)
	if err := runWithSSEKeepalive(r.Context(), w, flusher, sseStarted, func() error {
		if !q.Acquire(r.Context()) {
			return fmt.Errorf("request cancelled while queued")
		}
		return nil
	}); err != nil {
		if sseStarted {
			writeSSEAbort(w, flusher, parsed.Model, "\n[paged-proxy queue error: "+err.Error()+"]")
			return
		}
		http.Error(w, err.Error(), http.StatusRequestTimeout)
		return
	}

	genCtx, genCancel := context.WithCancel(r.Context())
	genID := s.registerActiveCancel(genCancel)

	s.gpuBusy.Store(true)
	turnStart := time.Now()
	defer func() {
		s.unregisterActiveCancel(genID)
		genCancel()
		s.gpuBusy.Store(false)
		s.activeMode.Store("idle")
		s.setPhase("Idle", parsed.Model, beURL, 0)
		s.lastGPUActivity.Store(time.Now().UnixNano())
		s.wd.TouchActivity()
		q.Release()
	}()

	forceMode := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Proxy-Mode")))
	isAgent := forceMode == "agent" || (forceMode != "map_reduce" && cfg.AgentMode.Enabled && len(parsed.Tools) > 0)
	wsSessionID := strings.TrimSpace(r.Header.Get("X-Session-ID"))

	if isAgent {
		s.activeMode.Store("agent")
		s.reqAgent.Add(1)
		s.handleAgentChat(w, flusher, sseStarted, r.WithContext(genCtx), cfg, beURL, fallbackURL, apiKey, prof, wsSessionID, generic, parsed, turnStart)
		return
	}

	s.activeMode.Store("map_reduce")
	s.reqMapReduce.Add(1)
	s.handleMapReduceChat(w, flusher, sseStarted, r.WithContext(genCtx), cfg, beURL, fallbackURL, apiKey, generic, parsed, turnStart)
}

func (s *ProxyServer) handleMapReduceChat(w http.ResponseWriter, flusher http.Flusher, sseStarted bool, r *http.Request, cfg ProxyConfig, beURL, fallbackURL, apiKey string, generic map[string]interface{}, parsed ChatRequest, turnStart time.Time) {
	s.setPhase("Prefilling", parsed.Model, beURL, 0)
	pinnedSys := extractPinnedSystem(parsed.Messages, cfg.MaxPinnedChars)
	effPageChars := effectivePageBudget(cfg.PageChars, len(pinnedSys))
	if msgs, ok := generic["messages"].([]interface{}); ok {
		attachedDocs, lastIdx := collectUserDocsAndScrub(msgs, parsed.Messages, effPageChars)
		lastText := extractText(parsed.Messages[lastIdx].Content)
		hasCurrentDoc := len(lastText) > effPageChars
		question := strings.TrimSpace(lastText)
		if hasCurrentDoc {
			docText, parsedQ := separateDocAndQuestion(lastText, effPageChars)
			attachedDocs = append(attachedDocs, docText)
			question = parsedQ
		}
		if len(attachedDocs) > 0 && question != "" {
			var allPages []string
			for _, doc := range attachedDocs {
				allPages = append(allPages, splitPages(doc, effPageChars, cfg.OverlapChars)...)
			}
			targetIndices := selectRelevantPages(allPages, question, cfg.MaxHitPages)
			cfgForSweep := cfg
			cfgForSweep.Backend = beURL
			var hits []string
			_ = runWithSSEKeepalive(r.Context(), w, flusher, sseStarted, func() error {
				hits, _ = sweepPagesConcurrent(cfgForSweep, s.pm, parsed.Model, pinnedSys, allPages, targetIndices, question)
				return nil
			})
			if len(hits) > 0 {
				merged := cfg.MergePromptPrefix + "\n\n" + strings.Join(hits, "\n\n") + "\n\nUser Question: " + question
				if lastMsg, ok := msgs[lastIdx].(map[string]interface{}); ok {
					replaceTextPreservingImages(lastMsg, merged)
				}
			} else if hasCurrentDoc {
				if lastMsg, ok := msgs[lastIdx].(map[string]interface{}); ok {
					replaceTextPreservingImages(lastMsg, "No exact matches were found across the document pages for: "+question)
				}
			}
		}
	}
	if _, hasMax := generic["max_tokens"]; !hasMax && cfg.MaxTokens > 0 {
		generic["max_tokens"] = cfg.MaxTokens
	}
	sanitizeOutboundGeneric(generic)
	out, _ := json.Marshal(generic)
	s.setPhase("Writing", parsed.Model, beURL, 0)
	s.stats.Record(uint64(len(out)/3), 0.25, 64, time.Since(turnStart).Seconds(), 0, false, false, false)
	if sseStarted {
		s.forwardSSEStreamWithKeepalive(w, flusher, r.Context(), cfg, beURL, fallbackURL, apiKey, parsed.Model, out)
		return
	}
	s.forwardRawWithFallback(w, r, beURL, fallbackURL, apiKey, out)
}

func (s *ProxyServer) forwardSSEStreamWithKeepalive(w http.ResponseWriter, flusher http.Flusher, ctx context.Context, cfg ProxyConfig, primary, fallback, apiKey, model string, body []byte) {
	hdrTimeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if hdrTimeout <= 0 {
		hdrTimeout = 300 * time.Second
	}
	client := &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: hdrTimeout}}

	doPost := func(base string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		return doRequestWithSSEKeepalive(ctx, client, req, w, flusher, true)
	}

	resp, err := doPost(primary)
	if (err != nil || resp.StatusCode >= 500) && fallback != "" {
		if resp != nil {
			resp.Body.Close()
		}
		resp, err = doPost(fallback)
	}
	if err != nil {
		if ctx.Err() == nil {
			writeSSEAbort(w, flusher, model, fmt.Sprintf("\n[paged-proxy stream error: %v]", err))
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		writeSSEAbort(w, flusher, model, fmt.Sprintf("\n[paged-proxy backend HTTP %d: %s]", resp.StatusCode, strings.TrimSpace(string(errBody))))
		return
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, rErr := reader.ReadString('\n')
		if len(line) > 0 {
			_, _ = io.WriteString(w, line)
			if flusher != nil && strings.TrimSpace(line) == "" {
				flusher.Flush()
			}
		}
		if rErr != nil {
			break
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *ProxyServer) handleAgentChat(w http.ResponseWriter, flusher http.Flusher, sseStarted bool, r *http.Request, cfg ProxyConfig, beURL, fallbackURL, apiKey string, prof ModelProfile, wsSessionID string, generic map[string]interface{}, parsed ChatRequest, turnStart time.Time) {
	s.setPhase("Prefilling", parsed.Model, beURL, 0)
	if cfg.AgentMode.ExposePagedScanTool {
		injectVirtualPagedScanTool(generic)
	}
	prunedSchemaToks := ApplySemanticSchemaDiet(generic, cfg)

	s.oracleMu.Lock()
	_, rem := s.loadOracleQuota(cfg)
	s.oracleMu.Unlock()
	lessons := loadLessonsText(cfg)
	pinnedSys := extractPinnedSystem(parsed.Messages, cfg.MaxPinnedChars)
	wsID := DeriveWorkspaceID(wsSessionID, pinnedSys)

	sinkChars, winChars, hasRecentErr, _ := s.pm.CompactAgentMessagesForWorkspace(wsID, generic, cfg, rem, cfg.SimulacrumOracle.DailyLimit, lessons)

	lastUserPrompt := ""
	for i := len(parsed.Messages) - 1; i >= 0; i-- {
		if strings.EqualFold(parsed.Messages[i].Role, "user") {
			lastUserPrompt = extractText(parsed.Messages[i].Content)
			break
		}
	}
	recalledToks := 0
	if match, ok := s.pm.ScoreBM25Recall(lastUserPrompt, cfg); ok {
		recalledToks = match.Tokens
		if msgs, ok := generic["messages"].([]interface{}); ok {
			for i := len(msgs) - 1; i >= 0; i-- {
				if m, ok := msgs[i].(map[string]interface{}); ok {
					if role, _ := m["role"].(string); strings.EqualFold(role, "user") {
						replaceTextPreservingImages(m, "[Recalled Context]\n"+match.Snippet+"\n\n"+extractText(m["content"]))
						break
					}
				}
			}
		}
	}

	attMax := cfg.EffectiveAttentionWindowTokens()
	cpt := prof.CharsPerToken
	if cpt <= 0 {
		cpt = 3.2
	}
	sinkToks := int(math.Ceil(float64(sinkChars) / cpt))
	winToks := int(math.Ceil(float64(winChars) / cpt))
	promptToks := sinkToks + winToks + recalledToks
	fillRatio := float64(promptToks) / float64(attMax)

	thinkBudget, rotated, policyRule := ApplyThinkingAndRotationPolicy(generic, fillRatio, isComplexPrompt(lastUserPrompt), hasRecentErr, cfg, s.pm)
	ApplyDynamicOutputRunway(generic, promptToks, attMax)

	s.xrayMu.Lock()
	s.lastXRay = TurnXRay{
		PinnedPrefixTokens:    sinkToks,
		RecalledContextTokens: recalledToks,
		ActiveChatTokens:      winToks,
		PrunedSchemaTokens:    prunedSchemaToks,
		ThinkingCapApplied:    thinkBudget,
		FillRatio:             fillRatio,
		RotatedPage:           rotated,
		PolicyRule:            policyRule,
	}
	s.xrayMu.Unlock()

	if prof.ThinkingParamKey == "" || strings.HasPrefix(prof.ThinkingParamKey, "chat_template_kwargs") {
		kwargs, _ := generic["chat_template_kwargs"].(map[string]interface{})
		if kwargs == nil {
			kwargs = make(map[string]interface{})
		}
		if _, exists := kwargs["thinking_budget"]; !exists {
			kwargs["thinking_budget"] = thinkBudget
		}
		generic["chat_template_kwargs"] = kwargs
	}
	if _, hasMax := generic["max_tokens"]; !hasMax && cfg.MaxTokens > 0 {
		generic["max_tokens"] = cfg.MaxTokens
	}

	if parsed.Stream {
		broke := s.streamAgentWithNudge(w, flusher, sseStarted, r.Context(), cfg, beURL, apiKey, generic, parsed.Model, pinnedSys)
		s.stats.Record(uint64(promptToks), 0.24, 64, time.Since(turnStart).Seconds(), uint64(prunedSchemaToks), recalledToks > 0, rotated, broke)
		if len(parsed.Messages) >= 6 && !broke {
			go s.alerts.Dispatch("on_task_complete", "Agent Run Complete", fmt.Sprintf("Model %s finished multi-turn task in %.1fs", parsed.Model, time.Since(turnStart).Seconds()))
		}
		return
	}

	_, hasJSONFmt := generic["response_format"]
	client := &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second}
	for round := 0; round < 3; round++ {
		sanitizeOutboundGeneric(generic)
		payload, _ := json.Marshal(generic)
		req, reqErr := http.NewRequestWithContext(r.Context(), http.MethodPost, beURL+"/v1/chat/completions", bytes.NewReader(payload))
		if reqErr != nil {
			http.Error(w, reqErr.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if (err != nil || resp.StatusCode >= 500) && fallbackURL != "" {
			if resp != nil {
				resp.Body.Close()
			}
			req2, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, fallbackURL+"/v1/chat/completions", bytes.NewReader(payload))
			if req2 != nil {
				req2.Header.Set("Content-Type", "application/json")
				if apiKey != "" {
					req2.Header.Set("Authorization", "Bearer "+apiKey)
				}
				resp, err = client.Do(req2)
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		rawResp, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			rawResp = ApplyOutgoingToolBridgeAndRepair(rawResp, cfg.ToolFormatBridge, hasJSONFmt)
		}

		var cr ChatResponse
		if resp.StatusCode == http.StatusOK && json.Unmarshal(rawResp, &cr) == nil && len(cr.Choices) > 0 && len(cr.Choices[0].Message.ToolCalls) > 0 {
			tcMap, _ := cr.Choices[0].Message.ToolCalls[0].(map[string]interface{})
			fn, _ := tcMap["function"].(map[string]interface{})
			tName, _ := fn["name"].(string)
			tArgs, _ := fn["arguments"].(string)

			allScan := true
			for _, rawTC := range cr.Choices[0].Message.ToolCalls {
				m, _ := rawTC.(map[string]interface{})
				fnM, _ := m["function"].(map[string]interface{})
				if n, _ := fnM["name"].(string); n != "paged_scan_file" {
					allScan = false
					break
				}
			}
			if tName == "paged_scan_file" && allScan {
				cfgScan := cfg
				cfgScan.Backend = beURL
				msgs, _ := generic["messages"].([]interface{})
				msgs = append(msgs, map[string]interface{}{"role": "assistant", "content": cr.Choices[0].Message.Content, "tool_calls": cr.Choices[0].Message.ToolCalls})
				for _, rawTC := range cr.Choices[0].Message.ToolCalls {
					m, _ := rawTC.(map[string]interface{})
					fnM, _ := m["function"].(map[string]interface{})
					argS, _ := fnM["arguments"].(string)
					idS, _ := m["id"].(string)
					scanOut := s.pm.RunPagedScanTool(cfgScan, parsed.Model, pinnedSys, argS)
					msgs = append(msgs, map[string]interface{}{"role": "tool", "tool_call_id": idS, "name": "paged_scan_file", "content": scanOut})
				}
				generic["messages"] = msgs
				continue
			}
			if cfg.V3Part2.LoopBreaker.Enabled {
				if tripped, msg := s.loopBreaker.RecordAndCheckToolCall(tName, tArgs, cfg.V3Part2.LoopBreaker.MaxIdenticalToolCalls); tripped {
					go s.alerts.Dispatch("on_blocked_or_loop", "Tool Loop Breaker Tripped", msg)
					s.stats.Record(uint64(sinkToks+winToks), 0.24, 16, time.Since(turnStart).Seconds(), uint64(prunedSchemaToks), recalledToks > 0, rotated, true)
					s.writeShortCircuitResponse(w, parsed, msg)
					return
				}
			}
			if blocked, reason := s.pm.CheckFullWriteGuard(tName, tArgs, cfg.MaxFullWriteLines); blocked {
				s.writeShortCircuitResponse(w, parsed, reason)
				return
			}
			if bounce, hint := s.pm.CheckSymbolCrossCheck(tName, tArgs); bounce {
				s.writeShortCircuitResponse(w, parsed, hint)
				return
			}
		}

		s.setPhase("Writing", parsed.Model, beURL, 0)
		s.stats.Record(uint64(promptToks), 0.24, 64, time.Since(turnStart).Seconds(), uint64(prunedSchemaToks), recalledToks > 0, rotated, false)
		for k, vv := range resp.Header {
			if strings.EqualFold(k, "Content-Length") {
				continue
			}
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rawResp)
		return
	}
}

func sanitizeOutboundGeneric(generic map[string]interface{}) {
	if rawMsgs, ok := generic["messages"].([]interface{}); ok && len(rawMsgs) > 0 {
		rawMsgs = normalizeSingleLeadingSystem(rawMsgs)
		ProcessOutboundImages(rawMsgs, 1024)
		generic["messages"] = rawMsgs
	}
}

func (s *ProxyServer) streamAgentWithNudge(w http.ResponseWriter, flusher http.Flusher, sseStarted bool, ctx context.Context, cfg ProxyConfig, beURL, apiKey string, generic map[string]interface{}, model, pinnedSys string) bool {
	if !sseStarted {
		flusher = startSSEStream(w)
	}

	hdrTimeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if hdrTimeout <= 0 {
		hdrTimeout = 300 * time.Second
	}
	client := &http.Client{
		Transport: &http.Transport{ResponseHeaderTimeout: hdrTimeout},
	}
	pivotCue := "\nWait—step back and check a completely different assumption before continuing:\n"
	accumulated := ""
	var thinkWords []string
	nudged := false
	streamToolTracker := NewStreamingToolLoopTracker()
	chunkCount := 0
	streamStart := time.Now()
	nudgePasses := 0
	internalToolRounds := 0

	for nudgePasses < 3 && internalToolRounds < 4 {
		if ctx.Err() != nil {
			return nudged
		}
		if internalToolRounds >= 3 {
			stripVirtualToolFromGeneric(generic, "paged_scan_file")
		}
		streamToolTracker.ResetPass()
		sanitizeOutboundGeneric(generic)
		payload, _ := json.Marshal(generic)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, beURL+"/v1/chat/completions", bytes.NewReader(payload))
		if reqErr != nil {
			break
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := doRequestWithSSEKeepalive(ctx, client, req, w, flusher, true)
		if err != nil {
			if ctx.Err() == nil {
				emitSSEDelta(w, flusher, model, fmt.Sprintf("\n[paged-proxy stream error: %v]", err))
			}
			break
		}
		if resp.StatusCode >= 400 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			writeSSEAbort(w, flusher, model, fmt.Sprintf("\n[paged-proxy backend HTTP %d: %s]", resp.StatusCode, strings.TrimSpace(string(errBody))))
			return nudged
		}

		reader := bufio.NewReader(resp.Body)
		needNudge := false
		didInternalTool := false
		inThink := false
		for {
			if ctx.Err() != nil {
				resp.Body.Close()
				return nudged
			}
			line, rErr := reader.ReadString('\n')
			if len(line) > 0 {
				trimmed := strings.TrimSpace(line)
				if trimmed == "data: [DONE]" {
					resp.Body.Close()
					if didInternalTool {
						break
					}
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
					if flusher != nil {
						flusher.Flush()
					}
					return nudged
				}
				if strings.HasPrefix(trimmed, "data: ") {
					chunkStr := strings.TrimPrefix(trimmed, "data: ")
					chunkCount++
					elapsed := time.Since(streamStart).Seconds()
					tps := 0.0
					if elapsed > 0.05 {
						tps = float64(chunkCount) / elapsed
					}

					// Track streaming delta.tool_calls for loop breaking, full-write guard, and server-side paged_scan_file.
					tripped, hint := streamToolTracker.IngestChunk(chunkStr, s.loopBreaker, cfg.V3Part2.LoopBreaker.MaxIdenticalToolCalls)
					if cfg.V3Part2.LoopBreaker.Enabled && tripped {
						resp.Body.Close()
						go s.alerts.Dispatch("on_blocked_or_loop", "Streaming Tool Loop Aborted", hint)
						writeSSEAbort(w, flusher, model, "\n"+hint)
						return true
					}
					for len(streamToolTracker.Completed) > 0 {
						tc := streamToolTracker.Completed[0]
						streamToolTracker.Completed = streamToolTracker.Completed[1:]
						s.pm.CheckFullWriteGuard(tc[0], tc[1], cfg.MaxFullWriteLines)
					}

					filteredChunk, suppressChunk, isToolCallsFinish := streamToolTracker.FilterChunkForTool(chunkStr, "paged_scan_file")

					for len(streamToolTracker.CompletedWithID) > 0 {
						tc := streamToolTracker.CompletedWithID[0]
						streamToolTracker.CompletedWithID = streamToolTracker.CompletedWithID[1:]
						if tc[0] == "paged_scan_file" && !streamToolTracker.SawNonTargetToolInPass("paged_scan_file") {
							cfgScan := cfg
							cfgScan.Backend = beURL
							s.setPhase("Scanning", model, beURL, tps)
							var scanOut string
							_ = runWithSSEKeepalive(ctx, w, flusher, true, func() error {
								scanOut = s.pm.RunPagedScanTool(cfgScan, model, pinnedSys, tc[1])
								return nil
							})
							msgs, _ := generic["messages"].([]interface{})
							msgs = append(msgs,
								map[string]interface{}{
									"role":    "assistant",
									"content": nil,
									"tool_calls": []interface{}{
										map[string]interface{}{
											"id":   tc[2],
											"type": "function",
											"function": map[string]interface{}{
												"name":      "paged_scan_file",
												"arguments": tc[1],
											},
										},
									},
								},
								map[string]interface{}{
									"role":         "tool",
									"tool_call_id": tc[2],
									"name":         "paged_scan_file",
									"content":      scanOut,
								},
							)
							generic["messages"] = msgs
							didInternalTool = true
						}
					}

			if suppressChunk {
				if didInternalTool && isToolCallsFinish {
					break
				}
				continue
			}
			if filteredChunk != "" {
				if didInternalTool && isToolCallsFinish {
					filteredChunk = strings.ReplaceAll(filteredChunk, `"finish_reason":"tool_calls"`, `"finish_reason":null`)
					filteredChunk = strings.ReplaceAll(filteredChunk, `"finish_reason": "tool_calls"`, `"finish_reason": null`)
				}
				chunkStr = filteredChunk
				line = "data: " + filteredChunk + "\n"
			} else if didInternalTool && isToolCallsFinish {
				break
			}

					deltaTxt, isReason := extractSSEDelta(chunkStr)
					if strings.Contains(deltaTxt, "<think>") {
						inThink = true
						s.setPhase("Thinking", model, beURL, tps)
					} else if strings.Contains(deltaTxt, "</think>") {
						inThink = false
						s.pm.SpeculativeReadAheadFromThink(accumulated)
						s.setPhase("Writing", model, beURL, tps)
					} else if inThink || isReason {
						if chunkCount%8 == 1 {
							s.setPhase("Thinking", model, beURL, tps)
						}
					} else if deltaTxt != "" && chunkCount%8 == 1 {
						s.setPhase("Writing", model, beURL, tps)
					}

					if deltaTxt != "" {
						accumulated += deltaTxt
					}
					if (inThink || isReason) && cfg.AgentMode.NudgeOnLoop && nudgePasses < 2 {
						for _, tok := range strings.Fields(deltaTxt) {
							thinkWords = append(thinkWords, strings.ToLower(tok))
						}
						if len(thinkWords) > 256 {
							thinkWords = thinkWords[len(thinkWords)-256:]
						}
						thresh := cfg.AgentMode.NudgeRepeatThreshold
						if cfg.V3Part2.LoopBreaker.Enabled && cfg.V3Part2.LoopBreaker.NgramRepeatThreshold > 0 && cfg.V3Part2.LoopBreaker.NgramRepeatThreshold < thresh {
							thresh = cfg.V3Part2.LoopBreaker.NgramRepeatThreshold
						}
						looped := detectNgramLoop(thinkWords, cfg.AgentMode.NudgeNgramSize, thresh)
						if (looped || s.nudgeFlag.Swap(false)) && (strings.Contains(deltaTxt, "\n") || strings.Contains(deltaTxt, ".")) {
							_, _ = io.WriteString(w, line+"\n")
							if flusher != nil {
								flusher.Flush()
							}
							needNudge = true
							break
						}
					}
					_, _ = io.WriteString(w, line+"\n")
					if flusher != nil {
						flusher.Flush()
					}
				} else if trimmed != "" {
					_, _ = io.WriteString(w, line)
				}
			}
			if rErr != nil {
				break
			}
		}
		resp.Body.Close()
		if didInternalTool {
			internalToolRounds++
			accumulated = ""
			thinkWords = nil
			continue
		}
		if !needNudge {
			break
		}
		nudgePasses++
		nudged = true
		s.nudgeCount.Add(1)
		nudgePrefix := ""
		if inThink || strings.Count(accumulated, "<think>") > strings.Count(accumulated, "</think>") {
			nudgePrefix = "\n</think>\n"
		}
		fullCue := nudgePrefix + pivotCue
		msgs, _ := generic["messages"].([]interface{})
		generic["messages"] = append(msgs, map[string]interface{}{"role": "assistant", "content": accumulated + fullCue})
		generic["temperature"] = 0.85
		accumulated += fullCue
		thinkWords = nil
		emitSSEDelta(w, flusher, model, fullCue)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return nudged

}

func extractSSEDelta(jsonChunk string) (string, bool) {
	var m struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(jsonChunk), &m) != nil || len(m.Choices) == 0 {
		return "", false
	}
	if m.Choices[0].Delta.ReasoningContent != "" {
		return m.Choices[0].Delta.ReasoningContent, true
	}
	return m.Choices[0].Delta.Content, false
}

func detectNgramLoop(words []string, n, threshold int) bool {
	if n <= 1 || len(words) < n*threshold {
		return false
	}
	counts := make(map[string]int)
	for i := 0; i <= len(words)-n; i++ {
		key := strings.Join(words[i:i+n], " ")
		counts[key]++
		if counts[key] >= threshold {
			return true
		}
	}
	return false
}

func emitSSEDelta(w http.ResponseWriter, flusher http.Flusher, model, text string) {
	chunk := map[string]interface{}{
		"object": "chat.completion.chunk",
		"model":  model,
		"choices": []map[string]interface{}{
			{"index": 0, "delta": map[string]interface{}{"content": text}},
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func emitSSEFinish(w http.ResponseWriter, flusher http.Flusher, model string) {
	finishChunk := fmt.Sprintf(`{"id":"chatcmpl-turtle","object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, time.Now().Unix(), model)
	_, _ = io.WriteString(w, "data: "+finishChunk+"\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *ProxyServer) writeShortCircuitResponse(w http.ResponseWriter, parsed ChatRequest, text string) {
	if parsed.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		emitSSEDelta(w, flusher, parsed.Model, text)
		emitSSEFinish(w, flusher, parsed.Model)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id":      "paged-proxy-local",
		"object":  "chat.completion",
		"model":   parsed.Model,
		"choices": []map[string]interface{}{{"index": 0, "finish_reason": "stop", "message": map[string]interface{}{"role": "assistant", "content": text}}},
	})
}

func (s *ProxyServer) forwardRaw(w http.ResponseWriter, r *http.Request, backend, apiKey string, body []byte) {
	target, err := url.Parse(backend)
	if err != nil {
		http.Error(w, "invalid backend URL", http.StatusInternalServerError)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	proxy := httputil.NewSingleHostReverseProxy(target)
	if apiKey != "" {
		orig := proxy.Director
		proxy.Director = func(req *http.Request) {
			orig(req)
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	proxy.ServeHTTP(w, r)
}

func (s *ProxyServer) forwardRawWithFallback(w http.ResponseWriter, r *http.Request, primary, fallback, apiKey string, body []byte) {
	if fallback == "" {
		s.forwardRaw(w, r, primary, apiKey, body)
		return
	}
	client := &http.Client{Timeout: 2 * time.Second}
	if resp, err := client.Get(primary + "/health"); err == nil {
		resp.Body.Close()
		if resp.StatusCode < 500 {
			s.forwardRaw(w, r, primary, apiKey, body)
			return
		}
	}
	s.forwardRaw(w, r, fallback, apiKey, body)
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func coalesceLeadingSystemMessages(generic map[string]interface{}) []byte {
	msgs, ok := generic["messages"].([]interface{})
	if !ok || len(msgs) == 0 {
		b, _ := json.Marshal(generic)
		return b
	}
	var sysParts []string
	var rest []interface{}
	for _, raw := range msgs {
		m, ok := raw.(map[string]interface{})
		if ok && strings.EqualFold(fmt.Sprint(m["role"]), "system") {
			if txt := strings.TrimSpace(extractText(m["content"])); txt != "" {
				sysParts = append(sysParts, txt)
			}
		} else {
			rest = append(rest, raw)
		}
	}
	if len(sysParts) > 0 {
		merged := make([]interface{}, 0, 1+len(rest))
		merged = append(merged, map[string]interface{}{"role": "system", "content": strings.Join(sysParts, "\n\n")})
		merged = append(merged, rest...)
		generic["messages"] = merged
	}
	b, _ := json.Marshal(generic)
	return b
}
