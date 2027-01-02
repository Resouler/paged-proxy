package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type JobTask struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	TargetFile   string   `json:"target_file"`
	LineHint     string   `json:"line_hint,omitempty"`
	Instructions string   `json:"instructions"`
	MustContain  []string `json:"must_contain,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	RequireEdit  bool     `json:"require_edit"`
	Attempts     int      `json:"attempts"`
	MaxAttempts  int      `json:"max_attempts"`
	Status       string   `json:"status"`
	LastError    string   `json:"last_error,omitempty"`
	Summary      string   `json:"summary,omitempty"`
}

type coderLastRun struct {
	Repo      string                   `json:"repo"`
	Model     string                   `json:"model"`
	Prompt    string                   `json:"prompt"`
	Status    string                   `json:"status"`
	StartedAt string                   `json:"started_at"`
	Jobs      []JobTask                `json:"jobs,omitempty"`
	Events    []map[string]interface{} `json:"events"`
}

type voiceSteerRequest struct {
	Query   string
	IsSteer bool
	ReplyCh chan string
}

type coderSessionState struct {
	mu          sync.Mutex
	cancel      context.CancelFunc
	active      bool
	runID       uint64
	lastRun     coderLastRun
	ring0Repo   string
	ring0MemSig string
	ring0Prefix string
	steerQueue  []voiceSteerRequest
	lastReceipt string
	lastMood    string
}

var activeCoder = &coderSessionState{}

func recordCoderEvent(runID uint64, eventType string, payload map[string]interface{}) {
	cp := make(map[string]interface{}, len(payload)+2)
	for k, v := range payload {
		cp[k] = v
	}
	cp["type"] = eventType
	if _, ok := cp["ts"]; !ok {
		cp["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	activeCoder.mu.Lock()
	defer activeCoder.mu.Unlock()
	if runID != 0 && activeCoder.runID != runID {
		return
	}
	switch eventType {
	case "status":
		if phase, ok := payload["phase"].(string); ok && phase != "" {
			activeCoder.lastRun.Status = phase
		}
	case "done":
		if reason, ok := payload["reason"].(string); ok && reason != "" {
			activeCoder.lastRun.Status = reason
		} else {
			activeCoder.lastRun.Status = "done"
		}
	case "error":
		activeCoder.lastRun.Status = "error"
	case "job_plan":
		if raw, err := json.Marshal(payload["jobs"]); err == nil {
			var planned []JobTask
			if json.Unmarshal(raw, &planned) == nil {
				activeCoder.lastRun.Jobs = planned
			}
		}
	case "job_update":
		if raw, err := json.Marshal(payload["job"]); err == nil {
			var upd JobTask
			if json.Unmarshal(raw, &upd) == nil {
				found := false
				for i := range activeCoder.lastRun.Jobs {
					if activeCoder.lastRun.Jobs[i].ID == upd.ID {
						activeCoder.lastRun.Jobs[i] = upd
						found = true
						break
					}
				}
				if !found && upd.ID != "" {
					activeCoder.lastRun.Jobs = append(activeCoder.lastRun.Jobs, upd)
				}
			}
		}
	}
	if (eventType == "think" || eventType == "text") && len(activeCoder.lastRun.Events) > 0 {
		last := activeCoder.lastRun.Events[len(activeCoder.lastRun.Events)-1]
		if last["type"] == eventType && last["step"] == cp["step"] {
			prevDelta, _ := last["delta"].(string)
			curDelta, _ := cp["delta"].(string)
			last["delta"] = prevDelta + curDelta
			if tps, ok := cp["tps"]; ok {
				last["tps"] = tps
			}
			last["ts"] = cp["ts"]
			return
		}
	}
	if len(activeCoder.lastRun.Events) < 1000 {
		activeCoder.lastRun.Events = append(activeCoder.lastRun.Events, cp)
	}
}

func (s *ProxyServer) handleCoderLastRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	activeCoder.mu.Lock()
	events := make([]map[string]interface{}, len(activeCoder.lastRun.Events))
	for i, ev := range activeCoder.lastRun.Events {
		cp := make(map[string]interface{}, len(ev))
		for k, v := range ev {
			cp[k] = v
		}
		events[i] = cp
	}
	resp := map[string]interface{}{
		"active":     activeCoder.active,
		"repo":       activeCoder.lastRun.Repo,
		"model":      activeCoder.lastRun.Model,
		"prompt":     activeCoder.lastRun.Prompt,
		"status":     activeCoder.lastRun.Status,
		"started_at": activeCoder.lastRun.StartedAt,
		"jobs":       append([]JobTask(nil), activeCoder.lastRun.Jobs...),
		"events":     events,
	}
	activeCoder.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *ProxyServer) handleCoderClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	activeCoder.mu.Lock()
	activeCoder.lastRun = coderLastRun{Events: []map[string]interface{}{}}
	activeCoder.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"cleared"}`))
}

type coderRunReq struct {
	Repo       string `json:"repo"`
	Prompt     string `json:"prompt"`
	Model      string `json:"model"`
	MaxSteps   *int   `json:"max_steps,omitempty"`
	TargetNode string `json:"target_node,omitempty"`
}

func emitCoderEvent(w http.ResponseWriter, flusher http.Flusher, eventType string, payload map[string]interface{}) {
	if payload == nil {
		payload = map[string]interface{}{}
	}
	payload["type"] = eventType
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *ProxyServer) handleCoderStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	activeCoder.mu.Lock()
	cancel := activeCoder.cancel
	activeCoder.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"stopping"}`))
}

func (s *ProxyServer) handleCoderRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req coderRunReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" {
		http.Error(w, "prompt required", http.StatusBadRequest)
		return
	}
	if req.Model == "" {
		req.Model = "bonsai"
	}

	cfg := s.cfgStore.Get()
	targetNode := strings.TrimRight(strings.TrimSpace(req.TargetNode), "/")
	if targetNode != "" && !strings.EqualFold(targetNode, "local") {
		if !strings.HasPrefix(targetNode, "http://") && !strings.HasPrefix(targetNode, "https://") {
			http.Error(w, "invalid target_node URL", http.StatusBadRequest)
			return
		}
		fwdReq := req
		fwdReq.TargetNode = "local"
		fwdBody, _ := json.Marshal(fwdReq)
		hdrTimeout := time.Duration(cfg.TimeoutSeconds) * time.Second
		if hdrTimeout <= 0 {
			hdrTimeout = 300 * time.Second
		}
		client := &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: hdrTimeout}}
		httpReq, reqErr := http.NewRequestWithContext(r.Context(), http.MethodPost, targetNode+"/v1/coder/run", bytes.NewReader(fwdBody))
		if reqErr != nil {
			http.Error(w, reqErr.Error(), http.StatusInternalServerError)
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if tok := strings.TrimSpace(cfg.TurtleNetToken); tok != "" {
			httpReq.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, doErr := client.Do(httpReq)
		if doErr != nil {
			http.Error(w, "remote peer error: "+doErr.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			http.Error(w, fmt.Sprintf("remote peer HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody))), resp.StatusCode)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, _ := w.(http.Flusher)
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
		return
	}
	if strings.TrimSpace(req.Repo) == "" {
		http.Error(w, "repo required", http.StatusBadRequest)
		return
	}
	workDir, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, req.Repo)
	if err != nil {
		http.Error(w, "invalid repo: "+err.Error(), http.StatusBadRequest)
		return
	}
	if info, statErr := os.Stat(workDir); statErr != nil || !info.IsDir() {
		http.Error(w, "workspace repo not found: "+req.Repo, http.StatusBadRequest)
		return
	}
	beURL, _, apiKey, _, prof := s.resolveRoute(cfg, req.Model)
	upstream := beURL + "/v1/chat/completions"

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)

	if err := s.wd.EnsureAwake(r.Context()); err != nil {
		emitCoderEvent(w, flusher, "error", map[string]interface{}{"message": "wake failed: " + err.Error()})
		return
	}
	q := s.queueForBackend(beURL)
	if !q.Acquire(r.Context()) {
		emitCoderEvent(w, flusher, "error", map[string]interface{}{"message": "cancelled while queued"})
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	genID := s.registerActiveCancel(cancel)
	s.gpuBusy.Store(true)
	activeCoder.mu.Lock()
	if activeCoder.cancel != nil {
		activeCoder.cancel()
	}
	activeCoder.runID++
	myRunID := activeCoder.runID
	activeCoder.cancel = cancel
	activeCoder.active = true
	activeCoder.lastRun = coderLastRun{
		Repo:      req.Repo,
		Model:     req.Model,
		Prompt:    req.Prompt,
		Status:    "running",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		Events:    []map[string]interface{}{},
	}
	activeCoder.mu.Unlock()
	emit := func(eventType string, payload map[string]interface{}) {
		emitCoderEvent(w, flusher, eventType, payload)
		recordCoderEvent(myRunID, eventType, payload)
	}
	defer func() {
		activeCoder.mu.Lock()
		if activeCoder.runID == myRunID {
			activeCoder.active = false
			activeCoder.cancel = nil
			for _, sr := range activeCoder.steerQueue {
				select {
				case sr.ReplyCh <- "[happy] The coder run just finished; I'm idle now.":
				default:
				}
			}
			activeCoder.steerQueue = nil
		}
		activeCoder.mu.Unlock()
		s.unregisterActiveCancel(genID)
		cancel()
		s.gpuBusy.Store(false)
		s.coderQueueDepth.Store(0)
		s.activeMode.Store("idle")
		s.setPhase("Idle", req.Model, beURL, 0)
		s.lastGPUActivity.Store(time.Now().UnixNano())
		q.Release()
	}()

	envRule := "Environment: Windows PowerShell. NEVER use Unix commands (grep, wc, ls, head, sed, &&) in run_cmd; use scan_file and read_lines for all file searches."
	if runtime.GOOS != "windows" {
		envRule = fmt.Sprintf("Environment: %s bash. Use scan_file and read_lines for all file searches.", runtime.GOOS)
	}
	var rootFiles []string
	if entries, err := os.ReadDir(workDir); err == nil {
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				rootFiles = append(rootFiles, name)
				if len(rootFiles) >= 40 {
					break
				}
			}
		}
	}
	fileListHint := ""
	if len(rootFiles) > 0 {
		fileListHint = "\nTop-level files: " + strings.Join(rootFiles, ", ")
	}

	workerToolList := `You have ONLY 7 tools:
