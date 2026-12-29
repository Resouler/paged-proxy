package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
)

type TurnXRay struct {
	PinnedPrefixTokens    int     `json:"pinned_prefix_tokens"`
	RecalledContextTokens int     `json:"recalled_context_tokens"`
	ActiveChatTokens      int     `json:"active_chat_tokens"`
	PrunedSchemaTokens    int     `json:"pruned_schema_tokens"`
	ThinkingCapApplied    int     `json:"thinking_cap_applied"`
	FillRatio             float64 `json:"fill_ratio"`
	RotatedPage           bool    `json:"rotated_page"`
	PolicyRule            string  `json:"policy_rule"`
}

func ApplyThinkingAndRotationPolicy(generic map[string]interface{}, fillRatio float64, isComplex bool, hasRecentErr bool, cfg ProxyConfig, pm *PageManager) (int, bool, string) {
	tp := cfg.V3Part2.ThinkingPolicy
	if strings.ToLower(tp.Mode) != "rule_based" {
		if hasRecentErr {
			return cfg.AgentMode.DebugThinkBudget, false, "legacy_debug"
		}
		return cfg.AgentMode.RoutineThinkBudget, false, "legacy_routine"
	}

	// Smart Bypass: if active conversation fits comfortably (<75%) and not rotated, keep full budget.
	if fillRatio < tp.LowFillThreshold {
		budget := tp.NormalThinkingBudget
		if hasRecentErr && cfg.AgentMode.DebugThinkBudget > budget {
			budget = cfg.AgentMode.DebugThinkBudget
		}
		return budget, false, "rule1_low_fill_full_budget"
	}

	if isComplex && tp.RotatePageOnComplexHighFill {
		if msgs, ok := generic["messages"].([]interface{}); ok && len(msgs) > 3 {
			tailStart := len(msgs) - 2
			for tailStart > 2 {
				m, _ := msgs[tailStart].(map[string]interface{})
				role, _ := m["role"].(string)
				if !strings.EqualFold(role, "tool") {
					break
				}
				tailStart--
			}
			var archived strings.Builder
			kept := make([]interface{}, 0, len(msgs))
			for i, item := range msgs {
				m, _ := item.(map[string]interface{})
				role, _ := m["role"].(string)
				if strings.EqualFold(role, "system") || i == 1 || i >= tailStart {
					kept = append(kept, item)
				} else {
					archived.WriteString(extractText(m["content"]))
					archived.WriteByte('\n')
				}
			}
			if archived.Len() > 0 {
				pm.RegisterPage("rotated_16k_page", archived.String(), 0, false, cfg)
			}
			const note = "[Page Rotated: Prior turns archived to 262k pool; proceed cleanly with fresh VRAM budget.]"
			if len(kept) > 1 {
				if u, ok := kept[1].(map[string]interface{}); ok {
					if role, _ := u["role"].(string); strings.EqualFold(role, "user") {
						cur := extractText(u["content"])
						if !strings.Contains(cur, "[Page Rotated:") {
							u["content"] = cur + "\n" + note
						}
					}
				}
			}
			generic["messages"] = kept
		}
		return tp.NormalThinkingBudget, true, "rule2_high_fill_rotated_page"
	}

	if msgs, ok := generic["messages"].([]interface{}); ok && len(msgs) > 0 {
		if m, ok := msgs[0].(map[string]interface{}); ok {
			if role, _ := m["role"].(string); strings.EqualFold(role, "system") {
				cur := extractText(m["content"])
				hint := "\n[Concise Mode: Active page >=75% full; keep reasoning brief and direct.]"
				if !strings.Contains(cur, "[Concise Mode:") {
					m["content"] = cur + hint
				}
			}
		}
	}
	return tp.HighFillThinkingCap, false, "rule3_high_fill_capped"
}

