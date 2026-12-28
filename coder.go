package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type coderSessionState struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	active bool
}

var activeCoder = &coderSessionState{}

type coderRunReq struct {
	Repo     string `json:"repo"`
	Prompt   string `json:"prompt"`
	Model    string `json:"model"`
	MaxSteps *int   `json:"max_steps,omitempty"`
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

	workDir := ""
	if req.Repo != "" {
		cand := filepath.Join("workspaces", filepath.Base(req.Repo))
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			workDir, _ = filepath.Abs(cand)
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	s.pm.mu.Lock()
	s.pm.activeWorkDir = workDir
	s.pm.mu.Unlock()

	ctx, cancel := context.WithCancel(r.Context())
	activeCoder.mu.Lock()
	if activeCoder.cancel != nil {
		activeCoder.cancel()
	}
	activeCoder.cancel = cancel
	activeCoder.active = true
	activeCoder.mu.Unlock()
	defer func() {
		activeCoder.mu.Lock()
		activeCoder.active = false
		activeCoder.cancel = nil
		activeCoder.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)

	cfg := s.cfgStore.Get()
	upstream := strings.TrimRight(cfg.Backend, "/") + "/v1/chat/completions"

	envHint := "Windows PowerShell"
	if runtime.GOOS != "windows" {
		envHint = runtime.GOOS + " bash"
	}

	sysPrompt := fmt.Sprintf(`You are a fast, surgical coding agent running on an 8GB VRAM GPU (16K context window).
Workspace: %s (%s).
You have ONLY 4 tools:
1. scan_file(path, query) — search any file across pages with exact line numbers.
2. read_lines(path, start_line, end_line) — read exact numbered lines (L1: ...). Never request more than 160 lines at once.
3. patch_file(path, old_text, new_text) — replace an exact block in a file.
4. run_cmd(command) — run a shell command in the workspace.

Rules:
- Use scan_file first to locate target lines, then read_lines for the exact ~80-150 lines around the target, then immediately apply patch_file.
- Do NOT waste turns re-reading the same lines or writing shell scripts to read files. Make concrete patch_file edits quickly.`, workDir, envHint)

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
				"name":        "patch_file",
				"description": "Replace exact old_text with new_text in a workspace file.",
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
		},
	}

	messages := []map[string]interface{}{
		{"role": "system", "content": sysPrompt},
		{"role": "user", "content": req.Prompt},
	}

	emitCoderEvent(w, flusher, "status", map[string]interface{}{
		"phase":   "Starting 8GB Coder",
		"step":    0,
		"workdir": workDir,
	})

	readOnlyStreak := 0
	maxSteps := cfg.AgentMode.CoderMaxSteps
	if req.MaxSteps != nil {
		maxSteps = *req.MaxSteps
	}
		var progressLog []string
	basePrompt := req.Prompt
	readOnlyStreak := 0
	// maxSteps <= 0 means unlimited (runs until finished or Stop is clicked)
	for step := 1; maxSteps <= 0 || step <= maxSteps; step++ {
		if ctx.Err() != nil {
			emitCoderEvent(w, flusher, "done", map[string]interface{}{"reason": "stopped"})
			return
		}

		// Keep system (0) + pinned task + progress checklist (1), plus the last 14 messages (7 turns) so 16K VRAM stays <6k tok with zero amnesia
		if len(progressLog) > 0 {
			messages[1]["content"] = basePrompt + "\n\n[Completed Actions — DO NOT repeat these reads/scans, move forward to remaining lines or patch_file]:\n- " + strings.Join(progressLog, "\n- ")
		}
		if len(messages) > 16 {
			tail := append([]map[string]interface{}{}, messages[len(messages)-14:]...)
			for len(tail) > 0 && tail[0]["role"] == "tool" {
				tail = tail[1:]
			}
			messages = append([]map[string]interface{}{messages[0], messages[1]}, tail...)
		}
		for idx := 2; idx < len(messages)-4; idx++ {
			if messages[idx]["role"] == "tool" {
				if content, ok := messages[idx]["content"].(string); ok && len(content) > 1200 {
					messages[idx]["content"] = content[:900] + "\n...[older read compacted; see Completed Actions checklist above]..."
				}
			}
		}
		emitCoderEvent(w, flusher, "status", map[string]interface{}{
			"phase": fmt.Sprintf("Step %d · Generating", step),
			"step":  step,
		})

		reqBody, _ := json.Marshal(map[string]interface{}{
			"model":       req.Model,
			"messages":    messages,
			"tools":       tools,
			"stream":      true,
			"temperature": 0.25,
		})

		httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(reqBody))
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{}).Do(httpReq)
		if err != nil {
			emitCoderEvent(w, flusher, "error", map[string]interface{}{"message": err.Error()})
			return
		}

		type pendingToolCall struct {
			ID   string
			Name string
			Args strings.Builder
		}
		var toolCalls []*pendingToolCall
		var fullContent strings.Builder
		inThink := false
		stepStart := time.Now()
		tokCount := 0

		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 256*1024), 4*1024*1024)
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
				emitCoderEvent(w, flusher, "think", map[string]interface{}{
					"delta": delta.Reasoning,
					"step":  step,
					"tps":   float64(tokCount) / maxFloat(time.Since(stepStart).Seconds(), 0.1),
				})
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
						emitCoderEvent(w, flusher, "think", map[string]interface{}{"delta": parts[0], "step": step})
					}
					inThink = false
					if parts[1] != "" {
						emitCoderEvent(w, flusher, "text", map[string]interface{}{"delta": parts[1], "step": step})
					}
				} else if inThink {
					emitCoderEvent(w, flusher, "think", map[string]interface{}{
						"delta": txt,
						"step":  step,
						"tps":   float64(tokCount) / maxFloat(time.Since(stepStart).Seconds(), 0.1),
					})
				} else {
					emitCoderEvent(w, flusher, "text", map[string]interface{}{"delta": txt, "step": step})
				}
			}
			for _, tc := range delta.ToolCalls {
				for len(toolCalls) <= tc.Index {
					toolCalls = append(toolCalls, &pendingToolCall{})
				}
if tc.ID != "" {
toolCalls[tc.Index].ID = tc.ID
}
if tc.Function.Name != "" {
toolCalls[tc.Index].Name = tc.Function.Name
}
if tc.Function.Arguments != "" {
toolCalls[tc.Index].Args.WriteString(tc.Function.Arguments)
}
}
}
resp.Body.Close()
// Record assistant message
asstMsg := map[string]interface{}{
"role":    "assistant",
"content": fullContent.String(),
}
if len(toolCalls) > 0 {
var wireTCs []map[string]interface{}
for i, tc := range toolCalls {
if tc.ID == "" {
tc.ID = fmt.Sprintf("call_%d_%d", step, i)
}
wireTCs = append(wireTCs, map[string]interface{}{
"id":   tc.ID,
"type": "function",
"function": map[string]interface{}{
"name":      tc.Name,
"arguments": tc.Args.String(),
},
})
}
asstMsg["tool_calls"] = wireTCs
}
messages = append(messages, asstMsg)
if len(toolCalls) == 0 {
emitCoderEvent(w, flusher, "done", map[string]interface{}{
"reason": "completed",
"steps":  step,
})
return
}
patchedThisTurn := false
for _, tc := range toolCalls {
rawArgs := tc.Args.String()
emitCoderEvent(w, flusher, "tool_start", map[string]interface{}{
"step": step,
"tool": tc.Name,
"args": rawArgs,
})
output, diffPreview, ok := s.execCoderTool(ctx, workDir, tc.Name, rawArgs)
			if ok {
				entry := fmt.Sprintf("%s(%s) -> %s", tc.Name, strings.TrimSpace(rawArgs), summarizeCoderOutput(output))
				if len(entry) > 160 {
					entry = entry[:160] + "..."
				}
				progressLog = append(progressLog, entry)
				if len(progressLog) > 20 {
					progressLog = progressLog[len(progressLog)-20:]
				}
			}

if tc.Name == "patch_file" && ok {
patchedThisTurn = true
}
emitCoderEvent(w, flusher, "tool_done", map[string]interface{}{
"step":    step,
"tool":    tc.Name,
"ok":      ok,
"summary": summarizeCoderOutput(output),
"diff":    diffPreview,
})
messages = append(messages, map[string]interface{}{
"role":         "tool",
"tool_call_id": tc.ID,
"content":      output,
})
}
if patchedThisTurn {
readOnlyStreak = 0
} else {
readOnlyStreak++
if readOnlyStreak >= 6 {
readOnlyStreak = 0
messages = append(messages, map[string]interface{}{
"role":    "user",
"content": "You have inspected several slices now. Call patch_file to apply your next concrete edit.",
})
}
}
}
emitCoderEvent(w, flusher, "done", map[string]interface{}{"reason": "max_steps", "steps": maxSteps})
}
func (s *ProxyServer) execCoderTool(ctx context.Context, workDir, name, rawArgs string) (string, string, bool) {
	var args map[string]interface{}
	trimmedArgs := strings.TrimSpace(rawArgs)
	if strings.HasPrefix(trimmedArgs, "\"") {
		var inner string
		if json.Unmarshal([]byte(trimmedArgs), &inner) == nil {
			trimmedArgs = inner
		}
	}
	_ = json.Unmarshal([]byte(trimmedArgs), &args)
getStr := func(keys ...string) string {
for _, k := range keys {
if v, ok := args[k]; ok && v != nil {
return strings.TrimSpace(fmt.Sprintf("%v", v))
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
resolveSafe := func(rel string) (string, error) {
rel = strings.TrimSpace(rel)
if rel == "" {
return "", fmt.Errorf("empty path")
}
full := rel
if !filepath.IsAbs(full) {
full = filepath.Join(workDir, rel)
}
full = filepath.Clean(full)
if !strings.HasPrefix(strings.ToLower(full), strings.ToLower(filepath.Clean(workDir))) {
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
return "Error: " + err.Error(), "", false
}
		rawBytes, err := os.ReadFile(full)
		if err != nil {
			return "Error: " + err.Error(), "", false
		}
		lines := strings.Split(strings.ReplaceAll(string(rawBytes), "\r\n", "\n"), "\n")
		terms := strings.Split(strings.ToLower(q), "|")
		var hits []string
		for idx, ln := range lines {
			low := strings.ToLower(ln)
			matched := q == ""
			for _, t := range terms {
				if t = strings.TrimSpace(t); t != "" && strings.Contains(low, t) {
					matched = true
					break
				}
			}
			if matched {
				hits = append(hits, fmt.Sprintf("L%d: %s", idx+1, strings.TrimSpace(ln)))
				if len(hits) >= 40 {
					break
				}
			}
		}
		if len(hits) == 0 {
			return fmt.Sprintf("No matches for %q in %s (Total: %d lines).", q, filepath.Base(full), len(lines)), "", true
		}
		return fmt.Sprintf("Found %d match(es) in %s (Total: %d lines):\n%s",
			len(hits), filepath.Base(full), len(lines), strings.Join(hits, "\n")), "", true
case "read_lines":
p := getStr("path", "file_path", "filePath")
start := getInt(1, "start_line", "offset", "start")
end := getInt(start+120, "end_line", "limit", "end")
if end < start {
end = start + end - 1
}
if end-start > 180 {
end = start + 180
}
full, err := resolveSafe(p)
if err != nil {
return "Error: " + err.Error(), "", false
}
rawBytes, err := os.ReadFile(full)
if err != nil {
return "Error: " + err.Error(), "", false
}
lines := strings.Split(strings.ReplaceAll(string(rawBytes), "\r\n", "\n"), "\n")
total := len(lines)
if start < 1 {
start = 1
}
if start > total {
return fmt.Sprintf("Error: start_line %d exceeds total lines (%d) in %s", start, total, p), "", false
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
return sb.String(), "", true
case "patch_file":
p := getStr("path", "file_path", "filePath")
oldText := getStr("old_text", "oldString", "search")
newText := getStr("new_text", "newString", "replace")
full, err := resolveSafe(p)
if err != nil {
return "Error: " + err.Error(), "", false
}
rawBytes, err := os.ReadFile(full)
if err != nil {
return "Error: " + err.Error(), "", false
}
content := strings.ReplaceAll(string(rawBytes), "\r\n", "\n")
oldNorm := strings.ReplaceAll(oldText, "\r\n", "\n")
newNorm := strings.ReplaceAll(newText, "\r\n", "\n")
if oldNorm == "" || !strings.Contains(content, oldNorm) {
return fmt.Sprintf("Error: old_text not found verbatim in %s. Call read_lines around the target lines and copy exact text.", p), "", false
}
if strings.Count(content, oldNorm) > 1 {
return fmt.Sprintf("Error: old_text matched multiple locations in %s. Include 2–3 more surrounding lines to make it unique.", p), "", false
}
updated := strings.Replace(content, oldNorm, newNorm, 1)
if err := os.WriteFile(full, []byte(updated), 0644); err != nil {
return "Error: " + err.Error(), "", false
}
diff := buildMiniDiff(p, oldNorm, newNorm)
return fmt.Sprintf("Patched %s successfully.", p), diff, true
case "run_cmd":
cmdStr := getStr("command", "cmd")
if cmdStr == "" {
return "Error: empty command", "", false
}
cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
defer cancel()
var cmd *exec.Cmd
if runtime.GOOS == "windows" {
cmd = exec.CommandContext(cctx, "powershell", "-NoProfile", "-Command", cmdStr)
} else {
cmd = exec.CommandContext(cctx, "sh", "-c", cmdStr)
}
cmd.Dir = workDir
out, err := cmd.CombinedOutput()
res := strings.TrimSpace(string(out))
if len(res) > 3000 {
res = res[:1500] + "\n...[truncated]...\n" + res[len(res)-1200:]
}
if err != nil {
return fmt.Sprintf("Exit error (%v):\n%s", err, res), "", false
}
if res == "" {
res = "(ok, no output)"
}
return res, "", true
}
return "Error: unknown tool " + name, "", false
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