1. scan_file(path, query) — search any file across pages with exact line numbers.
2. read_lines(path, start_line, end_line) — read exact numbered lines (L1: ...). Never request more than 260 lines at once.
3. replace_lines(path, start_line, end_line, new_text) — replace 1-indexed inclusive line range [start_line..end_line] (preferred when line numbers are known).
4. patch_file(path, old_text, new_text) — replace a block in a file with 3-tier fuzzy matching (do NOT include L<num>: prefixes).
5. map_symbols(path) — list compact func/type/method symbol skeletons with line ranges.
6. who_calls_this(symbol) — search workspace source files for call sites (file:line, max 25).
7. snap_ui(tab, url) — capture a headless Edge/Chrome screenshot (default http://127.0.0.1:8080) to inspect UI edits.`
	if cfg.AgentMode.CoderEnableRunCmd {
		workerToolList = `You have ONLY 9 tools:
1. scan_file(path, query) — search any file across pages with exact line numbers.
2. read_lines(path, start_line, end_line) — read exact numbered lines (L1: ...). Never request more than 260 lines at once.
3. replace_lines(path, start_line, end_line, new_text) — replace 1-indexed inclusive line range [start_line..end_line] (preferred when line numbers are known).
4. patch_file(path, old_text, new_text) — replace a block in a file with 3-tier fuzzy matching (do NOT include L<num>: prefixes).
5. map_symbols(path) — list compact func/type/method symbol skeletons with line ranges.
6. who_calls_this(symbol) — search workspace source files for call sites (file:line, max 25).
7. snap_ui(tab, url) — capture a headless Edge/Chrome screenshot (default http://127.0.0.1:8080) to inspect UI edits.
8. run_cmd(command) — run a shell command in the workspace.`
	}
	workerStyle := strings.TrimSpace(cfg.AgentMode.CoderWorkerStyle)
	if workerStyle == "" {
		workerStyle = defaultCoderWorkerStyle
	}
	sysPrompt := fmt.Sprintf(`You are a fast, surgical coding agent running on an 8GB VRAM GPU (16K context window).
Workspace: %s.%s
%s
%s

Protocol Rules:
- Call ONLY ONE tool per response. Never emit multiple <tool_call> blocks in a single turn.
- CRITICAL: Keep <think> under 200 words. NEVER draft full HTML/code blocks inside <think>—close </think> immediately and put the code directly inside the replace_lines tool call.

Behavioral Rules:
%s`, workDir, fileListHint, envRule, workerToolList, workerStyle)

	tools := []map[string]interface{}{
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "scan_file",
				"description": "Search a file across paged chunks and return matching sections with exact line numbers.",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"path":  map[string]string{"type": "string", "description": "Relative file path in workspace"},
						"query": map[string]string{"type": "string", "description": "Keyword or regex pattern to locate"},
					},
					"required": []string{"path", "query"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "read_lines",
				"description": "Read exact 1-indexed lines [start_line..end_line] from a file with L<num>: prefixes.",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"path":       map[string]string{"type": "string", "description": "Relative file path"},
						"start_line": map[string]string{"type": "integer", "description": "1-indexed start line"},
						"end_line":   map[string]string{"type": "integer", "description": "1-indexed end line (max 160 lines per call)"},
					},
					"required": []string{"path", "start_line", "end_line"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "replace_lines",
				"description": "Replace 1-indexed inclusive lines [start_line..end_line] in a workspace file with new_text (empty string deletes those lines).",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"path":       map[string]string{"type": "string", "description": "Relative file path"},
						"start_line": map[string]string{"type": "integer", "description": "1-indexed first line to replace"},
						"end_line":   map[string]string{"type": "integer", "description": "1-indexed last line to replace (inclusive)"},
						"new_text":   map[string]string{"type": "string", "description": "Replacement lines without L<num>: prefixes"},
					},
					"required": []string{"path", "start_line", "end_line", "new_text"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "patch_file",
				"description": "Replace exact old_text with new_text in a workspace file (never include L<num>: prefixes).",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"path":     map[string]string{"type": "string", "description": "Relative file path"},
						"old_text": map[string]string{"type": "string", "description": "Exact existing text to replace"},
						"new_text": map[string]string{"type": "string", "description": "Replacement text"},
					},
					"required": []string{"path", "old_text", "new_text"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "map_symbols",
				"description": "Parse a source file into a compact symbol skeleton (func/type/method -> Lstart..Lend).",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"path": map[string]string{"type": "string", "description": "Relative file path in workspace"},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "who_calls_this",
				"description": "Scan workspace source files and return file:line call sites for a symbol (capped at 25).",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"symbol": map[string]string{"type": "string", "description": "Function, method, or type identifier to search"},
					},
					"required": []string{"symbol"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "snap_ui",
				"description": "Capture a headless Edge/Chrome screenshot (downscaled to max 896px) for visual UI verification.",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"tab": map[string]string{"type": "string", "description": "Optional UI tab fragment (e.g. tab6)"},
						"url": map[string]string{"type": "string", "description": "Optional URL (default http://127.0.0.1:8080)"},
					},
				},
			},
		},
	}
	if cfg.AgentMode.CoderEnableRunCmd {
		tools = append(tools, map[string]interface{}{
			"type": "function",
			"function": map[string]interface{}{
				"name":        "run_cmd",
				"description": "Run a shell command inside the workspace directory.",
				"parameters": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"command": map[string]string{"type": "string", "description": "Command to execute"},
					},
					"required": []string{"command"},
				},
			},
		})
	}
	tools = append(tools, map[string]interface{}{
		"type": "function",
		"function": map[string]interface{}{
			"name":        "batch_ops",
			"description": "Execute up to 7 sequential tool operations (map_symbols, scan_file, read_lines, who_calls_this, patch_file, run_cmd, snap_ui) in one turn. Short-circuits on verify_edit syntax error or non-zero run_cmd exit.",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"ops": map[string]interface{}{
						"type":        "array",
						"description": "Ordered list of up to 7 operations",
						"items": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"tool": map[string]string{"type": "string", "description": "Operation name"},
								"args": map[string]interface{}{"type": "object", "description": "Operation arguments"},
							},
							"required": []string{"tool", "args"},
						},
					},
				},
				"required": []string{"ops"},
			},
		},
	})

	s.activeMode.Store("coder")
	s.setPhase("Planning", req.Model, beURL, 0)
	s.coderQueueDepth.Store(1)
	emit("status", map[string]interface{}{
		"phase":   "Planning job queue",
		"step":    0,
		"workdir": workDir,
	})

	cpt := prof.CharsPerToken
	if cpt <= 0 {
		cpt = 3.2
	}
	attWindow := cfg.EffectiveAttentionWindowTokens()
	maxPromptChars := int(float64(attWindow-4096) * cpt)
	if maxPromptChars < 8000 {
		maxPromptChars = 8000
	}
	hdrTimeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if hdrTimeout <= 0 {
		hdrTimeout = 300 * time.Second
	}
	httpClient := &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: hdrTimeout}}

	maxAttempts := cfg.AgentMode.CoderMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 2
	}
	thinkCharLimit := cfg.AgentMode.CoderThinkCharLimit
	if thinkCharLimit < 0 {
		thinkCharLimit = 8500
	}
	repPenalty := cfg.AgentMode.CoderRepetitionPenalty
	if repPenalty <= 0 {
		repPenalty = 1.12
	}
	presPenalty := cfg.AgentMode.CoderPresencePenalty
	if presPenalty < 0 {
		presPenalty = 0.4
	}
	loopChars := cfg.AgentMode.CoderLoopChars
	if loopChars < 0 {
		loopChars = 120
	}
	loopRepeats := cfg.AgentMode.CoderLoopRepeats
	if loopRepeats <= 1 {
		loopRepeats = 4
	}
	plannerMaxTokens := cfg.AgentMode.CoderPlannerMaxTokens
	if plannerMaxTokens <= 0 {
		plannerMaxTokens = 2048
	}
	plannerStyle := strings.TrimSpace(cfg.AgentMode.CoderPlannerStyle)
	if plannerStyle == "" {
		plannerStyle = defaultCoderPlannerStyle
	}
	jobs, planNote := planCoderJobs(ctx, httpClient, upstream, apiKey, req.Model, workDir, req.Prompt, fileListHint, cfg.AgentMode.CoderEnablePlanner, plannerStyle, maxAttempts, plannerMaxTokens, repPenalty, presPenalty)
	emit("job_plan", map[string]interface{}{"jobs": jobs, "note": planNote})

	perAttemptSteps := cfg.AgentMode.CoderStepsPerJob
	if perAttemptSteps <= 0 {
		perAttemptSteps = 10
	}
	if req.MaxSteps != nil && *req.MaxSteps > 0 && *req.MaxSteps < perAttemptSteps {
		perAttemptSteps = *req.MaxSteps
	}

	pending := make([]int, len(jobs))
	for i := range jobs {
		pending[i] = i
	}
	var completedLedger []string
	globalStep := 0

	ring0Root := s.buildRing0RootPrefix(req.Repo, req.Prompt)
	sacCard := newSACStateCard(req.Prompt)
	sacBudget := maxPromptChars
	if cfg.SACMode && sacBudget > 6400 {
		sacBudget = 6400
	}
	for len(pending) > 0 {
		if ctx.Err() != nil {
			emit("done", map[string]interface{}{"reason": "stopped"})
			return
		}

		jobIdx := pending[0]
		pending = pending[1:]
		job := &jobs[jobIdx]
		completedJobs := 0
		for _, j := range jobs {
			if j.Status == "done" || j.Status == "failed" {
				completedJobs++
			}
		}
		s.activeMode.Store("coder")
		s.setPhase(fmt.Sprintf("Job %d/%d", jobIdx+1, len(jobs)), req.Model, beURL, 0)
		s.coderQueueDepth.Store(int64(len(jobs) - completedJobs))
		job.Attempts++
		if job.Attempts > 1 {
			job.Status = "retrying"
		} else {
			job.Status = "running"
		}
		emit("job_update", map[string]interface{}{"job": cloneJobTask(*job)})

		beforeHash := ""
		if job.TargetFile != "" {
			beforeHash = fileSHA256(filepath.Join(workDir, job.TargetFile))
		}

		var taskPrompt strings.Builder
		fmt.Fprintf(&taskPrompt, "Task [%s]: %s\n", job.ID, job.Title)
		if job.TargetFile != "" {
			fmt.Fprintf(&taskPrompt, "Target file: %s", job.TargetFile)
			if job.LineHint != "" {
				fmt.Fprintf(&taskPrompt, " (lines: %s)", job.LineHint)
			}
			taskPrompt.WriteString("\n")
		}
		fmt.Fprintf(&taskPrompt, "Instructions: %s\n", job.Instructions)
		if job.RequireEdit && job.Mode != "read" && len(job.MustContain) > 0 {
			fmt.Fprintf(&taskPrompt, "Required substrings after edit: %s\n", strings.Join(job.MustContain, ", "))
		}
		if len(completedLedger) > 0 {
			fmt.Fprintf(&taskPrompt, "\nCompleted tasks:\n- %s\n", strings.Join(completedLedger, "\n- "))
		}
		if job.LastError != "" {
			retryTmpl := strings.TrimSpace(cfg.AgentMode.CoderRetryTemplate)
			if retryTmpl == "" {
				retryTmpl = defaultCoderRetryTemplate
			}
			lineHint := job.LineHint
			if lineHint == "" {
				lineHint = "relevant section"
			}
			nudge := strings.ReplaceAll(retryTmpl, "{{error}}", job.LastError)
			nudge = strings.ReplaceAll(nudge, "{{line_hint}}", lineHint)
			fmt.Fprintf(&taskPrompt, "\n%s\n", nudge)
		}
		if s.memory != nil {
			lessonQuery := job.Title + " " + job.TargetFile + " " + job.Instructions
			if recalled := s.memory.RecallLessons(workDir, lessonQuery, 2, 400); len(recalled) > 0 {
				fmt.Fprintf(&taskPrompt, "\nRelevant workspace lessons:\n- %s\n", strings.Join(recalled, "\n- "))
			}
		}

		messages := []map[string]interface{}{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": taskPrompt.String()},
		}

		emit("status", map[string]interface{}{
			"phase": fmt.Sprintf("Job %d/%d (%s) · Attempt %d/%d", jobIdx+1, len(jobs), job.Title, job.Attempts, job.MaxAttempts),
			"step":  globalStep,
		})

		attemptAbortReason := ""
		lastSummary := ""
		readOnlyStreak := 0
		editedThisAttempt := false
		lastForkNote := ""
		var jobReceipts []coderToolReceipt
		jobCtx := withCoderTaskMode(ctx, job.Mode)

		for step := 1; step <= perAttemptSteps; step++ {
			if ctx.Err() != nil {
				emit("done", map[string]interface{}{"reason": "stopped"})
				return
			}
			s.processPendingVoiceSteers(ctx, httpClient, upstream, apiKey, req.Model, ring0Root, sacCard, emit)
			globalStep++
			if cfg.SACMode {
				messages = compactCoderMessagesSAC(messages, sacCard, sacBudget)
			} else {
				messages, _ = trimCoderMessages(messages, maxPromptChars)
			}
			StripOldImages(messages)

			estPromptChars := 0
			for _, m := range messages {
				estPromptChars += coderMsgChars(m)
			}
			maxToks := attWindow - int(float64(estPromptChars)/cpt) - 512
			if maxToks < 512 {
				maxToks = 512
			} else if maxToks > 4096 {
				maxToks = 4096
			}
			reqBody, _ := json.Marshal(map[string]interface{}{
				"model":              req.Model,
				"messages":           messages,
				"tools":              tools,
				"max_tokens":         maxToks,
				"stream":             true,
				"temperature":        0.25,
				"presence_penalty":   presPenalty,
				"repetition_penalty": repPenalty,
			})

			httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(reqBody))
			httpReq.Header.Set("Content-Type", "application/json")
			if apiKey != "" {
				httpReq.Header.Set("Authorization", "Bearer "+apiKey)
			}
			resp, err := httpClient.Do(httpReq)
			if err != nil {
				attemptAbortReason = err.Error()
				break
			}
			if resp.StatusCode >= 400 {
				errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				resp.Body.Close()
				attemptAbortReason = fmt.Sprintf("backend HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
				break
			}

			type pendingToolCall struct {
				ID   string
				Name string
				Args strings.Builder
			}
			var toolCalls []*pendingToolCall
			var fullContent strings.Builder
			var thinkBuf strings.Builder
			inThink := false
			stepStart := time.Now()
			tokCount := 0
			xmlLoopReason := ""
			thinkBreakReason := ""

			scanner := bufio.NewScanner(resp.Body)
			scanner.Buffer(make([]byte, 256*1024), 4*1024*1024)
		scanLoop:
			for scanner.Scan() {
				line := scanner.Text()
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				data := strings.TrimPrefix(line, "data: ")
				if data == "[DONE]" {
					break
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content   string `json:"content"`
							Reasoning string `json:"reasoning_content"`
							ToolCalls []struct {
								Index    int    `json:"index"`
								ID       string `json:"id"`
								Function struct {
									Name      string `json:"name"`
									Arguments string `json:"arguments"`
								} `json:"function"`
							} `json:"tool_calls"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Choices) == 0 {
					continue
				}
				delta := chunk.Choices[0].Delta
				if delta.Reasoning != "" {
					tokCount++
					thinkBuf.WriteString(delta.Reasoning)
					emit("think", map[string]interface{}{
						"delta": delta.Reasoning,
						"step":  globalStep,
						"tps":   float64(tokCount) / maxFloat(time.Since(stepStart).Seconds(), 0.1),
					})
					if thinkCharLimit > 0 && thinkBuf.Len() > thinkCharLimit {
						thinkBreakReason = fmt.Sprintf("thinking exceeded %d chars without closing </think>", thinkCharLimit)
						break scanLoop
					}
					if loopChars > 0 && hasRepeatedSubstring(stripThinkMarkup(thinkBuf.String()), loopChars, loopRepeats) {
						thinkBreakReason = fmt.Sprintf("thinking repeated a %d-char loop %d+ times", loopChars, loopRepeats)
						break scanLoop
					}
				}
				if delta.Content != "" {
					tokCount++
					fullContent.WriteString(delta.Content)
					txt := delta.Content
					if strings.Contains(txt, "<think>") {
						inThink = true
						txt = strings.ReplaceAll(txt, "<think>", "")
					}
					if strings.Contains(txt, "</think>") {
						parts := strings.SplitN(txt, "</think>", 2)
						if parts[0] != "" {
							emit("think", map[string]interface{}{"delta": parts[0], "step": globalStep})
						}
						inThink = false
						thinkBuf.Reset()
						if parts[1] != "" {
							emit("text", map[string]interface{}{"delta": parts[1], "step": globalStep})
						}
					} else if inThink {
						thinkBuf.WriteString(txt)
						emit("think", map[string]interface{}{
							"delta": txt,
							"step":  globalStep,
							"tps":   float64(tokCount) / maxFloat(time.Since(stepStart).Seconds(), 0.1),
						})
						if thinkCharLimit > 0 && thinkBuf.Len() > thinkCharLimit {
							thinkBreakReason = fmt.Sprintf("thinking exceeded %d chars without closing </think>", thinkCharLimit)
							break scanLoop
						}
						if loopChars > 0 && hasRepeatedSubstring(stripThinkMarkup(thinkBuf.String()), loopChars, loopRepeats) {
							thinkBreakReason = fmt.Sprintf("thinking repeated a %d-char loop %d+ times", loopChars, loopRepeats)
							break scanLoop
						}
					} else {
						emit("text", map[string]interface{}{"delta": txt, "step": globalStep})
					}
				}
				for _, tc := range delta.ToolCalls {
					idx := tc.Index
					if idx < 0 {
						idx = 0
					}
					for len(toolCalls) <= idx {
						toolCalls = append(toolCalls, &pendingToolCall{})
					}
					if tc.ID != "" && toolCalls[idx].ID != "" && tc.ID != toolCalls[idx].ID {
						toolCalls = append(toolCalls, &pendingToolCall{})
						idx = len(toolCalls) - 1
					}
					if tc.ID != "" {
						toolCalls[idx].ID = tc.ID
					}
					if tc.Function.Name != "" {
						toolCalls[idx].Name = tc.Function.Name
					}
					if tc.Function.Arguments != "" {
						toolCalls[idx].Args.WriteString(tc.Function.Arguments)
						argsStr := toolCalls[idx].Args.String()
						if toolCalls[idx].Args.Len() > 12288 {
							xmlLoopReason = "tool arguments exceeded 12288 bytes"
							break scanLoop
						}
						if strings.Count(argsStr, "<function=") >= 2 {
							xmlLoopReason = "repeated <function=> blocks"
							break scanLoop
						}
						if strings.Count(argsStr, "<tool_call>") >= 2 {
							xmlLoopReason = "repeated <tool_call> blocks"
							break scanLoop
						}
					}
				}
			}
			resp.Body.Close()
			if thinkBreakReason != "" {
				attemptAbortReason = "think circuit-breaker: " + thinkBreakReason
				emit("text", map[string]interface{}{"delta": "\n[circuit-breaker] " + attemptAbortReason + "\n", "step": globalStep})
				break
			}
			if xmlLoopReason != "" {
				attemptAbortReason = "degenerate tool-call loop: " + xmlLoopReason
				break
			}

			cleaned := stripThinkBlocks(fullContent.String())
			if cleaned != "" {
				lastSummary = truncateRunes(cleaned, 140)
			}
			asstMsg := map[string]interface{}{
				"role":    "assistant",
				"content": cleaned,
			}
			if len(toolCalls) > 0 {
				var wireTCs []map[string]interface{}
				for i, tc := range toolCalls {
					if tc.ID == "" {
						tc.ID = fmt.Sprintf("call_%d_%d", globalStep, i)
					}
					histArgs := tc.Args.String()
					if !json.Valid([]byte(histArgs)) {
						if cut := strings.Index(histArgs, "</parameter>"); cut >= 0 {
							histArgs = histArgs[:cut]
						}
						if len(histArgs) > 512 {
							histArgs = strings.ToValidUTF8(histArgs[:512], "")
						}
					}
					wireTCs = append(wireTCs, map[string]interface{}{
						"id":   tc.ID,
						"type": "function",
						"function": map[string]interface{}{
							"name":      tc.Name,
							"arguments": histArgs,
						},
					})
				}
				asstMsg["tool_calls"] = wireTCs
			}
			messages = append(messages, asstMsg)
			if len(toolCalls) == 0 {
				if job.RequireEdit && !editedThisAttempt && step < perAttemptSteps-1 {
					messages = append(messages, map[string]interface{}{
						"role":    "user",
						"content": "You emitted no tool call. Immediately call replace_lines or patch_file on " + job.TargetFile + " now.",
					})
					continue
				}
				break
			}
			patchedThisTurn := false
			poppedFailedTurn := false
			for _, tc := range toolCalls {
				rawArgs := tc.Args.String()
				emit("tool_start", map[string]interface{}{
					"step": globalStep,
					"tool": tc.Name,
					"args": rawArgs,
				})
				var preSnap preEditSnapshot
				if tc.Name == "patch_file" || tc.Name == "replace_lines" {
					preSnap = snapshotTargetBeforeEdit(workDir, rawArgs)
				}
				output, diffPreview, imageDataURL, ok := s.execCoderToolWithMedia(jobCtx, workDir, tc.Name, rawArgs)
				if (tc.Name == "patch_file" || tc.Name == "replace_lines") && hasVerifyEditError(output) {
					_ = restorePreEditSnapshot(preSnap)
					if len(toolCalls) == 1 && len(messages) > 0 && messages[len(messages)-1]["role"] == "assistant" {
						messages = messages[:len(messages)-1]
						poppedFailedTurn = true
					}
					forkOut, forkDiff, forkOK, forkNote := s.runVerifyTriggeredForkRetries(ctx, httpClient, upstream, apiKey, req.Model, workDir, ring0Root, sacCard, tc.Name, rawArgs, output, preSnap, tools)
					output = forkOut
					diffPreview = forkDiff
					ok = forkOK
					lastForkNote = forkNote
				}
				if (tc.Name == "patch_file" || tc.Name == "replace_lines" || (tc.Name == "batch_ops" && diffPreview != "")) && ok {
					patchedThisTurn = true
					editedThisAttempt = true
					lastSummary = summarizeCoderOutput(output)
					sacCard.RecordDiff(lastSummary)
				} else if ok && (tc.Name == "scan_file" || tc.Name == "read_lines" || tc.Name == "map_symbols" || tc.Name == "who_calls_this" || tc.Name == "snap_ui" || tc.Name == "batch_ops") {
					sacCard.RecordFact(tc.Name + ": " + summarizeCoderOutput(output))
				}
				jobReceipts = append(jobReceipts, coderToolReceipt{
					Tool:      tc.Name,
					OK:        ok,
					VerifyErr: hasVerifyEditError(output),
					Summary:   summarizeCoderOutput(output),
				})
				if s.memory != nil && (tc.Name == "patch_file" || tc.Name == "replace_lines") {
					if !ok {
						_ = s.memory.AppendLesson(workDir, fmt.Sprintf("%s on %s failed: %s", tc.Name, job.TargetFile, summarizeCoderOutput(output)))
					} else if strings.Contains(output, "[verify_edit ERROR]") || strings.Contains(output, "[verify_edit JSON ERROR]") {
						errIdx := strings.Index(output, "[verify_edit")
						_ = s.memory.AppendLesson(workDir, fmt.Sprintf("verify_edit after %s on %s: %s", tc.Name, job.TargetFile, output[errIdx:]))
					}
				}
				emit("tool_done", map[string]interface{}{
					"step":    globalStep,
					"tool":    tc.Name,
					"ok":      ok,
					"summary": summarizeCoderOutput(output),
					"diff":    diffPreview,
				})
				if poppedFailedTurn {
					messages = append(messages, map[string]interface{}{
						"role":    "assistant",
						"content": fmt.Sprintf("[verify_edit fork: %s] %s", lastForkNote, summarizeCoderOutput(output)),
					})
				} else {
					messages = append(messages, map[string]interface{}{
						"role":         "tool",
						"tool_call_id": tc.ID,
						"content":      output,
					})
				}
				if imageDataURL != "" {
					messages = append(messages, map[string]interface{}{
						"role": "user",
						"content": []any{
							map[string]any{"type": "text", "text": "[snap_ui visual inspection image — verify layout, contrast, clipping, and alignment]"},
							map[string]any{"type": "image_url", "image_url": map[string]any{"url": imageDataURL}},
						},
					})
				}
			}
			s.processPendingVoiceSteers(ctx, httpClient, upstream, apiKey, req.Model, ring0Root, sacCard, emit)
			if patchedThisTurn {
				readOnlyStreak = 0
			} else {
				readOnlyStreak++
				if job.RequireEdit && !editedThisAttempt && step >= 4 && messages[len(messages)-1]["role"] != "user" {
					messages = append(messages, map[string]interface{}{
						"role":    "user",
						"content": "STOP reading files. You already have the lines—call replace_lines or patch_file NOW.",
					})
				} else if readOnlyStreak >= 4 && messages[len(messages)-1]["role"] != "user" {
					readOnlyStreak = 0
					messages = append(messages, map[string]interface{}{
						"role":    "user",
						"content": "You have inspected enough code for this read-only task. Output the final concise audit report now with zero tool calls.",
					})
				}
			}
		}

		verifyErr := verifyJobTask(workDir, *job, beforeHash)
		if attemptAbortReason != "" && verifyErr == "" {
			verifyErr = attemptAbortReason
		}
		receipt, moodTag := buildGroundingReceipt(*job, jobReceipts, verifyErr, lastForkNote)
		sacCard.SetReceipt(receipt)
		activeCoder.mu.Lock()
		activeCoder.lastReceipt = receipt
		activeCoder.lastMood = moodTag
		activeCoder.mu.Unlock()
		emit("text", map[string]interface{}{
			"delta":             "\n" + receipt + "\n",
			"step":              globalStep,
			"mood":              moodTag,
			"grounding_receipt": receipt,
		})
		if verifyErr == "" {
			job.Status = "done"
			job.LastError = ""
			if lastSummary != "" {
				job.Summary = moodTag + " " + lastSummary + "\n" + receipt
			} else {
				job.Summary = moodTag + " Verified\n" + receipt
			}
			completedLedger = append(completedLedger, fmt.Sprintf("%s (%s): %s", job.ID, job.TargetFile, job.Summary))
			emit("job_update", map[string]interface{}{"job": cloneJobTask(*job), "mood": moodTag, "grounding_receipt": receipt})
			continue
		}

		job.LastError = verifyErr
		if s.memory != nil {
			_ = s.memory.AppendLesson(workDir, fmt.Sprintf("%s (%s): %s", job.ID, job.TargetFile, verifyErr))
		}
		if job.Attempts < job.MaxAttempts {
			job.Status = "retrying"
			emit("job_update", map[string]interface{}{"job": cloneJobTask(*job)})
			pending = append([]int{jobIdx}, pending...)
		} else {
			job.Status = "failed"
			emit("job_update", map[string]interface{}{"job": cloneJobTask(*job)})
		}
	}

	doneReason := "completed"
	for _, j := range jobs {
		if j.Status == "failed" {
			doneReason = "completed_with_failures"
			break
		}
	}
	activeCoder.mu.Lock()
	finalReceipt := activeCoder.lastReceipt
	finalMood := activeCoder.lastMood
	activeCoder.mu.Unlock()
	emit("done", map[string]interface{}{"reason": doneReason, "steps": globalStep, "mood": finalMood, "grounding_receipt": finalReceipt})
}

func cloneJobTask(j JobTask) JobTask {
	cp := j
	if j.MustContain != nil {
		cp.MustContain = append([]string(nil), j.MustContain...)
	}
	return cp
}

type coderTaskModeCtxKey struct{}

func withCoderTaskMode(ctx context.Context, mode string) context.Context {
	return context.WithValue(ctx, coderTaskModeCtxKey{}, strings.ToLower(strings.TrimSpace(mode)))
}

func coderTaskModeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if mode, ok := ctx.Value(coderTaskModeCtxKey{}).(string); ok {
		return mode
	}
	return ""
}

var promptTargetFilesRe = regexp.MustCompile(`(?i)(?:^|[\s` + "`" + `"'(,;:])([A-Za-z0-9_./\\-]+\.(?:html|go|js|css|json|md|py|ts|tsx|jsx|yaml|yml|toml|sh|ps1|bat))\b`)

func detectTargetFilesFromPrompt(prompt string) []string {
	matches := promptTargetFilesRe.FindAllStringSubmatchIndex(prompt, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, idx := range matches {
		if len(idx) < 4 || idx[2] < 0 || idx[3] < 0 {
			continue
		}
		if idx[2] >= 3 && prompt[idx[2]-3:idx[2]] == "://" {
			continue
		}
		cand := filepath.ToSlash(strings.TrimSpace(prompt[idx[2]:idx[3]]))
		cand = strings.TrimPrefix(cand, "./")
		if cand == "" || strings.HasPrefix(cand, "//") || strings.Contains(cand, "://") {
			continue
		}
		key := strings.ToLower(cand)
		if !seen[key] {
			seen[key] = true
			out = append(out, cand)
		}
	}
	return out
}

func detectTargetFileFromPrompt(prompt string) string {
	files := detectTargetFilesFromPrompt(prompt)
	if len(files) > 0 {
		return files[0]
	}
	return ""
}

func buildFallbackCoderJobs(prompt string, maxAttempts int) []JobTask {
	lp := strings.ToLower(prompt)
	isReadOnly := strings.Contains(lp, "read-only") || strings.Contains(lp, "read only") || strings.Contains(lp, "audit")
	mode := "edit"
	reqEdit := true
	if isReadOnly {
		mode = "read"
		reqEdit = false
	}

	files := detectTargetFilesFromPrompt(prompt)
	if len(files) <= 1 {
		targetFile := ""
		if len(files) == 1 {
			targetFile = files[0]
		}
		return []JobTask{{
			ID:           "job-1",
			Title:        truncateRunes(prompt, 48),
			TargetFile:   targetFile,
			Instructions: prompt,
			Mode:         mode,
			RequireEdit:  reqEdit,
			MaxAttempts:  maxAttempts,
			Status:       "queued",
		}}
	}

	const batchSize = 4
	var batches [][]string
	for i := 0; i < len(files); i += batchSize {
		end := i + batchSize
		if end > len(files) {
			end = len(files)
		}
		batches = append(batches, files[i:end])
	}
	// Merge a trailing 1-file remainder so batches stay cleanly at 4-5 files.
	if len(batches) >= 2 && len(batches[len(batches)-1]) == 1 {
		batches[len(batches)-2] = append(batches[len(batches)-2], batches[len(batches)-1]...)
		batches = batches[:len(batches)-1]
	}
	if len(batches) > 20 {
		batches = batches[:20]
	}

	jobs := make([]JobTask, 0, len(batches))
	for i, batch := range batches {
		bases := make([]string, len(batch))
		for j, f := range batch {
			bases[j] = filepath.Base(f)
		}
		title := fmt.Sprintf("Batch %d/%d (%d files: %s)", i+1, len(batches), len(batch), truncateRunes(strings.Join(bases, ", "), 38))
		instr := fmt.Sprintf("Focus ONLY on this batch (%d of %d) of target files:\n- %s\n\nOriginal request:\n%s", i+1, len(batches), strings.Join(batch, "\n- "), prompt)
		jobs = append(jobs, JobTask{
			ID:           fmt.Sprintf("job-%d", i+1),
			Title:        title,
			TargetFile:   batch[0],
			Instructions: instr,
			Mode:         mode,
			RequireEdit:  reqEdit,
			MaxAttempts:  maxAttempts,
			Status:       "queued",
		})
	}
	return jobs
}

var (
	psHeadNumRe         = regexp.MustCompile(`(?i)\|\s*head\s+(?:-n\s*|-)?(\d+)\b`)
	psHeadBareRe        = regexp.MustCompile(`(?i)\|\s*head(\s*(?:$|[;|]))`)
	psTailNumRe         = regexp.MustCompile(`(?i)\|\s*tail\s+(?:-n\s*|-)?(\d+)\b`)
	psTailBareRe        = regexp.MustCompile(`(?i)\|\s*tail(\s*(?:$|[;|]))`)
	psWcLinesRe         = regexp.MustCompile(`(?i)\|\s*wc\s+-l\b`)
	readOnlyWriteCmdRe  = regexp.MustCompile(`(?i)\b(?:Out-File|Set-Content|Add-Content|Clear-Content|New-Item|Remove-Item|Move-Item|Copy-Item|Rename-Item|Tee-Object|Export-Csv|Export-Clixml|tee|truncate)\b|\bsed\s+-i\b|\b(?:rm|mv|touch)\s+`)
	readOnlySafeRedirRe = regexp.MustCompile(`(?:->|=>|>=|[12*]>&[12])`)
)

func stripQuotedSegments(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					sb.WriteByte(' ')
					i++
					continue
				}
				inSingle = false
			}
			sb.WriteByte(' ')
			continue
		}
		if inDouble {
			if (ch == '`' || ch == '\\') && i+1 < len(s) {
				sb.WriteByte(' ')
				i++
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			sb.WriteByte(' ')
			continue
		}
		if ch == '\'' {
			inSingle = true
			sb.WriteByte(' ')
			continue
		}
		if ch == '"' {
			inDouble = true
			sb.WriteByte(' ')
			continue
		}
		sb.WriteByte(ch)
	}
	return sb.String()
}

func replaceUnquotedAndAnd(cmdStr string) string {
	var sb strings.Builder
	sb.Grow(len(cmdStr) + 8)
	inSingle := false
	inDouble := false
	for i := 0; i < len(cmdStr); i++ {
		ch := cmdStr[i]
		if inSingle {
			sb.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(cmdStr) && cmdStr[i+1] == '\'' {
					sb.WriteByte(cmdStr[i+1])
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			sb.WriteByte(ch)
			if (ch == '`' || ch == '\\') && i+1 < len(cmdStr) {
				sb.WriteByte(cmdStr[i+1])
				i++
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			sb.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDouble = true
			sb.WriteByte(ch)
			continue
		}
		if ch == '&' && i+1 < len(cmdStr) && cmdStr[i+1] == '&' {
			trimmed := strings.TrimRight(sb.String(), " \t")
			sb.Reset()
			sb.WriteString(trimmed)
			sb.WriteString("; ")
			i++
			for i+1 < len(cmdStr) && (cmdStr[i+1] == ' ' || cmdStr[i+1] == '\t') {
				i++
			}
			continue
		}
		sb.WriteByte(ch)
	}
	return sb.String()
}

func normalizePowerShellCmd(cmdStr string) string {
	norm := replaceUnquotedAndAnd(cmdStr)
	norm = psHeadNumRe.ReplaceAllString(norm, `| Select-Object -First $1`)
	norm = psHeadBareRe.ReplaceAllString(norm, `| Select-Object -First 10$1`)
	norm = psTailNumRe.ReplaceAllString(norm, `| Select-Object -Last $1`)
	norm = psTailBareRe.ReplaceAllString(norm, `| Select-Object -Last 10$1`)
	norm = psWcLinesRe.ReplaceAllString(norm, `| Measure-Object -Line`)
	return norm
}

func detectReadOnlyCmdViolation(cmdStr string) (string, bool) {
	unquoted := stripQuotedSegments(cmdStr)
	if m := readOnlyWriteCmdRe.FindString(unquoted); m != "" {
		return strings.TrimSpace(m), true
	}
	cleaned := readOnlySafeRedirRe.ReplaceAllString(unquoted, " ")
	if strings.Contains(cleaned, ">>") {
		return ">>", true
	}
	if strings.Contains(cleaned, ">") {
		return ">", true
	}
	return "", false
}

var structuralLineRe = regexp.MustCompile(`(?i)(<div\s+id=|<button|function\s+|func\s+)`)

func scanStructuralLines(workDir, targetFile string) string {
	if strings.TrimSpace(targetFile) == "" {
		return ""
	}
	cleanWD := filepath.Clean(workDir)
	full := filepath.Clean(filepath.Join(workDir, targetFile))
	lowWD := strings.ToLower(cleanWD)
	lowFull := strings.ToLower(full)
	if lowFull != lowWD && !strings.HasPrefix(lowFull, lowWD+string(filepath.Separator)) {
		return ""
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var hits []string
	for i, ln := range lines {
		if structuralLineRe.MatchString(ln) {
			trimmed := strings.TrimSpace(ln)
			if len(trimmed) > 120 {
				trimmed = trimmed[:120] + "..."
			}
			hits = append(hits, fmt.Sprintf("L%d: %s", i+1, trimmed))
			if len(hits) >= 35 {
				break
			}
		}
	}
	if len(hits) == 0 {
		return ""
	}
	return fmt.Sprintf("\nStructural line map of %s:\n%s", targetFile, strings.Join(hits, "\n"))
}

func planCoderJobs(ctx context.Context, client *http.Client, upstream, apiKey, model, workDir, prompt, fileListHint string, enablePlanner bool, plannerStyle string, maxAttempts int, plannerMaxTokens int, repPenalty, presPenalty float64) ([]JobTask, string) {
	targetFile := detectTargetFileFromPrompt(prompt)
	fallback := buildFallbackCoderJobs(prompt, maxAttempts)
	if !enablePlanner {
		return fallback, "planner disabled"
	}
	timeout := 600 * time.Second
	plannerClient := &http.Client{Transport: client.Transport, Timeout: timeout}
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	structMap := scanStructuralLines(workDir, targetFile)
	plannerSys := fmt.Sprintf("Do not read files or overthink. Output ONLY a raw JSON array of subtasks. Fields: id, title, target_file, line_hint, instructions, must_contain (string array), mode (\"edit\" or \"read\"), require_edit (bool). No markdown prose.\n%s\n\nDecomposition Rules:\n%s", structMap, plannerStyle)
	reqBody, _ := json.Marshal(map[string]interface{}{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": plannerSys},
			{"role": "user", "content": prompt + fileListHint},
		},
		"max_tokens":         plannerMaxTokens,
		"temperature":        0.15,
		"presence_penalty":   presPenalty,
		"repetition_penalty": repPenalty,
		"stream":             false,
	})

	req, err := http.NewRequestWithContext(pctx, http.MethodPost, upstream, bytes.NewReader(reqBody))
	if err != nil {
		return fallback, "fallback: planner request build failed"
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := plannerClient.Do(req)
	if err != nil {
		return fallback, fmt.Sprintf("fallback: planner request failed (%v)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fallback, fmt.Sprintf("fallback: planner HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return fallback, fmt.Sprintf("fallback: planner read failed (%v)", err)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(raw, &parsed) != nil || len(parsed.Choices) == 0 {
		return fallback, "fallback: invalid planner response JSON"
	}
	content := stripThinkBlocks(parsed.Choices[0].Message.Content)
	content = strings.ReplaceAll(content, "```json", "")
	content = strings.ReplaceAll(content, "```", "")
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "{") {
		var wrapper map[string]json.RawMessage
		if json.Unmarshal([]byte(trimmed), &wrapper) == nil {
			for _, k := range []string{"tasks", "jobs", "subtasks", "steps"} {
				if rawArr, ok := wrapper[k]; ok {
					trimmed = string(rawArr)
					break
				}
			}
		}
	}
	start := strings.IndexByte(trimmed, '[')
	if start < 0 {
		return fallback, fmt.Sprintf("fallback: planner output missing JSON array (%s)", truncateRunes(trimmed, 80))
	}
	var rawItems []struct {
		ID           json.RawMessage `json:"id"`
		Title        string          `json:"title"`
		TargetFile   string          `json:"target_file"`
		LineHint     string          `json:"line_hint"`
		Instructions string          `json:"instructions"`
		MustContain  json.RawMessage `json:"must_contain"`
		Mode         string          `json:"mode"`
		RequireEdit  *bool           `json:"require_edit"`
	}
	rawJSON := strings.ReplaceAll(trimmed[start:], "\\'", "'")
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	if err := dec.Decode(&rawItems); err != nil || len(rawItems) == 0 {
		return fallback, fmt.Sprintf("fallback: planner JSON parse failed (%v | %s)", err, truncateRunes(trimmed[start:], 80))
	}
	jobs := make([]JobTask, 0, len(rawItems))
	for _, it := range rawItems {
		reqEdit := true
		if it.RequireEdit != nil {
			reqEdit = *it.RequireEdit
		}
		mode := strings.ToLower(strings.TrimSpace(it.Mode))
		if mode == "read" || mode == "inspect" || mode == "verify" {
			mode = "read"
			reqEdit = false
		} else if mode == "edit" {
			reqEdit = true
		} else if reqEdit {
			mode = "edit"
		} else {
			mode = "read"
		}
		var mc []string
		if len(it.MustContain) > 0 && string(it.MustContain) != "null" {
			if json.Unmarshal(it.MustContain, &mc) != nil {
				var single string
				if json.Unmarshal(it.MustContain, &single) == nil && strings.TrimSpace(single) != "" {
					mc = []string{single}
				}
			}
		}
		jobs = append(jobs, JobTask{
			ID:           strings.Trim(strings.TrimSpace(string(it.ID)), "\""),
			Title:        it.Title,
			TargetFile:   it.TargetFile,
			LineHint:     it.LineHint,
			Instructions: it.Instructions,
			MustContain:  mc,
			Mode:         mode,
			RequireEdit:  reqEdit,
		})
	}
	if len(jobs) > 20 {
		jobs = jobs[:20]
	}
	for i := range jobs {
		if strings.TrimSpace(jobs[i].ID) == "" {
			jobs[i].ID = fmt.Sprintf("job-%d", i+1)
		}
		if strings.TrimSpace(jobs[i].Title) == "" {
			jobs[i].Title = fmt.Sprintf("Step %d", i+1)
		}
		if jobs[i].MaxAttempts <= 0 {
			jobs[i].MaxAttempts = maxAttempts
		}
		jobs[i].Attempts = 0
		jobs[i].Status = "queued"
		jobs[i].LastError = ""
		jobs[i].Summary = ""
	}
	return jobs, ""
}

func fileSHA256(fullPath string) string {
	b, err := os.ReadFile(fullPath)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var thinkCodeBlockRe = regexp.MustCompile("(?s)```.*?```")

func stripThinkMarkup(s string) string {
	cleaned := thinkCodeBlockRe.ReplaceAllString(s, "")
	lines := strings.Split(cleaned, "\n")
	kept := make([]string, 0, len(lines))
	for _, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "<") {
			continue
		}
		kept = append(kept, ln)
	}
	return strings.Join(kept, "\n")
}

func hasRepeatedSubstring(s string, windowLen, minRepeats int) bool {
	if len(s) < windowLen*minRepeats {
		return false
	}
	sub := s[len(s)-windowLen:]
	return strings.Count(s, sub) >= minRepeats
}

var (
	htmlScriptOpenRe  = regexp.MustCompile(`(?i)<script\b[^>]*>`)
	htmlScriptCloseRe = regexp.MustCompile(`(?i)</script\s*>`)
	htmlIDAttrRe      = regexp.MustCompile(`(?i)\bid\s*=\s*"([^"]+)"`)
)

func verifyJobTask(workDir string, task JobTask, beforeHash string) string {
	if strings.TrimSpace(task.TargetFile) == "" {
		if task.RequireEdit && task.Mode != "read" {
			return "target file was not modified"
		}
		return ""
	}
	cleanWD := filepath.Clean(workDir)
	full := filepath.Clean(filepath.Join(workDir, task.TargetFile))
	lowWD := strings.ToLower(cleanWD)
	lowFull := strings.ToLower(full)
	if lowFull != lowWD && !strings.HasPrefix(lowFull, lowWD+string(filepath.Separator)) {
		return fmt.Sprintf("target file escapes workspace: %s", task.TargetFile)
	}

	afterHash := fileSHA256(full)
	if task.RequireEdit && task.Mode != "read" && afterHash == beforeHash {
		return fmt.Sprintf("0 edits applied to %s (stopped after reading)", task.TargetFile)
	}

	rawBytes, err := os.ReadFile(full)
	if err != nil {
		if task.RequireEdit && task.Mode != "read" {
			return fmt.Sprintf("cannot read %s: %v", task.TargetFile, err)
		}
		return ""
	}
	text := string(rawBytes)
	for _, tok := range task.MustContain {
		if task.RequireEdit && task.Mode != "read" && tok != "" && !strings.Contains(text, tok) {
			return fmt.Sprintf("missing required token %q in %s", tok, task.TargetFile)
		}
	}

	ext := strings.ToLower(filepath.Ext(full))
	if ext == ".html" {
		opens := len(htmlScriptOpenRe.FindAllStringIndex(text, -1))
		closes := len(htmlScriptCloseRe.FindAllStringIndex(text, -1))
		if opens != closes {
			return fmt.Sprintf("unbalanced <script> tags in %s (%d open, %d close)", task.TargetFile, opens, closes)
		}
		seen := map[string]bool{}
		for _, m := range htmlIDAttrRe.FindAllStringSubmatch(text, -1) {
			id := m[1]
			if seen[id] {
				return fmt.Sprintf("duplicate id=%q in %s", id, task.TargetFile)
			}
			seen[id] = true
		}
	} else if ext == ".go" {
		fset := token.NewFileSet()
		if _, err := parser.ParseFile(fset, full, rawBytes, parser.SkipObjectResolution); err != nil {
			return fmt.Sprintf("go syntax error in %s: %v", task.TargetFile, err)
		}
	}
	return ""
}
func (s *ProxyServer) execCoderTool(ctx context.Context, workDir, name, rawArgs string) (string, string, bool) {
	out, diff, _, ok := s.execCoderToolWithMedia(ctx, workDir, name, rawArgs)
	return out, diff, ok
}
func (s *ProxyServer) execCoderToolWithMedia(ctx context.Context, workDir, name, rawArgs string) (string, string, string, bool) {
	var args map[string]interface{}
	trimmedArgs := strings.TrimSpace(rawArgs)
	if strings.HasPrefix(trimmedArgs, "\"") {
		var inner string
		if json.Unmarshal([]byte(trimmedArgs), &inner) == nil {
			trimmedArgs = inner
		}
	}
	if err := json.Unmarshal([]byte(RepairJSONString(trimmedArgs)), &args); err != nil {
		return fmt.Sprintf("Error: invalid JSON tool arguments (%v). Ensure valid JSON with escaped newlines/quotes.", err), "", "", false
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	var leakedParams map[string]string
	for k, v := range args {
		sv, ok := v.(string)
		if !ok || !strings.Contains(sv, "</parameter>") {
			continue
		}
		prefix, rest, _ := strings.Cut(sv, "</parameter>")
		args[k] = prefix
		for _, m := range coderXMLParamRe.FindAllStringSubmatch(rest, -1) {
			if len(m) == 3 {
				if leakedParams == nil {
					leakedParams = map[string]string{}
				}
				if pk := strings.TrimSpace(m[1]); pk != "" {
					leakedParams[pk] = m[2]
				}
			}
		}
	}
	for pk, pv := range leakedParams {
		if cur, exists := args[pk]; !exists || strings.TrimSpace(fmt.Sprintf("%v", cur)) == "" {
			args[pk] = pv
		}
	}
	getStr := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok && v != nil {
				return strings.TrimSpace(fmt.Sprintf("%v", v))
			}
		}
		return ""
	}
	getRawStr := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok && v != nil {
				return fmt.Sprintf("%v", v)
			}
		}
		return ""
	}
	getInt := func(def int, keys ...string) int {
		for _, k := range keys {
			if v, ok := args[k]; ok && v != nil {
				switch n := v.(type) {
				case float64:
					return int(n)
				case string:
					if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
						return parsed
					}
				}
			}
		}
		return def
	}
	hasInt := func(keys ...string) (int, bool) {
		for _, k := range keys {
			if v, ok := args[k]; ok && v != nil {
				switch n := v.(type) {
				case float64:
					return int(n), true
				case string:
					if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
						return parsed, true
					}
				}
			}
		}
		return 0, false
	}
	resolveSafe := func(rel string) (string, error) {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			return "", fmt.Errorf("empty path")
		}
		full := rel
		if !filepath.IsAbs(full) {
			full = filepath.Join(workDir, rel)
		}
		cleanWD := filepath.Clean(workDir)
		full = filepath.Clean(full)
		lowWD := strings.ToLower(cleanWD)
		lowFull := strings.ToLower(full)
		if lowFull != lowWD && !strings.HasPrefix(lowFull, lowWD+string(filepath.Separator)) {
			return "", fmt.Errorf("path escapes workspace: %s", rel)
		}
		return full, nil
	}
	switch name {
	case "scan_file":
		p := getStr("path", "file_path", "filePath")
		q := getStr("query", "pattern")
		full, err := resolveSafe(p)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		rawBytes, err := os.ReadFile(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		lines := strings.Split(strings.ReplaceAll(string(rawBytes), "\r\n", "\n"), "\n")
		re, reErr := regexp.Compile("(?i)" + q)
		terms := strings.Split(strings.ToLower(q), "|")
		var hits []string
		truncated := false
		for idx, ln := range lines {
			matched := q == ""
			if !matched {
				if reErr == nil {
					matched = re.MatchString(ln)
				} else {
					low := strings.ToLower(ln)
					for _, t := range terms {
						if t = strings.TrimSpace(t); t != "" && strings.Contains(low, t) {
							matched = true
							break
						}
					}
				}
			}
			if matched {
				if len(hits) >= 40 {
					truncated = true
					break
				}
				hits = append(hits, fmt.Sprintf("L%d: %s", idx+1, strings.TrimSpace(ln)))
			}
		}
		if len(hits) == 0 {
			return fmt.Sprintf("No matches for %q in %s (Total: %d lines).", q, filepath.Base(full), len(lines)), "", "", true
		}
		out := fmt.Sprintf("Found %d match(es) in %s (Total: %d lines):\n%s",
			len(hits), filepath.Base(full), len(lines), strings.Join(hits, "\n"))
		if truncated {
			out += "\n... (truncated at 40 matches; narrow pattern)"
		}
		return out, "", "", true
	case "read_lines":
		p := getStr("path", "file_path", "filePath")
		start := getInt(1, "start_line", "offset", "start")
		end := start + 120
		if v, ok := hasInt("end_line", "end"); ok {
			end = v
			if end < start {
				if end <= 0 {
					end = start + 120
				} else {
					start, end = end, start
				}
			}
		} else if lim, ok := hasInt("limit"); ok && lim > 0 {
			end = start + lim - 1
		}
		if end-start > 160 {
			end = start + 160
		}
		full, err := resolveSafe(p)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		rawBytes, err := os.ReadFile(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		lines := strings.Split(strings.ReplaceAll(string(rawBytes), "\r\n", "\n"), "\n")
		total := len(lines)
		if start < 1 {
			start = 1
		}
		if start > total {
			return fmt.Sprintf("Error: start_line %d exceeds total lines (%d) in %s", start, total, p), "", "", false
		}
		if end > total {
			end = total
		}
		var sb strings.Builder
		for ln := start; ln <= end; ln++ {
			fmt.Fprintf(&sb, "L%d: %s\n", ln, lines[ln-1])
		}
		rem := total - end
		fmt.Fprintf(&sb, "[File stats: %s | Total: %d lines (%d bytes) | Showing L%d–L%d | Remaining: %d lines]",
			filepath.Base(full), total, len(rawBytes), start, end, rem)
		return sb.String(), "", "", true
	case "replace_lines":
		p := getStr("path", "file_path", "filePath")
		start := getInt(0, "start_line", "start")
		end := getInt(0, "end_line", "end")
		oldText := getRawStr("old_text", "oldString", "search")
		newText := getRawStr("new_text", "newString", "replace")
		full, err := resolveSafe(p)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		info, err := os.Stat(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		rawBytes, err := os.ReadFile(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		crlf := bytes.Contains(rawBytes, []byte("\r\n"))
		content := strings.ReplaceAll(string(rawBytes), "\r\n", "\n")
		lines := strings.Split(content, "\n")
		newNorm := strings.ReplaceAll(newText, "\r\n", "\n")
		var oldNorm, updated, summaryMsg string
		if start < 1 || end < start || end > len(lines) {
			if strings.TrimSpace(oldText) != "" {
				oldNorm = strings.ReplaceAll(oldText, "\r\n", "\n")
				var tier, matchErr string
				updated, oldNorm, tier, matchErr = fuzzyReplaceBlock(content, oldNorm, newNorm)
				if matchErr != "" {
					return fmt.Sprintf("Error: invalid line range %d..%d for %s (total %d lines) and %s", start, end, p, len(lines), matchErr), "", "", false
				}
				summaryMsg = fmt.Sprintf("Replaced block in %s via %s fallback.", p, tier)
			} else {
				return fmt.Sprintf("Error: invalid line range %d..%d for %s (total %d lines).", start, end, p, len(lines)), "", "", false
			}
		} else {
			oldNorm = strings.Join(lines[start-1:end], "\n")
			var repl []string
			if newNorm != "" {
				repl = strings.Split(newNorm, "\n")
			}
			updatedLines := append(append([]string{}, lines[:start-1]...), repl...)
			updatedLines = append(updatedLines, lines[end:]...)
			updated = strings.Join(updatedLines, "\n")
			summaryMsg = fmt.Sprintf("Replaced lines L%d–L%d in %s.", start, end, p)
		}
		if crlf {
			updated = strings.ReplaceAll(updated, "\n", "\r\n")
		}
		s.pm.SnapshotFileForEdit(full)
		if err := os.WriteFile(full, []byte(updated), info.Mode().Perm()); err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		lintNote := verifyEditedFile(full, []byte(updated))
		return summaryMsg + lintNote, buildMiniDiff(p, oldNorm, newNorm), "", true
	case "patch_file":
		p := getStr("path", "file_path", "filePath")
		oldText := getRawStr("old_text", "oldString", "search")
		newText := getRawStr("new_text", "newString", "replace")
		full, err := resolveSafe(p)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		info, err := os.Stat(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		rawBytes, err := os.ReadFile(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		crlf := bytes.Contains(rawBytes, []byte("\r\n"))
		content := strings.ReplaceAll(string(rawBytes), "\r\n", "\n")
		oldNorm := strings.ReplaceAll(oldText, "\r\n", "\n")
		newNorm := strings.ReplaceAll(newText, "\r\n", "\n")
		if strippedOld := stripCoderLinePrefixes(oldNorm); strippedOld != oldNorm && strippedOld != "" {
			oldNorm = strippedOld
			newNorm = stripCoderLinePrefixes(newNorm)
		}
		updated, matchedOld, tier, matchErr := fuzzyReplaceBlock(content, oldNorm, newNorm)
		if matchErr != "" {
			return fmt.Sprintf("Error: %s (%s). Call read_lines around the target lines and include 2–3 surrounding lines.", matchErr, p), "", "", false
		}
		if crlf {
			updated = strings.ReplaceAll(updated, "\n", "\r\n")
		}
		s.pm.SnapshotFileForEdit(full)
		if err := os.WriteFile(full, []byte(updated), info.Mode().Perm()); err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		lintNote := verifyEditedFile(full, []byte(updated))
		diff := buildMiniDiff(p, matchedOld, newNorm)
		return fmt.Sprintf("Patched %s successfully (match: %s).", p, tier) + lintNote, diff, "", true
	case "map_symbols":
		p := getStr("path", "file_path", "filePath")
		full, err := resolveSafe(p)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		rawBytes, err := os.ReadFile(full)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		out, err := mapFileSymbols(full, rawBytes)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		return out, "", "", true
	case "who_calls_this":
		sym := getStr("symbol", "name", "query")
		out, err := findSymbolCallers(workDir, sym)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		return out, "", "", true
	case "snap_ui":
		tab := getStr("tab")
		rawURL := getStr("url")
		shotURL, dataURL, err := captureUIScreenshot(ctx, tab, rawURL)
		if err != nil {
			return "Error: " + err.Error(), "", "", false
		}
		msg := fmt.Sprintf("Captured UI screenshot of %s (%d KB data URL, max 896px). Inspect attached image.", shotURL, len(dataURL)/1024)
		return msg, "", dataURL, true
	case "batch_ops":
		return s.execBatchOps(ctx, workDir, rawArgs)
	case "run_cmd":
		cmdStr := getStr("command", "cmd")
		if cmdStr == "" {
			return "Error: empty command", "", "", false
		}
		if coderTaskModeFromContext(ctx) == "read" {
			if token, blocked := detectReadOnlyCmdViolation(cmdStr); blocked {
				return fmt.Sprintf("Error: run_cmd blocked in read-only mode (task.Mode==\"read\"): disallowed write/redirect (%s).", token), "", "", false
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			normCmd := normalizePowerShellCmd(cmdStr)
			cmd = exec.CommandContext(cctx, "powershell", "-NoProfile", "-Command", normCmd)
		} else {
			cmd = exec.CommandContext(cctx, "sh", "-c", cmdStr)
		}
		cmd.Dir = workDir
		out, err := cmd.CombinedOutput()
		res := strings.TrimSpace(string(out))
		if len(res) > 4800 {
			res = res[:2800] + "\n...[truncated]...\n" + res[len(res)-1600:]
		}
		if err != nil {
			return fmt.Sprintf("Exit error (%v):\n%s", err, res), "", "", false
		}
		if res == "" {
			res = "(ok, no output)"
		}
		return res, "", "", true
	}
	return "Error: unknown tool " + name, "", "", false
}

func verifyEditedFile(full string, data []byte) string {
	switch strings.ToLower(filepath.Ext(full)) {
	case ".go":
		fset := token.NewFileSet()
		if _, err := parser.ParseFile(fset, full, data, parser.AllErrors); err != nil {
			return "\n[verify_edit ERROR] " + err.Error()
		}
		return "\n[verify_edit OK] valid Go syntax"
	case ".json":
		var tmp any
		if err := json.Unmarshal(data, &tmp); err != nil {
			return "\n[verify_edit JSON ERROR] " + err.Error()
		}
		return "\n[verify_edit OK] valid JSON"
	default:
		return ""
	}
}

func fuzzyReplaceBlock(content, oldNorm, newNorm string) (updated, matchedOld, tier, errMsg string) {
	if strings.TrimSpace(oldNorm) == "" {
		return "", "", "", "old_text is empty"
	}
	// Tier 1: exact substring match
	if cnt := strings.Count(content, oldNorm); cnt == 1 {
		return strings.Replace(content, oldNorm, newNorm, 1), oldNorm, "exact", ""
	} else if cnt > 1 {
		return "", "", "", fmt.Sprintf("old_text matched %d locations verbatim", cnt)
	}

	cLines := strings.Split(content, "\n")
	oLines := strings.Split(oldNorm, "\n")
	nLines := []string{}
	if newNorm != "" {
		nLines = strings.Split(newNorm, "\n")
	}

	// Tier 2: indentation / trailing-whitespace normalized match
	norm := func(s string) string { return strings.TrimSpace(s) }
	oNorm := make([]string, len(oLines))
	for i, ln := range oLines {
		oNorm[i] = norm(ln)
	}
	type span struct{ start, end int }
	var wsHits []span
	for i := 0; i <= len(cLines)-len(oNorm); i++ {
		ok := true
		for k := 0; k < len(oNorm); k++ {
			if norm(cLines[i+k]) != oNorm[k] {
				ok = false
				break
			}
		}
		if ok {
			wsHits = append(wsHits, span{start: i, end: i + len(oNorm) - 1})
		}
	}
	if len(wsHits) == 1 {
		h := wsHits[0]
		matchedOld = strings.Join(cLines[h.start:h.end+1], "\n")
		out := append(append([]string{}, cLines[:h.start]...), nLines...)
		out = append(out, cLines[h.end+1:]...)
		return strings.Join(out, "\n"), matchedOld, "ws-normalized", ""
	} else if len(wsHits) > 1 {
		var locs []string
		for _, h := range wsHits {
			locs = append(locs, fmt.Sprintf("L%d..L%d", h.start+1, h.end+1))
			if len(locs) >= 5 {
				break
			}
		}
		return "", "", "", fmt.Sprintf("old_text matched %d locations after whitespace normalization (%s)", len(wsHits), strings.Join(locs, ", "))
	}

	// Tier 3: trimmed line-anchor match (first + last non-empty lines + ordered interior check)
	var anchors []string
	for _, ln := range oNorm {
		if ln != "" {
			anchors = append(anchors, ln)
		}
	}
	if len(anchors) >= 2 {
		firstA, lastA := anchors[0], anchors[len(anchors)-1]
		interior := anchors[1 : len(anchors)-1]
		maxSpan := len(oLines) + 12
		if maxSpan < 16 {
			maxSpan = 16
		}
		var anchorHits []span
		for i := 0; i < len(cLines); i++ {
			if norm(cLines[i]) != firstA {
				continue
			}
			lim := i + maxSpan
			if lim >= len(cLines) {
				lim = len(cLines) - 1
			}
			for j := i + 1; j <= lim; j++ {
				if norm(cLines[j]) != lastA {
					continue
				}
				if len(interior) == 0 {
					if j-i <= 6 {
						anchorHits = append(anchorHits, span{start: i, end: j})
					}
					break
				}
				pos := i + 1
				matched := 0
				for _, want := range interior {
					for p := pos; p < j; p++ {
						if norm(cLines[p]) == want {
							matched++
							pos = p + 1
							break
						}
					}
				}
				if matched*10 >= len(interior)*6 {
					anchorHits = append(anchorHits, span{start: i, end: j})
					break
				}
			}
		}
		if len(anchorHits) == 1 {
			h := anchorHits[0]
			matchedOld = strings.Join(cLines[h.start:h.end+1], "\n")
			out := append(append([]string{}, cLines[:h.start]...), nLines...)
			out = append(out, cLines[h.end+1:]...)
			return strings.Join(out, "\n"), matchedOld, "line-anchor", ""
		} else if len(anchorHits) > 1 {
			var locs []string
			for _, h := range anchorHits {
				locs = append(locs, fmt.Sprintf("L%d..L%d", h.start+1, h.end+1))
				if len(locs) >= 5 {
					break
				}
			}
			return "", "", "", fmt.Sprintf("old_text matched %d ambiguous line-anchor spans (%s)", len(anchorHits), strings.Join(locs, ", "))
		}
	}

	return "", "", "", "old_text not found (tried exact, whitespace-normalized, and line-anchor match)"
}

var (
	symJSRe   = regexp.MustCompile(`(?m)^\s*(?:export\s+)?(?:async\s+)?(?:function|class)\s+([A-Za-z0-9_$]+)|^\s*(?:const|let|var)\s+([A-Za-z0-9_$]+)\s*=\s*(?:async\s*)?(?:\([^)]*\)|[A-Za-z0-9_$]+)\s*=>`)
	symPyRe   = regexp.MustCompile(`(?m)^\s*(?:def|class)\s+([A-Za-z0-9_]+)`)
	symHTMLRe = regexp.MustCompile(`(?i)\bid\s*=\s*"([^"]+)"|<(?:script|section|header|footer|details)\b[^>]*>`)
	symCSSRe  = regexp.MustCompile(`(?m)^([#.@A-Za-z][^{}\n]{1,60})\s*\{`)
)

func mapFileSymbols(full string, data []byte) (string, error) {
	const maxEntries = 45
	ext := strings.ToLower(filepath.Ext(full))
	var entries []string
	truncated := false
	add := func(s string) {
		if len(entries) >= maxEntries {
			truncated = true
			return
		}
		entries = append(entries, s)
	}
	if ext == ".go" {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, full, data, parser.SkipObjectResolution)
		if err != nil {
			return "", fmt.Errorf("go parse error: %v", err)
		}
		recvName := func(expr ast.Expr) string {
			switch t := expr.(type) {
			case *ast.StarExpr:
				if id, ok := t.X.(*ast.Ident); ok {
					return "*" + id.Name
				}
			case *ast.Ident:
				return t.Name
			}
			return ""
		}
		for _, decl := range af.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				sLine := fset.Position(d.Pos()).Line
				eLine := fset.Position(d.End()).Line
				if d.Recv != nil && len(d.Recv.List) > 0 {
					add(fmt.Sprintf("func (%s) %s -> L%d..L%d", recvName(d.Recv.List[0].Type), d.Name.Name, sLine, eLine))
				} else {
					add(fmt.Sprintf("func %s -> L%d..L%d", d.Name.Name, sLine, eLine))
				}
			case *ast.GenDecl:
				if d.Tok != token.TYPE {
					continue
				}
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					kind := "type"
					switch ts.Type.(type) {
					case *ast.StructType:
						kind = "struct"
					case *ast.InterfaceType:
						kind = "interface"
					}
					add(fmt.Sprintf("type %s %s -> L%d..L%d", ts.Name.Name, kind, fset.Position(ts.Pos()).Line, fset.Position(ts.End()).Line))
				}
			}
		}
	} else {
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		var re *regexp.Regexp
		switch ext {
		case ".js", ".ts", ".jsx", ".tsx":
			re = symJSRe
		case ".py":
			re = symPyRe
		case ".html", ".htm":
			re = symHTMLRe
		case ".css":
			re = symCSSRe
		default:
			re = symJSRe
		}
		for i, ln := range lines {
			if re.MatchString(ln) {
				t := strings.TrimSpace(ln)
				if len(t) > 90 {
					t = t[:90] + "..."
				}
				add(fmt.Sprintf("%s -> L%d", t, i+1))
			}
		}
	}
	if len(entries) == 0 {
		return fmt.Sprintf("No symbols found in %s.", filepath.Base(full)), nil
	}
	out := fmt.Sprintf("Symbols in %s (%d shown):\n%s", filepath.Base(full), len(entries), strings.Join(entries, "\n"))
	if truncated {
		out += "\n... (truncated at 45 symbols)"
	}
	return out, nil
}

func findSymbolCallers(workDir, symbol string) (string, error) {
	symbol = strings.TrimSpace(symbol)
	if symbol == "" {
		return "", fmt.Errorf("empty symbol")
	}
	re, reErr := regexp.Compile(`\b` + regexp.QuoteMeta(symbol) + `\b`)
	allowedExt := map[string]bool{
		".go": true, ".js": true, ".ts": true, ".jsx": true, ".tsx": true,
		".py": true, ".html": true, ".htm": true, ".css": true, ".cs": true,
		".sh": true, ".ps1": true, ".bat": true,
	}
	skipDir := map[string]bool{
		"node_modules": true, "vendor": true, "dist": true,
		"build": true, "bin": true, ".paged_proxy_undo": true,
	}
	var hits []string
	truncated := false
	err := filepath.WalkDir(workDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != workDir && (strings.HasPrefix(name, ".") || skipDir[name]) {
				return filepath.SkipDir
			}
			return nil
		}
		if !allowedExt[strings.ToLower(filepath.Ext(name))] {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(workDir, path)
		rel = filepath.ToSlash(rel)
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for i, ln := range lines {
			matched := false
			if reErr == nil {
				matched = re.MatchString(ln)
			} else {
				matched = strings.Contains(ln, symbol)
			}
			if matched {
				if len(hits) >= 25 {
					truncated = true
					return fs.SkipAll
				}
				t := strings.TrimSpace(ln)
				if len(t) > 110 {
					t = t[:110] + "..."
				}
				hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, i+1, t))
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return fmt.Sprintf("No call sites found for %q.", symbol), nil
	}
	out := fmt.Sprintf("Call sites for %q (%d shown):\n%s", symbol, len(hits), strings.Join(hits, "\n"))
	if truncated {
		out += "\n... (truncated at 25 matches)"
	}
	return out, nil
}

func captureUIScreenshot(ctx context.Context, tab, rawURL string) (string, string, error) {
	targetURL := strings.TrimSpace(rawURL)
	if targetURL == "" {
		targetURL = "http://127.0.0.1:8080"
	}
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		return "", "", fmt.Errorf("url must start with http:// or https://")
	}
	if t := strings.TrimSpace(tab); t != "" && !strings.Contains(targetURL, "#") {
		targetURL += "#" + t
	}
	var candidates []string
	if runtime.GOOS == "windows" {
		candidates = []string{
			"msedge", "msedge.exe", "chrome", "chrome.exe",
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		}
	} else {
		candidates = []string{"chromium", "chromium-browser", "google-chrome", "microsoft-edge"}
	}
	browserPath := ""
	for _, c := range candidates {
		if filepath.IsAbs(c) {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				browserPath = c
				break
			}
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			browserPath = p
			break
		}
	}
	if browserPath == "" {
		return "", "", fmt.Errorf("no headless browser (msedge/chrome/chromium) found")
	}
	tmp, err := os.CreateTemp("", "snap_ui_*.png")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, browserPath, "--headless", "--disable-gpu", "--window-size=1280,820", "--screenshot="+tmpPath, targetURL)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("headless screenshot failed: %v (%s)", err, truncateRunes(strings.TrimSpace(string(out)), 200))
	}
	imgBytes, err := os.ReadFile(tmpPath)
	if err != nil || len(imgBytes) == 0 {
		return "", "", fmt.Errorf("screenshot output missing or empty")
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	return targetURL, DownscaleDataURL(dataURL, 896), nil
}
func buildMiniDiff(path, oldText, newText string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", path, path)
	for _, ln := range strings.Split(oldText, "\n") {
		sb.WriteString("- " + ln + "\n")
	}
	for _, ln := range strings.Split(newText, "\n") {
		sb.WriteString("+ " + ln + "\n")
	}
	res := sb.String()
	if len(res) > 1600 {
		res = res[:1600] + "\n..."
	}
	return res
}
func summarizeCoderOutput(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 {
		return ""
	}
	last := lines[len(lines)-1]
	if strings.HasPrefix(last, "[File stats:") {
		return last
	}
	first := lines[0]
	if len(first) > 120 {
		first = first[:120] + "..."
	}
	return first
}
func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

var coderLinePrefixRe = regexp.MustCompile(`(?m)^L\d+:\s?`)
var coderXMLParamRe = regexp.MustCompile(`(?s)<parameter=([A-Za-z0-9_]+)>(.*?)</parameter>`)

func stripCoderLinePrefixes(s string) string {
	return coderLinePrefixRe.ReplaceAllString(s, "")
}
func stripThinkBlocks(s string) string {
	for {
		i := strings.Index(s, "<think>")
		if i < 0 {
			return strings.TrimSpace(s)
		}
		j := strings.Index(s[i:], "</think>")
		if j < 0 {
			return strings.TrimSpace(s[:i])
		}
		s = s[:i] + s[i+j+len("</think>"):]
	}
}
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
func coderMsgChars(m map[string]interface{}) int {
	n := len(extractText(m["content"])) + 48
	if tcs, ok := m["tool_calls"]; ok {
		if b, err := json.Marshal(tcs); err == nil {
			n += len(b)
		}
	}
	return n
}
func trimCoderMessages(msgs []map[string]interface{}, maxChars int) ([]map[string]interface{}, bool) {
	total := func() int {
		s := 0
		for _, m := range msgs {
			s += coderMsgChars(m)
		}
		return s
	}
	trimmed := false
	for i := 2; i < len(msgs)-2 && total() > maxChars; i++ {
		if msgs[i]["role"] != "tool" {
			continue
		}
		body, ok := msgs[i]["content"].(string)
		if !ok {
			continue
		}
		if idx := strings.LastIndex(body, "[File stats:"); idx >= 0 {
			header := strings.TrimSpace(body[idx:])
			if nl := strings.IndexByte(header, '\n'); nl >= 0 {
				header = strings.TrimSpace(header[:nl])
			}
			if body != header {
				msgs[i]["content"] = header
				trimmed = true
			}
		}
	}
	for len(msgs) > 4 && total() > maxChars {
		dropEnd := 3
		if msgs[2]["role"] == "assistant" {
			for dropEnd < len(msgs)-2 && msgs[dropEnd]["role"] == "tool" {
				dropEnd++
			}
		}
		if dropEnd >= len(msgs)-1 {
			break
		}
		msgs = append(msgs[:2], msgs[dropEnd:]...)
		trimmed = true
	}
	return msgs, trimmed
}

type coderInspireMsg struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type coderAttachedFile struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

type coderInspireReq struct {
	Repo           string              `json:"repo"`
	Model          string              `json:"model"`
	TargetNode     string              `json:"target_node"`
	Purpose        string              `json:"purpose"`
	LastRunSummary string              `json:"last_run_summary"`
	Messages       []coderInspireMsg   `json:"messages"`
	SystemPrompt   string              `json:"system_prompt,omitempty"`
	Temperature    *float64            `json:"temperature,omitempty"`
	ImageDataURL   string              `json:"image_data_url,omitempty"`
	AttachedFiles  []coderAttachedFile `json:"attached_files,omitempty"`
}

var (
	masterPromptTagRe = regexp.MustCompile(`(?is)<master_prompt>\s*(.*?)\s*</master_prompt>`)
	configPatchTagRe  = regexp.MustCompile(`(?is)<config_patch>\s*(.*?)\s*</config_patch>`)
)

func (s *ProxyServer) handleCoderInspire(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req coderInspireReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = "bonsai"
	}
	targetNode := strings.TrimSpace(req.TargetNode)
	if targetNode == "" {
		targetNode = "local"
	}
	cfg := s.cfgStore.Get()
	if !strings.EqualFold(targetNode, "local") && (strings.HasPrefix(targetNode, "http://") || strings.HasPrefix(targetNode, "https://")) {
		peerURL := strings.TrimRight(targetNode, "/")
		fwdReq := req
		fwdReq.TargetNode = "local"
		fwdBody, _ := json.Marshal(fwdReq)
		timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = 180 * time.Second
		}
		client := &http.Client{Timeout: timeout}
		httpReq, reqErr := http.NewRequestWithContext(r.Context(), http.MethodPost, peerURL+"/v1/coder/inspire", bytes.NewReader(fwdBody))
		if reqErr != nil {
			http.Error(w, reqErr.Error(), http.StatusInternalServerError)
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if tok := strings.TrimSpace(cfg.TurtleNetToken); tok != "" {
			httpReq.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, doErr := client.Do(httpReq)
		if doErr != nil {
			http.Error(w, "remote peer error: "+doErr.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}
	routeKey := req.Model
	if targetNode != "local" {
		routeKey = targetNode
	}
	beURL, _, apiKey, _, _ := s.resolveRoute(cfg, routeKey)
	upstream := beURL + "/v1/chat/completions"

	if err := s.wd.EnsureAwake(r.Context()); err != nil {
		http.Error(w, "wake failed: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	s.activeMode.Store("architect")
	s.setPhase("Inspiring", req.Model, beURL, 0)
	s.coderQueueDepth.Store(1)
	defer func() {
		s.coderQueueDepth.Store(0)
		s.activeMode.Store("idle")
		s.setPhase("Idle", req.Model, beURL, 0)
	}()

	purpose := strings.ToLower(strings.TrimSpace(req.Purpose))
	var sysPrompt string
	if purpose == "self_tune" {
		sanitized := cfg
		if sanitized.Security.TOTPSecret != "" {
			sanitized.Security.TOTPSecret = "[CONFIGURED]"
		}
		cfgJSON, _ := json.MarshalIndent(sanitized, "", "  ")
		sysPrompt = "You are Page 🐢, a self-tuning config advisor for paged_proxy. Keep <think> brief (under 150 words) and reply directly. Diagnose the user's issue and output a concise explanation plus a minimal partial JSON config patch wrapped strictly in <config_patch>{...}</config_patch> tags.\n\nCurrent config JSON:\n" + string(cfgJSON)
		if sSum := strings.TrimSpace(req.LastRunSummary); sSum != "" {
			sysPrompt += "\n\nLast coder run summary:\n" + sSum
		}
	} else {
		var ctxBuf strings.Builder
		ctxBuf.WriteString("You are Page 🐢, a Prompt Architect. Turn the user request into ONE clear, complete <master_prompt>...</master_prompt> specification (list all relevant files, exact checks/edits, and leave verify_edit empty on read-only audit tasks) so the Job Planner can split it into atomic subtasks. Keep <think> under 150 words and reply directly.")
		if strings.TrimSpace(req.Repo) != "" {
			if workDir, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, req.Repo); err == nil {
				var files []string
				if entries, err := os.ReadDir(workDir); err == nil {
					for _, e := range entries {
						if strings.HasPrefix(e.Name(), ".") {
							continue
						}
						name := e.Name()
						if e.IsDir() {
							name += "/"
						}
						files = append(files, name)
						if len(files) >= 50 {
							break
						}
					}
				}
				if len(files) > 0 {
					ctxBuf.WriteString("\n\nWorkspace files (" + req.Repo + "): " + strings.Join(files, ", "))
				}
				lastUser := ""
				for i := len(req.Messages) - 1; i >= 0; i-- {
					if strings.EqualFold(req.Messages[i].Role, "user") {
						lastUser = extractText(req.Messages[i].Content)
						break
					}
				}
				if target := detectTargetFileFromPrompt(lastUser); target != "" {
					if sm := scanStructuralLines(workDir, target); sm != "" {
						ctxBuf.WriteString("\n" + sm)
					}
				}
			}
		}
		if sSum := strings.TrimSpace(req.LastRunSummary); sSum != "" {
			ctxBuf.WriteString("\n\nLast coder run summary:\n" + sSum)
		}
		sysPrompt = ctxBuf.String()
	}
	if override := strings.TrimSpace(req.SystemPrompt); override != "" {
		sysPrompt = override
	}
	if s.memory != nil {
		lastUserText := ""
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if strings.EqualFold(req.Messages[i].Role, "user") {
				lastUserText = strings.TrimSpace(extractText(req.Messages[i].Content))
				break
			}
		}
		for _, fact := range extractRememberedFacts(lastUserText) {
			_, _ = s.memory.Upsert(MemoryEntry{
				Kind:      "memory",
				Workspace: strings.TrimSpace(req.Repo),
				Content:   fact,
				Source:    "ask_page",
			})
		}
		if mems := s.memory.SearchMemories(lastUserText, strings.TrimSpace(req.Repo), 4); len(mems) > 0 {
			var memBuf strings.Builder
			memBuf.WriteString("\n\nShared workshop memory:\n")
			for _, m := range mems {
				if m.Title != "" {
					fmt.Fprintf(&memBuf, "- %s: %s\n", m.Title, m.Content)
				} else {
					fmt.Fprintf(&memBuf, "- %s\n", m.Content)
				}
			}
			sysPrompt += memBuf.String()
		}
	}

	lastUserForRing0 := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if strings.EqualFold(req.Messages[i].Role, "user") {
			lastUserForRing0 = strings.TrimSpace(extractText(req.Messages[i].Content))
			break
		}
	}
	ring0 := s.buildRing0RootPrefix(strings.TrimSpace(req.Repo), lastUserForRing0)
	msgs := make([]map[string]any, 0, len(req.Messages)+3)
	mergedSys := strings.TrimSpace(ring0 + "\n\n" + sysPrompt)
	if mergedSys != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": mergedSys})
	}
	for _, m := range req.Messages {
		text := strings.TrimSpace(extractText(m.Content))
		if text == "" && !contentHasImageURL(m.Content) {
			continue
		}
		role := strings.TrimSpace(m.Role)
		if role == "" {
			role = "user"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": m.Content})
	}

	var attachBuf strings.Builder
	if len(req.AttachedFiles) > 0 {
		remaining := 16000
		for _, f := range req.AttachedFiles {
			if remaining <= 0 {
				break
			}
			name := strings.TrimSpace(f.Name)
			if name == "" {
				name = "attachment.txt"
			}
			header := fmt.Sprintf("\n\n=== ATTACHED FILE: %s ===\n", name)
			content := f.Content
			if len(header)+len(content) > remaining {
				avail := remaining - len(header)
				if avail <= 0 {
					break
				}
				for avail > 0 && !utf8.RuneStart(content[avail]) {
					avail--
				}
				content = content[:avail] + "\n...[truncated]"
			}
			attachBuf.WriteString(header)
			attachBuf.WriteString(content)
			remaining -= len(header) + len(content)
		}
	}

	if imgURL := strings.TrimSpace(req.ImageDataURL); imgURL != "" || attachBuf.Len() > 0 {
		lastUserIdx := -1
		for i := len(msgs) - 1; i >= 0; i-- {
			if role, _ := msgs[i]["role"].(string); strings.EqualFold(role, "user") {
				lastUserIdx = i
				break
			}
		}
		userText := ""
		if lastUserIdx >= 0 {
			userText = extractText(msgs[lastUserIdx]["content"])
		}
		if attachBuf.Len() > 0 {
			userText += attachBuf.String()
		}
		if imgURL != "" {
			scaledURL := DownscaleDataURL(imgURL, 896)
			mmContent := []any{
				map[string]any{"type": "text", "text": userText},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": scaledURL}},
			}
			if lastUserIdx >= 0 {
				msgs[lastUserIdx]["content"] = mmContent
			} else {
				msgs = append(msgs, map[string]any{"role": "user", "content": mmContent})
			}
		} else if lastUserIdx >= 0 {
			replaceTextPreservingImages(msgs[lastUserIdx], userText)
		} else {
			msgs = append(msgs, map[string]any{"role": "user", "content": strings.TrimSpace(userText)})
		}
	}
	StripOldImages(msgs)
	DownscaleMessageImages(msgs, 896)

	maxTokens := cfg.AgentMode.CoderPlannerMaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	temp := 0.35
	if req.Temperature != nil {
		temp = *req.Temperature
		if temp < 0 {
			temp = 0
		} else if temp > 2 {
			temp = 2
		}
	}
	body, _ := json.Marshal(map[string]interface{}{
		"model":       req.Model,
		"messages":    msgs,
		"max_tokens":  maxTokens,
		"temperature": temp,
		"stream":      false,
	})
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if resp.StatusCode >= 400 {
		http.Error(w, fmt.Sprintf("backend HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw))), http.StatusBadGateway)
		return
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}

	if json.Unmarshal(raw, &parsed) != nil || len(parsed.Choices) == 0 {
		http.Error(w, "invalid backend response", http.StatusBadGateway)
		return
	}
	rawContent := parsed.Choices[0].Message.Content
	reply := stripThinkBlocks(rawContent)
	if strings.TrimSpace(reply) == "" {
		fallback := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(rawContent, "<think>", ""), "</think>", ""))
		if fallback == "" {
			fallback = strings.TrimSpace(parsed.Choices[0].Message.ReasoningContent)
		}
		reply = fallback
	}
	masterPrompt := ""
	if m := masterPromptTagRe.FindStringSubmatch(reply); len(m) == 2 {
		masterPrompt = strings.TrimSpace(m[1])
	}
	configPatch := ""
	if m := configPatchTagRe.FindStringSubmatch(reply); len(m) == 2 {
		configPatch = strings.TrimSpace(m[1])
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"reply":         reply,
		"master_prompt": masterPrompt,
		"config_patch":  configPatch,
		"target_node":   targetNode,
	})
}

var allowedBatchOps = map[string]bool{
	"map_symbols":    true,
	"scan_file":      true,
	"read_lines":     true,
	"who_calls_this": true,
	"patch_file":     true,
	"run_cmd":        true,
	"snap_ui":        true,
}

func (s *ProxyServer) execBatchOps(ctx context.Context, workDir, rawArgs string) (string, string, string, bool) {
	var payload struct {
		Ops []struct {
			Tool      string          `json:"tool"`
			Op        string          `json:"op"`
			Name      string          `json:"name"`
			Args      json.RawMessage `json:"args"`
			Arguments json.RawMessage `json:"arguments"`
			Params    json.RawMessage `json:"params"`
		} `json:"ops"`
	}
	if err := json.Unmarshal([]byte(RepairJSONString(strings.TrimSpace(rawArgs))), &payload); err != nil {
		return fmt.Sprintf("Error: invalid batch_ops JSON (%v)", err), "", "", false
	}
	if len(payload.Ops) == 0 {
		return "Error: batch_ops requires a non-empty ops array.", "", "", false
	}
	if len(payload.Ops) > 7 {
		return fmt.Sprintf("Error: batch_ops allows at most 7 operations per turn (got %d).", len(payload.Ops)), "", "", false
	}
	var lines []string
	var diffBuf strings.Builder
	lastImage := ""
	executed := 0
	allOK := true
	shortReason := ""
	for i, item := range payload.Ops {
		opName := strings.ToLower(strings.TrimSpace(item.Tool))
		if opName == "" {
			opName = strings.ToLower(strings.TrimSpace(item.Op))
		}
		if opName == "" {
			opName = strings.ToLower(strings.TrimSpace(item.Name))
		}
		if !allowedBatchOps[opName] {
			shortReason = fmt.Sprintf("disallowed op %q", opName)
			allOK = false
			lines = append(lines, fmt.Sprintf("%d. %s FAIL: disallowed operation", i+1, opName))
			break
		}
		argRaw := item.Args
		if len(argRaw) == 0 {
			argRaw = item.Arguments
		}
		if len(argRaw) == 0 {
			argRaw = item.Params
		}
		argStr := strings.TrimSpace(string(argRaw))
		if argStr == "" || argStr == "null" {
			argStr = "{}"
		}
		out, diff, img, ok := s.execCoderToolWithMedia(ctx, workDir, opName, argStr)
		executed++
		if diff != "" && diffBuf.Len() < 1600 {
			if diffBuf.Len() > 0 {
				diffBuf.WriteByte('\n')
			}
			diffBuf.WriteString(diff)
		}
		if img != "" {
			lastImage = img
		}
		sum := summarizeCoderOutput(out)
		if len(sum) > 220 {
			sum = sum[:217] + "..."
		}
		if hasVerifyEditError(out) {
			allOK = false
			shortReason = "verify_edit syntax error"
			lines = append(lines, fmt.Sprintf("%d. %s FAIL (verify_edit): %s", i+1, opName, sum))
			break
		}
		if opName == "run_cmd" && !ok {
			allOK = false
			shortReason = "non-zero run_cmd exit"
			lines = append(lines, fmt.Sprintf("%d. %s FAIL (exit): %s", i+1, opName, sum))
			break
		}
		if !ok {
			allOK = false
			lines = append(lines, fmt.Sprintf("%d. %s FAIL: %s", i+1, opName, sum))
			continue
		}
		lines = append(lines, fmt.Sprintf("%d. %s OK: %s", i+1, opName, sum))
	}
	header := fmt.Sprintf("[batch_ops %d/%d", executed, len(payload.Ops))
	if shortReason != "" {
		header += " | SHORT-CIRCUIT: " + shortReason
	}
	header += "]"
	receipt := header + "\n" + strings.Join(lines, "\n")
	if executed < len(payload.Ops) {
		receipt += fmt.Sprintf("\nSkipped %d remaining op(s).", len(payload.Ops)-executed)
	}
	if len(receipt) > 2400 {
		receipt = receipt[:2397] + "..."
	}
	diffOut := diffBuf.String()
	if len(diffOut) > 1600 {
		diffOut = diffOut[:1600] + "\n..."
	}
	return receipt, diffOut, lastImage, allOK
}

type SACStateCard struct {
	mu                   sync.Mutex
	Goal                 string
	VerifiedFacts        []string
	AppliedDiffs         []string
	LastGroundingReceipt string
	NextAction           string
	VoiceSteering        []string
}

func newSACStateCard(goal string) *SACStateCard {
	return &SACStateCard{
		Goal: truncateRunes(strings.Join(strings.Fields(strings.TrimSpace(goal)), " "), 220),
	}
}

func appendBoundedUnique(dst []string, item string, maxItemLen, maxItems int) []string {
	item = strings.Join(strings.Fields(strings.TrimSpace(item)), " ")
	if item == "" {
		return dst
	}
	if len(item) > maxItemLen {
		item = item[:maxItemLen-3] + "..."
	}
	for _, ex := range dst {
		if strings.EqualFold(ex, item) {
			return dst
		}
	}
	dst = append(dst, item)
	if len(dst) > maxItems {
		dst = dst[len(dst)-maxItems:]
	}
	return dst
}

func (c *SACStateCard) RecordFact(fact string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.VerifiedFacts = appendBoundedUnique(c.VerifiedFacts, fact, 140, 8)
	c.mu.Unlock()
}

func (c *SACStateCard) RecordDiff(diffSummary string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.AppliedDiffs = appendBoundedUnique(c.AppliedDiffs, diffSummary, 160, 6)
	c.mu.Unlock()
}

func (c *SACStateCard) RecordSteering(msg string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.VoiceSteering = appendBoundedUnique(c.VoiceSteering, msg, 180, 4)
	c.mu.Unlock()
}

func (c *SACStateCard) SetReceipt(receipt string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.LastGroundingReceipt = truncateRunes(strings.TrimSpace(receipt), 420)
	c.mu.Unlock()
}

func (c *SACStateCard) SetNextAction(next string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.NextAction = truncateRunes(strings.TrimSpace(next), 180)
	c.mu.Unlock()
}

func (c *SACStateCard) Render() string {
	if c == nil {
		return "[SAC STATE CARD]\nGoal: (none)"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var sb strings.Builder
	sb.WriteString("[SAC STATE CARD]\n")
	fmt.Fprintf(&sb, "Goal: %s\n", c.Goal)
	if len(c.VerifiedFacts) > 0 {
		sb.WriteString("Verified Facts:\n")
		for _, f := range c.VerifiedFacts {
			sb.WriteString("- " + f + "\n")
		}
	} else {
		sb.WriteString("Verified Facts: (none yet)\n")
	}
	if len(c.AppliedDiffs) > 0 {
		sb.WriteString("Applied Diffs:\n")
		for _, d := range c.AppliedDiffs {
			sb.WriteString("- " + d + "\n")
		}
	} else {
		sb.WriteString("Applied Diffs: (none yet)\n")
	}
	if c.LastGroundingReceipt != "" {
		sb.WriteString("Last Grounding Receipt: " + c.LastGroundingReceipt + "\n")
	} else {
		sb.WriteString("Last Grounding Receipt: (none yet)\n")
	}
	if c.NextAction != "" {
		sb.WriteString("Next Action: " + c.NextAction + "\n")
	} else {
		sb.WriteString("Next Action: Inspect target and apply minimal verified edit.\n")
	}
	if len(c.VoiceSteering) > 0 {
		sb.WriteString("[Live User Voice Steering]:\n")
		for _, v := range c.VoiceSteering {
			sb.WriteString("- " + v + "\n")
		}
	}
	out := strings.TrimSpace(sb.String())
	if len(out) > 2200 {
		out = out[:2197] + "..."
	}
	return out
}

func collapseSACCompletedTool(body string) (string, bool) {
	if strings.HasPrefix(body, "[SAC collapsed]") {
		return body, false
	}
	looksLikeDump := strings.Contains(body, "[File stats:") ||
		(strings.Contains(body, "Found ") && strings.Contains(body, "match(es)")) ||
		strings.HasPrefix(body, "L1:") ||
		strings.HasPrefix(body, "Symbols in ") ||
		strings.HasPrefix(body, "Call sites for ") ||
		len(body) > 240
	if !looksLikeDump {
		return body, false
	}
	return "[SAC collapsed] " + summarizeCoderOutput(body), true
}

func compactCoderMessagesSAC(msgs []map[string]interface{}, card *SACStateCard, maxChars int) []map[string]interface{} {
	if len(msgs) == 0 {
		return msgs
	}
	if maxChars <= 6400 {
		maxChars = 10500
	}
	rendered := card.Render()
	baseSys := extractText(msgs[0]["content"])
	if idx := strings.Index(baseSys, "\n\n[SAC STATE CARD]"); idx >= 0 {
		baseSys = strings.TrimSpace(baseSys[:idx])
	}
	msgs[0]["role"] = "system"
	msgs[0]["content"] = strings.TrimSpace(baseSys + "\n\n" + rendered)
	headerEnd := 1
	if headerEnd < len(msgs) && msgs[headerEnd]["role"] == "system" {
		headerEnd++
	}
	if headerEnd < len(msgs) && msgs[headerEnd]["role"] == "user" {
		headerEnd++
	}
	for i := headerEnd; i < len(msgs)-5; i++ {
		if msgs[i]["role"] != "tool" {
			continue
		}
		if body, ok := msgs[i]["content"].(string); ok {
			if collapsed, changed := collapseSACCompletedTool(body); changed {
				msgs[i]["content"] = collapsed
			}
		}
	}
	total := func() int {
		n := 0
		for _, m := range msgs {
			n += coderMsgChars(m)
		}
		return n
	}
	for len(msgs) > headerEnd+2 && total() > maxChars {
		dropEnd := headerEnd + 1
		if msgs[headerEnd]["role"] == "assistant" {
			for dropEnd < len(msgs)-1 && msgs[dropEnd]["role"] == "tool" {
				dropEnd++
			}
		}
		if dropEnd >= len(msgs) {
			break
		}
		msgs = append(msgs[:headerEnd], msgs[dropEnd:]...)
	}
	return msgs
}

const pageRing0Identity = "You are Page, a surgical coding agent and ghost-turtle AI workshop companion operating inside paged_proxy on an 8GB VRAM GPU."

func (s *ProxyServer) buildRing0RootPrefix(repo, query string) string {
	repo = strings.TrimSpace(repo)
	memSig := "none"
	if s.memory != nil {
		all := s.memory.List("", "memory", repo)
		var sigBuf strings.Builder
		for i, m := range all {
			if i >= 6 {
				break
			}
			sigBuf.WriteString(m.ID)
			sigBuf.WriteByte(':')
			sigBuf.WriteString(strconv.FormatInt(m.UpdatedAt.UnixNano(), 10))
			sigBuf.WriteByte('|')
		}
		memSig = fmt.Sprintf("%d:%s", len(all), sigBuf.String())
	}
	activeCoder.mu.Lock()
	if activeCoder.ring0Prefix != "" && activeCoder.ring0Repo == repo && activeCoder.ring0MemSig == memSig {
		cached := activeCoder.ring0Prefix
		activeCoder.mu.Unlock()
		return cached
	}
	activeCoder.mu.Unlock()

	var sb strings.Builder
	sb.WriteString(pageRing0Identity)
	if s.memory != nil {
		q := strings.TrimSpace(query)
		if q == "" {
			q = repo + " workshop architecture conventions"
		}
		mems := s.memory.SearchMemories(q, repo, 3)
		if len(mems) == 0 {
			all := s.memory.List("", "memory", repo)
			if len(all) > 3 {
				all = all[:3]
			}
			mems = all
		}
		if len(mems) > 0 {
			sb.WriteString("\n\nShared workshop memory (Ring-0):\n")
			for _, m := range mems {
				if m.Title != "" {
					fmt.Fprintf(&sb, "- %s: %s\n", m.Title, m.Content)
				} else {
					fmt.Fprintf(&sb, "- %s\n", m.Content)
				}
			}
		}
	}
	prefix := strings.TrimSpace(sb.String())
	activeCoder.mu.Lock()
	activeCoder.ring0Repo = repo
	activeCoder.ring0MemSig = memSig
	activeCoder.ring0Prefix = prefix
	activeCoder.mu.Unlock()
	return prefix
}

func isVoiceChatRequest(r *http.Request, generic map[string]interface{}, parsed ChatRequest) bool {
	hdr := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Voice-Mode")))
	if hdr == "1" || hdr == "true" || hdr == "yes" || hdr == "voice" {
		return true
	}
	if vm, ok := generic["voice_mode"].(bool); ok && vm {
		return true
	}
	if vmStr, ok := generic["voice_mode"].(string); ok {
		low := strings.ToLower(strings.TrimSpace(vmStr))
		if low == "1" || low == "true" || low == "voice" {
			return true
		}
	}
	if len(parsed.Messages) > 0 && strings.EqualFold(parsed.Messages[0].Role, "system") {
		sys := strings.ToLower(extractText(parsed.Messages[0].Content))
		if strings.Contains(sys, "ghost-turtle ai workshop companion") && strings.Contains(sys, "paged_proxy") {
			return true
		}
	}
	return false
}

func looksLikeVoiceSteering(query string) bool {
	lq := strings.ToLower(strings.TrimSpace(query))
	if lq == "" {
		return false
	}
	for _, kw := range []string{"instead", "actually", "stop", "wait", "focus on", "skip ", "also ", "don't", "do not", "change ", "switch ", "use ", "add ", "fix ", "remove ", "keep ", "prefer ", "priority", "first "} {
		if strings.Contains(lq, kw) {
			return true
		}
	}
	return false
}

func isCoderRunActive() bool {
	activeCoder.mu.Lock()
	defer activeCoder.mu.Unlock()
	return activeCoder.active
}

func activeCoderRepo() string {
	activeCoder.mu.Lock()
	defer activeCoder.mu.Unlock()
	return strings.TrimSpace(activeCoder.lastRun.Repo)
}

func (s *ProxyServer) handleTier0VoiceFastPath(query string) (string, bool) {
	lq := strings.ToLower(strings.TrimSpace(query))
	if lq == "" {
		return "", false
	}
	isStatus := strings.Contains(lq, "status") || strings.Contains(lq, "what are you doing") || strings.Contains(lq, "progress") || strings.Contains(lq, "current job") || strings.Contains(lq, "working on") || strings.Contains(lq, "how is it going")
	isTest := strings.Contains(lq, "test") || strings.Contains(lq, "self-test") || strings.Contains(lq, "selftest") || strings.Contains(lq, "did it pass") || strings.Contains(lq, "pass or fail") || strings.Contains(lq, "verify")
	isUndo := strings.Contains(lq, "undo") || strings.Contains(lq, "rollback") || strings.Contains(lq, "revert") || strings.Contains(lq, "snapshot") || strings.Contains(lq, "last edit")

	if !isStatus && !isTest && !isUndo {
		return "", false
	}
	if isUndo {
		if s.pm == nil {
			return "[happy] There are no undo snapshots available right now.", true
		}
		snaps := s.pm.ListUndoSnapshots()
		if len(snaps) == 0 {
			return "[happy] There are no undo snapshots recorded yet.", true
		}
		var meta struct {
			FilePath  string `json:"file_path"`
			CreatedAt string `json:"created_at"`
		}
		if raw, err := json.Marshal(snaps[0]); err == nil {
			_ = json.Unmarshal(raw, &meta)
		}
		if meta.FilePath == "" {
			meta.FilePath = "latest file"
		}
		return fmt.Sprintf("[happy] Latest undo snapshot is %s (%d snapshot(s) available).", meta.FilePath, len(snaps)), true
	}

	activeCoder.mu.Lock()
	isActive := activeCoder.active
	repo := activeCoder.lastRun.Repo
	runStatus := activeCoder.lastRun.Status
	jobs := append([]JobTask(nil), activeCoder.lastRun.Jobs...)
	activeCoder.mu.Unlock()

	doneCount := 0
	failCount := 0
	curJob := ""
	var failedNames []string
	for _, j := range jobs {
		switch strings.ToLower(j.Status) {
		case "done":
			doneCount++
		case "failed":
			failCount++
			failedNames = append(failedNames, j.ID)
		case "running", "retrying":
			if curJob == "" {
				curJob = j.Title
			}
		}
	}
	if repo == "" {
		repo = "your workspace"
	}
	if isTest {
		if len(jobs) == 0 {
			return "[thinking] No test or verification receipt is recorded yet.", true
		}
		if failCount > 0 {
			return fmt.Sprintf("[alert] Latest run on %s had %d failed job(s): %s.", repo, failCount, strings.Join(failedNames, ", ")), true
		}
		return fmt.Sprintf("[happy] Latest run on %s passed %d of %d verified job(s).", repo, doneCount, len(jobs)), true
	}
	if isActive {
		if curJob != "" {
			return fmt.Sprintf("[thinking] Actively running on %s (%d of %d jobs done), currently on %s.", repo, doneCount, len(jobs), curJob), true
		}
		return fmt.Sprintf("[thinking] Actively running on %s (%s) with %d of %d jobs done.", repo, runStatus, doneCount, len(jobs)), true
	}
	if runStatus != "" {
		return fmt.Sprintf("[happy] Idle right now; last run on %s ended %s with %d of %d jobs done.", repo, runStatus, doneCount, len(jobs)), true
	}
	return "[happy] I am idle and ready on 8GB VRAM with no active coding run.", true
}

func enqueueAndWaitVoiceSteer(ctx context.Context, query string) (string, bool) {
	req := voiceSteerRequest{
		Query:   strings.TrimSpace(query),
		IsSteer: looksLikeVoiceSteering(query),
		ReplyCh: make(chan string, 1),
	}
	activeCoder.mu.Lock()
	if !activeCoder.active {
		activeCoder.mu.Unlock()
		return "", false
	}
	activeCoder.steerQueue = append(activeCoder.steerQueue, req)
	activeCoder.mu.Unlock()
	select {
	case reply := <-req.ReplyCh:
		return reply, true
	case <-ctx.Done():
		return "", false
	case <-time.After(90 * time.Second):
		return "[thinking] Still finishing the current tool step; I queued your note.", true
	}
}

func (s *ProxyServer) processPendingVoiceSteers(ctx context.Context, client *http.Client, upstream, apiKey, model, ring0Root string, sacCard *SACStateCard, emit func(string, map[string]interface{})) {
	activeCoder.mu.Lock()
	if len(activeCoder.steerQueue) == 0 {
		activeCoder.mu.Unlock()
		return
	}
	batch := append([]voiceSteerRequest(nil), activeCoder.steerQueue...)
	activeCoder.steerQueue = nil
	activeCoder.mu.Unlock()

	for _, sr := range batch {
		if sr.IsSteer {
			sacCard.RecordSteering(sr.Query)
		}
		emit("voice_steer", map[string]interface{}{
			"query":    sr.Query,
			"is_steer": sr.IsSteer,
		})
		body, _ := json.Marshal(map[string]interface{}{
			"model": model,
			"messages": []map[string]string{
				{"role": "system", "content": ring0Root},
				{"role": "system", "content": sacCard.Render()},
				{"role": "user", "content": "Live user voice check-in (reply in 1-2 short sentences, start with [happy], [thinking], or [alert], no code blocks): " + sr.Query},
			},
			"max_tokens":           180,
			"temperature":          0.2,
			"stream":               false,
			"chat_template_kwargs": map[string]interface{}{"thinking_budget": 0},
		})
		reply := "[thinking] Got itÃƒÂ¢Ã¢â€šÂ¬Ã¢â‚¬Âcontinuing the current coding step."
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			if apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
			if resp, doErr := client.Do(req); doErr == nil {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
				resp.Body.Close()
				var parsed struct {
					Choices []struct {
						Message struct {
							Content string `json:"content"`
						} `json:"message"`
					} `json:"choices"`
				}
				if json.Unmarshal(raw, &parsed) == nil && len(parsed.Choices) > 0 {
					cleaned := stripThinkBlocks(parsed.Choices[0].Message.Content)
					if cleaned != "" {
						reply = cleaned
					}
				}
			}
		}
		if sr.IsSteer && !strings.Contains(strings.ToLower(reply), "steering") {
			reply += " (Added to live steering.)"
		}
		select {
		case sr.ReplyCh <- reply:
		default:
		}
	}
}

type preEditSnapshot struct {
	fullPath string
	data     []byte
	mode     os.FileMode
	valid    bool
}

func snapshotTargetBeforeEdit(workDir, rawArgs string) preEditSnapshot {
	var parsed map[string]interface{}
	if json.Unmarshal([]byte(RepairJSONString(strings.TrimSpace(rawArgs))), &parsed) != nil {
		return preEditSnapshot{}
	}
	rel := ""
	for _, k := range []string{"path", "file_path", "filePath"} {
		if v, ok := parsed[k].(string); ok && strings.TrimSpace(v) != "" {
			rel = strings.TrimSpace(v)
			break
		}
	}
	if rel == "" {
		return preEditSnapshot{}
	}
	full := rel
	if !filepath.IsAbs(full) {
		full = filepath.Join(workDir, rel)
	}
	cleanWD := filepath.Clean(workDir)
	full = filepath.Clean(full)
	lowWD := strings.ToLower(cleanWD)
	lowFull := strings.ToLower(full)
	if lowFull != lowWD && !strings.HasPrefix(lowFull, lowWD+string(filepath.Separator)) {
		return preEditSnapshot{}
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return preEditSnapshot{}
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return preEditSnapshot{}
	}
	return preEditSnapshot{fullPath: full, data: data, mode: info.Mode().Perm(), valid: true}
}

func restorePreEditSnapshot(snap preEditSnapshot) error {
	if !snap.valid {
		return nil
	}
	return os.WriteFile(snap.fullPath, snap.data, snap.mode)
}

func hasVerifyEditError(out string) bool {
	return strings.Contains(out, "[verify_edit ERROR]") || strings.Contains(out, "[verify_edit JSON ERROR]")
}

func (s *ProxyServer) runVerifyTriggeredForkRetries(ctx context.Context, client *http.Client, upstream, apiKey, model, workDir, ring0Root string, sacCard *SACStateCard, toolName, origArgs, verifyOut string, preSnap preEditSnapshot, tools []map[string]interface{}) (string, string, bool, string) {
	forkTools := make([]map[string]interface{}, 0, 2)
	for _, t := range tools {
		if fn, ok := t["function"].(map[string]interface{}); ok {
			if n, _ := fn["name"].(string); n == "patch_file" || n == "replace_lines" {
				forkTools = append(forkTools, t)
			}
		}
	}
	lastOut := verifyOut
	for _, temp := range []float64{0.35, 0.65} {
		if ctx.Err() != nil {
			break
		}
		_ = restorePreEditSnapshot(preSnap)
		prompt := fmt.Sprintf("Previous %s failed verify_edit and the file was restored cleanly.\nError: %s\nOriginal args (truncated): %s\nEmit ONE corrected %s call with valid syntax.", toolName, truncateRunes(lastOut, 400), truncateRunes(origArgs, 700), toolName)
		body, _ := json.Marshal(map[string]interface{}{
			"model": model,
			"messages": []map[string]string{
				{"role": "system", "content": ring0Root},
				{"role": "system", "content": sacCard.Render()},
				{"role": "user", "content": prompt},
			},
			"tools":       forkTools,
			"max_tokens":  1536,
			"temperature": temp,
			"stream":      false,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		resp.Body.Close()
		var parsed struct {
			Choices []struct {
				Message struct {
					ToolCalls []struct {
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(raw, &parsed) != nil || len(parsed.Choices) == 0 || len(parsed.Choices[0].Message.ToolCalls) == 0 {
			continue
		}
		tc := parsed.Choices[0].Message.ToolCalls[0].Function
		if tc.Name != "patch_file" && tc.Name != "replace_lines" {
			continue
		}
		out, diff, _, ok := s.execCoderToolWithMedia(ctx, workDir, tc.Name, tc.Arguments)
		if ok && !hasVerifyEditError(out) {
			return out, diff, true, fmt.Sprintf("passed@%.2f", temp)
		}
		lastOut = out
	}
	_ = restorePreEditSnapshot(preSnap)
	return lastOut + "\n[verify_edit fork] All retries failed; pre-edit snapshot restored.", "", false, "reverted"
}

type coderToolReceipt struct {
	Tool      string
	OK        bool
	VerifyErr bool
	Summary   string
}

func buildGroundingReceipt(job JobTask, execs []coderToolReceipt, verifyErr, forkNote string) (string, string) {
	editsOK := 0
	verifyStatus := "NONE"
	cmdStatus := "none"
	anyVerifyFail := false
	lastCmdFail := false
	for _, ex := range execs {
		if ex.Tool == "patch_file" || ex.Tool == "replace_lines" || ex.Tool == "batch_ops" {
			if ex.VerifyErr {
				anyVerifyFail = true
				verifyStatus = "FAIL"
			} else if ex.OK && (ex.Tool == "patch_file" || ex.Tool == "replace_lines") {
				editsOK++
				if !anyVerifyFail {
					verifyStatus = "PASS"
				}
			}
		}
		if ex.Tool == "run_cmd" {
			if ex.OK {
				cmdStatus = "PASS"
				lastCmdFail = false
			} else {
				cmdStatus = "FAIL"
				lastCmdFail = true
			}
		}
	}
	if forkNote == "" {
		forkNote = "none"
	}
	checks := "OK"
	if verifyErr != "" {
		checks = truncateRunes(verifyErr, 180)
	}
	mood := "[thinking]"
	if verifyErr != "" || anyVerifyFail || lastCmdFail {
		mood = "[alert]"
	} else if editsOK > 0 || verifyErr == "" {
		mood = "[happy]"
	}
	target := job.TargetFile
	if target == "" {
		target = "-"
	}
	receipt := fmt.Sprintf("[GROUNDING RECEIPT]\nJob: %s (%s) | Target: %s\nEdits Applied: %d | verify_edit: %s | Fork: %s\nChecks: %s | run_cmd: %s\nMood: %s",
		job.ID, truncateRunes(job.Title, 48), target, editsOK, verifyStatus, forkNote, checks, cmdStatus, mood)
	return receipt, mood
}