func isComplexPrompt(prompt string) bool {
	lp := strings.ToLower(prompt)
	keywords := []string{"refactor", "across", "multiple files", "architecture", "migrate", "all modules", "redesign", "multi-file"}
	for _, kw := range keywords {
		if strings.Contains(lp, kw) {
			return true
		}
	}
	return len(prompt) > 900
}

// ApplyDynamicOutputRunway raises max_tokens up to attention_window_tokens - prompt_tokens - 256
// when a file-writing tool or intent is active so large files never truncate mid-brace.
func ApplyDynamicOutputRunway(generic map[string]interface{}, promptTokens, attWindow int) int {
	if attWindow <= 0 {
		attWindow = 16384
	}
	isFileWrite := false
	checkToolMap := func(m map[string]interface{}) {
		name := ""
		switch fn := m["function"].(type) {
		case map[string]interface{}:
			name, _ = fn["name"].(string)
		case map[string]string:
			name = fn["name"]
		}
		ln := strings.ToLower(name)
		if strings.Contains(ln, "write") || strings.Contains(ln, "replace") || strings.Contains(ln, "edit") || strings.Contains(ln, "patch") {
			isFileWrite = true
		}
	}

	switch tools := generic["tools"].(type) {
	case []interface{}:
		for _, t := range tools {
			if m, ok := t.(map[string]interface{}); ok {
				checkToolMap(m)
			}
		}
	case []map[string]interface{}:
		for _, m := range tools {
			checkToolMap(m)
		}
	}
	if !isFileWrite {
		switch msgs := generic["messages"].(type) {
		case []interface{}:
			if len(msgs) > 0 {
				if m, ok := msgs[len(msgs)-1].(map[string]interface{}); ok {
					lp := strings.ToLower(extractText(m["content"]))
					if strings.Contains(lp, "write_to_file") || strings.Contains(lp, "replace_in_file") || strings.Contains(lp, "write the complete file") {
						isFileWrite = true
					}
				}
			}
		case []map[string]interface{}:
			if len(msgs) > 0 {
				lp := strings.ToLower(extractText(msgs[len(msgs)-1]["content"]))
				if strings.Contains(lp, "write_to_file") || strings.Contains(lp, "replace_in_file") || strings.Contains(lp, "write the complete file") {
					isFileWrite = true
				}
			}
		}
	}
	if !isFileWrite {
		return 0
	}
	headroom := attWindow - promptTokens - 256
	if headroom < 512 {
		return 0
	}
	curMax := 0
	switch v := generic["max_tokens"].(type) {
	case int:
		curMax = v
	case float64:
		curMax = int(v)
	}
	if curMax <= 0 || curMax < headroom {
		generic["max_tokens"] = headroom
		return headroom
	}
	return curMax
}

func ApplySemanticSchemaDiet(generic map[string]interface{}, cfg ProxyConfig) int {
	diet := cfg.V3Part2.SemanticSchemaDiet
	rawTools, ok := generic["tools"].([]interface{})
	if !ok || !diet.Enabled || diet.MaxToolsPerTurn <= 0 {
		return 0
	}

	builtinSet := map[string]bool{
		"read":            true,
		"write":           true,
		"edit":            true,
		"multi_edit":      true,
		"multiedit":       true,
		"grep":            true,
		"glob":            true,
		"search":          true,
		"find":            true,
		"list":            true,
		"ls":              true,
		"bash":            true,
		"run_command":     true,
		"shell":           true,
		"tool_search":     true,
		"todowrite":       true,
		"todoread":        true,
		"patch":           true,
		"apply_patch":     true,
		"read_file":       true,
		"write_to_file":   true,
		"replace_in_file": true,
		"task":            true,
		"webfetch":        true,
		"question":        true,
		"skill":           true,
	}
	explicitSet := map[string]bool{
		"paged_scan_file": true,
	}
	for _, name := range diet.AlwaysKeepTools {
		if clean := strings.ToLower(strings.TrimSpace(name)); clean != "" {
			explicitSet[clean] = true
		}
	}

	hasDirectCodingTools := false
	for _, t := range rawTools {
		m, _ := t.(map[string]interface{})
		fn, _ := m["function"].(map[string]interface{})
		name, _ := fn["name"].(string)
		ln := strings.ToLower(strings.TrimSpace(name))
		if ln == "read" || ln == "edit" || ln == "bash" {
			hasDirectCodingTools = true
			break
		}
	}

	var qBuf strings.Builder
	if msgs, ok := generic["messages"].([]interface{}); ok {
		start := len(msgs) - 4
		if start < 0 {
			start = 0
		}
		for i := start; i < len(msgs); i++ {
			if m, ok := msgs[i].(map[string]interface{}); ok {
				qBuf.WriteString(extractText(m["content"]))
				qBuf.WriteByte(' ')
			}
		}
	}
	qTerms := make(map[string]bool)
	for _, w := range strings.FieldsFunc(strings.ToLower(qBuf.String()), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		if len(w) >= 3 {
			qTerms[w] = true
		}
	}

	type scoredTool struct {
		raw      interface{}
		name     string
		priority int // 2 = explicit, 1 = builtin coding tool, 0 = other
		score    int
		chars    int
	}
	list := make([]scoredTool, 0, len(rawTools))
	explicitCount := 0
	prunedChars := 0
	for _, t := range rawTools {
		rawBytes, _ := json.Marshal(t)
		m, _ := t.(map[string]interface{})
		fn, _ := m["function"].(map[string]interface{})
		name, _ := fn["name"].(string)
		desc, _ := fn["description"].(string)
		ln := strings.ToLower(strings.TrimSpace(name))

		// Drop OpenCode's sandboxed QuickJS "execute" wrapper when direct read/edit/bash tools exist.
		if ln == "execute" && hasDirectCodingTools && !explicitSet["execute"] {
			prunedChars += len(rawBytes)
			continue
		}

		prio := 0
		if explicitSet[ln] {
			prio = 2
			explicitCount++
		} else if builtinSet[ln] {
			prio = 1
		}
		score := 0
		toolTokens := strings.FieldsFunc(strings.ToLower(name+" "+desc), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		})
		for _, tt := range toolTokens {
			if qTerms[tt] {
				score++
			}
		}
		list = append(list, scoredTool{raw: t, name: name, priority: prio, score: score, chars: len(rawBytes)})
	}

	sort.SliceStable(list, func(i, j int) bool {
		if list[i].priority != list[j].priority {
			return list[i].priority > list[j].priority
		}
		return list[i].score > list[j].score
	})

	limit := diet.MaxToolsPerTurn
	if explicitCount > limit {
		limit = explicitCount
	}
	kept := make([]interface{}, 0, limit)
	for i, item := range list {
		if i < limit {
			kept = append(kept, item.raw)
		} else {
			prunedChars += item.chars
		}
	}
	generic["tools"] = kept
	return prunedChars / 3
}

// --- Loop Breaker (Non-Streaming + Streaming delta.tool_calls) ---

type LoopBreaker struct {
	mu     sync.Mutex
	recent []string
}

func NewLoopBreaker() *LoopBreaker {
	return &LoopBreaker{}
}

func normalizeToolHash(toolName, argsJSON string) string {
	norm := strings.ToLower(strings.TrimSpace(toolName)) + "|" + strings.Join(strings.Fields(argsJSON), " ")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:8])
}

func (lb *LoopBreaker) RecordAndCheckToolCall(toolName, argsJSON string, maxIdentical int) (bool, string) {
	if maxIdentical < 2 {
		maxIdentical = 2
	}
	h := normalizeToolHash(toolName, argsJSON)

	lb.mu.Lock()
	defer lb.mu.Unlock()
	lb.recent = append(lb.recent, h)
	if len(lb.recent) > 6 {
		lb.recent = lb.recent[len(lb.recent)-6:]
	}
	matches := 0
	for _, x := range lb.recent {
		if x == h {
			matches++
		}
	}
	if matches >= maxIdentical {
		return true, fmt.Sprintf("[paged-proxy loop circuit breaker] Identical tool call '%s' repeated %d times across recent turns. Stop repeating this action and choose a fundamentally different strategy.", toolName, matches)
	}
	return false, ""
}

func (lb *LoopBreaker) Reset() {
	lb.mu.Lock()
	lb.recent = nil
	lb.mu.Unlock()
}

type streamingToolSlot struct {
	id      string
	name    string
	args    strings.Builder
	checked bool
}

type StreamingToolLoopTracker struct {
	slots           map[int]*streamingToolSlot
	passSeenTools   map[string]bool
	Completed       [][2]string
	CompletedWithID [][3]string
}

func NewStreamingToolLoopTracker() *StreamingToolLoopTracker {
	return &StreamingToolLoopTracker{
		slots:         make(map[int]*streamingToolSlot),
		passSeenTools: make(map[string]bool),
	}
}

func (st *StreamingToolLoopTracker) ResetPass() {
	st.slots = make(map[int]*streamingToolSlot)
	st.passSeenTools = make(map[string]bool)
}

func (st *StreamingToolLoopTracker) IsSlotToolName(idx int, target string) bool {
	if slot, ok := st.slots[idx]; ok {
		return slot.name == target
	}
	return false
}

func (st *StreamingToolLoopTracker) SawToolInPass(target string) bool {
	if st.passSeenTools[target] {
		return true
	}
	for _, slot := range st.slots {
		if slot.name == target {
			return true
		}
	}
	return false
}

func (st *StreamingToolLoopTracker) SawNonTargetToolInPass(target string) bool {
	for name := range st.passSeenTools {
		if name != "" && name != target {
			return true
		}
	}
	for _, slot := range st.slots {
		if slot.name != "" && slot.name != target {
			return true
		}
	}
	return false
}

func (st *StreamingToolLoopTracker) IngestChunk(chunkJSON string, lb *LoopBreaker, maxIdentical int) (bool, string) {
	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Delta        struct {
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
	if json.Unmarshal([]byte(chunkJSON), &parsed) != nil || len(parsed.Choices) == 0 {
		return false, ""
	}
	ch := parsed.Choices[0]
	for _, tc := range ch.Delta.ToolCalls {
		slot, ok := st.slots[tc.Index]
		if !ok {
			slot = &streamingToolSlot{}
			st.slots[tc.Index] = slot
		}
		if tc.ID != "" {
			slot.id = tc.ID
		}
		if tc.Function.Name != "" {
			slot.name = tc.Function.Name
			st.passSeenTools[slot.name] = true
		}
		if tc.Function.Arguments != "" {
			slot.args.WriteString(tc.Function.Arguments)
		}
		if slot.name != "" && !slot.checked {
			argStr := strings.TrimSpace(slot.args.String())
			if strings.HasPrefix(argStr, "{") && strings.HasSuffix(argStr, "}") {
				var tmp interface{}
				if json.Unmarshal([]byte(argStr), &tmp) == nil {
					slot.checked = true
					tcID := slot.id
					if tcID == "" {
						tcID = fmt.Sprintf("call_paged_scan_%d", tc.Index)
					}
					st.Completed = append(st.Completed, [2]string{slot.name, argStr})
					st.CompletedWithID = append(st.CompletedWithID, [3]string{slot.name, argStr, tcID})

					if tripped, msg := lb.RecordAndCheckToolCall(slot.name, argStr, maxIdentical); tripped {
						return true, msg
					}
				}
			}
		}
	}
	if ch.FinishReason == "tool_calls" {
		for idx, slot := range st.slots {
			if slot.name != "" && !slot.checked {
				slot.checked = true
				tcID := slot.id
				if tcID == "" {
					tcID = fmt.Sprintf("call_paged_scan_%d", idx)
				}
				st.Completed = append(st.Completed, [2]string{slot.name, slot.args.String()})
				st.CompletedWithID = append(st.CompletedWithID, [3]string{slot.name, slot.args.String(), tcID})
				if tripped, msg := lb.RecordAndCheckToolCall(slot.name, slot.args.String(), maxIdentical); tripped {
					return true, msg
				}
			}
		}
		st.slots = make(map[int]*streamingToolSlot)
	}
	return false, ""
}

func (st *StreamingToolLoopTracker) FilterChunkForTool(chunkJSON, targetTool string) (filteredChunk string, suppressChunk bool, isToolCallsFinish bool) {
	var doc map[string]interface{}
	if json.Unmarshal([]byte(chunkJSON), &doc) != nil {
		return "", false, false
	}
	choices, ok := doc["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return "", false, false
	}
	ch0, ok := choices[0].(map[string]interface{})
	if !ok {
		return "", false, false
	}
	if fr, _ := ch0["finish_reason"].(string); fr == "tool_calls" {
		isToolCallsFinish = true
	}
	delta, _ := ch0["delta"].(map[string]interface{})
	if delta != nil {
		if rawTCs, ok := delta["tool_calls"].([]interface{}); ok && len(rawTCs) > 0 {
			var keptTCs []interface{}
			removedTarget := false
			for _, rawTC := range rawTCs {
				tcMap, ok := rawTC.(map[string]interface{})
				if !ok {
					keptTCs = append(keptTCs, rawTC)
					continue
				}
				idx := 0
				if idxF, ok := tcMap["index"].(float64); ok {
					idx = int(idxF)
				}
				tName := ""
				if fn, ok := tcMap["function"].(map[string]interface{}); ok {
					tName, _ = fn["name"].(string)
				}
				if tName == targetTool || st.IsSlotToolName(idx, targetTool) {
					removedTarget = true
					continue
				}
				keptTCs = append(keptTCs, rawTC)
			}
			if removedTarget {
				content, _ := delta["content"].(string)
				reasoning, _ := delta["reasoning_content"].(string)
				if len(keptTCs) == 0 && content == "" && reasoning == "" && !isToolCallsFinish {
					return "", true, false
				}
				if len(keptTCs) == 0 {
					delete(delta, "tool_calls")
				} else {
					delta["tool_calls"] = keptTCs
				}
				if isToolCallsFinish && st.SawToolInPass(targetTool) && !st.SawNonTargetToolInPass(targetTool) && content == "" && reasoning == "" {
					return "", true, true
				}
				out, err := json.Marshal(doc)
				if err == nil {
					return string(out), false, isToolCallsFinish
				}
			}
		}
	}
	if isToolCallsFinish && st.SawToolInPass(targetTool) && !st.SawNonTargetToolInPass(targetTool) {
		return "", true, true
	}
	return "", false, isToolCallsFinish
}

// --- Outgoing Tool-Call JSON Auto-Repair & XML <-> JSON Tool Bridge ---

var trailingCommaRegex = regexp.MustCompile(`,(\s*[}\]])`)

func RepairJSONString(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "{}"
	}
	fence := "\x60\x60\x60"
	if strings.HasPrefix(s, fence) {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		} else {
			s = strings.TrimPrefix(s, fence)
		}
		if end := strings.LastIndex(s, fence); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	// Escape raw newlines/tabs inside JSON strings.
	var sb strings.Builder
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			sb.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && inStr {
			sb.WriteByte(ch)
			escaped = true
			continue
		}
		if ch == '"' {
			inStr = !inStr
			sb.WriteByte(ch)
			continue
		}
		if inStr {
			if ch == '\n' {
				sb.WriteString(`\n`)
				continue
			}
			if ch == '\r' {
				sb.WriteString(`\r`)
				continue
			}
			if ch == '\t' {
				sb.WriteString(`\t`)
				continue
			}
		}
		sb.WriteByte(ch)
	}

	if inStr {
		sb.WriteByte('"')
	}
	rawClean := sb.String()
	var noTrail strings.Builder
	inStr = false
	escaped = false
	for i := 0; i < len(rawClean); i++ {
		ch := rawClean[i]
		if escaped {
			noTrail.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && inStr {
			noTrail.WriteByte(ch)
			escaped = true
			continue
		}
		if ch == '"' {
			inStr = !inStr
			noTrail.WriteByte(ch)
			continue
		}
		if !inStr && ch == ',' {
			j := i + 1
			for j < len(rawClean) && (rawClean[j] == ' ' || rawClean[j] == '\t' || rawClean[j] == '\n' || rawClean[j] == '\r') {
				j++
			}
			if j == len(rawClean) || rawClean[j] == '}' || rawClean[j] == ']' {
				continue
			}
		}
		noTrail.WriteByte(ch)
	}
	s = noTrail.String()

	// Balance missing closing braces/brackets.
	var stack []byte
	inStr = false
	escaped = false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inStr {
			escaped = true
			continue
		}
		if ch == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch ch {
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) > 0 && stack[len(stack)-1] == ch {
				stack = stack[:len(stack)-1]
			}
		}
	}
	for i := len(stack) - 1; i >= 0; i-- {
		s += string(stack[i])
	}
	return s
}

var xmlTagPairRegex = regexp.MustCompile(`(?s)<([A-Za-z_][A-Za-z0-9_-]*)>(.*?)</([A-Za-z_][A-Za-z0-9_-]*)>`)

var commonHTMLTags = map[string]bool{
	"html": true, "head": true, "body": true, "div": true, "span": true,
	"section": true, "article": true, "header": true, "footer": true, "nav": true,
	"main": true, "table": true, "thead": true, "tbody": true, "tr": true,
	"td": true, "th": true, "ul": true, "ol": true, "li": true, "p": true,
	"a": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"pre": true, "code": true, "form": true, "label": true, "select": true,
	"option": true, "details": true, "summary": true, "svg": true, "path": true,
	"script": true, "style": true,
}

func ParseXMLToolCalls(content string, allowedTools ...string) ([]interface{}, string) {
	cleaned := content
	for {
		s := strings.Index(cleaned, "<think>")
		e := strings.Index(cleaned, "</think>")
		if s >= 0 && e > s {
			cleaned = cleaned[:s] + cleaned[e+len("</think>"):]
			continue
		}
		break
	}
	var allowed map[string]bool
	if len(allowedTools) > 0 {
		allowed = make(map[string]bool, len(allowedTools))
		for _, t := range allowedTools {
			allowed[strings.ToLower(strings.TrimSpace(t))] = true
		}
	}
	var calls []interface{}
	var consumedRanges [][2]int
	pos := 0
	for pos < len(cleaned) {
		lt := strings.IndexByte(cleaned[pos:], '<')
		if lt < 0 {
			break
		}
		startIdx := pos + lt
		gt := strings.IndexByte(cleaned[startIdx:], '>')
		if gt < 0 {
			break
		}
		tagName := strings.TrimSpace(cleaned[startIdx+1 : startIdx+gt])
		lowTag := strings.ToLower(tagName)
		if tagName == "" || strings.HasPrefix(tagName, "/") || strings.ContainsAny(tagName, " \t\n\r<>") || lowTag == "think" || commonHTMLTags[lowTag] || (allowed != nil && !allowed[lowTag]) {
			pos = startIdx + gt + 1
			continue
		}
		closeToken := "</" + tagName + ">"
		closeRel := strings.Index(cleaned[startIdx+gt+1:], closeToken)
		if closeRel < 0 {
			pos = startIdx + gt + 1
			continue
		}
		innerStart := startIdx + gt + 1
		innerEnd := innerStart + closeRel
		endIdx := innerEnd + len(closeToken)
		inner := cleaned[innerStart:innerEnd]

		subMatches := xmlTagPairRegex.FindAllStringSubmatch(inner, -1)
		args := make(map[string]interface{})
		for _, sm := range subMatches {
			if sm[1] == sm[3] {
				args[sm[1]] = strings.TrimSpace(sm[2])
			}
		}
		if len(args) > 0 {
			argBytes, _ := json.Marshal(args)
			calls = append(calls, map[string]interface{}{
				"id":   fmt.Sprintf("xml_tc_%d", len(calls)+1),
				"type": "function",
				"function": map[string]interface{}{
					"name":      tagName,
					"arguments": string(argBytes),
				},
			})
			consumedRanges = append(consumedRanges, [2]int{startIdx, endIdx})
			pos = endIdx
			continue
		}
		pos = startIdx + gt + 1
	}
	if len(calls) == 0 {
		return nil, content
	}
	var rem strings.Builder
	cursor := 0
	for _, r := range consumedRanges {
		if r[0] > cursor {
			rem.WriteString(cleaned[cursor:r[0]])
		}
		cursor = r[1]
	}
	if cursor < len(cleaned) {
		rem.WriteString(cleaned[cursor:])
	}
	return calls, strings.TrimSpace(rem.String())
}

func FormatToolCallsToXML(toolCalls []interface{}) string {
	var sb strings.Builder
	for _, rawTC := range toolCalls {
		tc, ok := rawTC.(map[string]interface{})
		if !ok {
			continue
		}
		fn, ok := tc["function"].(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		if name == "" {
			continue
		}
		argStr, _ := fn["arguments"].(string)
		repaired := RepairJSONString(argStr)
		var args map[string]interface{}
		_ = json.Unmarshal([]byte(repaired), &args)
		sb.WriteString("<" + name + ">\n")
		keys := make([]string, 0, len(args))
		for k := range args {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sb.WriteString(fmt.Sprintf("  <%s>%v</%s>\n", k, args[k], k))
		}
		sb.WriteString("</" + name + ">\n")
	}
	return strings.TrimSpace(sb.String())
}

func ApplyOutgoingToolBridgeAndRepair(rawResp []byte, bridgeMode string, hasJSONResponseFormat bool, allowedTools ...string) []byte {
	var doc map[string]interface{}
	if json.Unmarshal(rawResp, &doc) != nil {
		return rawResp
	}
	choices, ok := doc["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return rawResp
	}
	ch0, ok := choices[0].(map[string]interface{})
	if !ok {
		return rawResp
	}
	msg, ok := ch0["message"].(map[string]interface{})
	if !ok {
		return rawResp
	}

	modified := false
	content, _ := msg["content"].(string)
	if hasJSONResponseFormat && strings.TrimSpace(content) != "" {
		repaired := RepairJSONString(content)
		if repaired != content {
			msg["content"] = repaired
			content = repaired
			modified = true
		}
	}

	if tcs, ok := msg["tool_calls"].([]interface{}); ok && len(tcs) > 0 {
		for _, rawTC := range tcs {
			if tc, ok := rawTC.(map[string]interface{}); ok {
				if fn, ok := tc["function"].(map[string]interface{}); ok {
					if args, ok := fn["arguments"].(string); ok {
						repaired := RepairJSONString(args)
						if repaired != args {
							fn["arguments"] = repaired
							modified = true
						}
					}
				}
			}
		}
		if bridgeMode == "json_to_xml" {
			xmlText := FormatToolCallsToXML(tcs)
			if xmlText != "" {
				if content != "" {
					msg["content"] = content + "\n" + xmlText
				} else {
					msg["content"] = xmlText
				}
				delete(msg, "tool_calls")
				ch0["finish_reason"] = "stop"
				modified = true
			}
		}
	} else if (bridgeMode == "auto" || bridgeMode == "xml_to_json") && strings.Contains(content, "<") {
		if calls, rem := ParseXMLToolCalls(content, allowedTools...); len(calls) > 0 {
			msg["tool_calls"] = calls
			msg["content"] = rem
			ch0["finish_reason"] = "tool_calls"
			modified = true
		}
	}

	if !modified {
		return rawResp
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return rawResp
	}
	return out
}