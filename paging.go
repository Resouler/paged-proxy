package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

type ChatMessage struct {
	Role       string        `json:"role"`
	Content    interface{}   `json:"content"`
	Name       string        `json:"name,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	ToolCalls  []interface{} `json:"tool_calls,omitempty"`
}

type ChatRequest struct {
	Model              string                 `json:"model"`
	Messages           []ChatMessage          `json:"messages"`
	MaxTokens          int                    `json:"max_tokens,omitempty"`
	Temperature        *float64               `json:"temperature,omitempty"`
	Stream             bool                   `json:"stream,omitempty"`
	Tools              []interface{}          `json:"tools,omitempty"`
	ChatTemplateKwargs map[string]interface{} `json:"chat_template_kwargs,omitempty"`
}

type ChatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role             string        `json:"role"`
			Content          string        `json:"content"`
			ReasoningContent string        `json:"reasoning_content"`
			ToolCalls        []interface{} `json:"tool_calls,omitempty"`
		} `json:"message"`
	} `json:"choices"`
}

func extractText(content interface{}) string {
	switch v := content.(type) {
	case string:
		return v
	case []interface{}:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func separateDocAndQuestion(raw string, pageChars int) (string, string) {
	norm := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if norm == "" {
		return "", "Summarize and extract the key details from this document."
	}
	fence := "\n\x60\x60\x60"
	if fenceAt := strings.LastIndex(norm, fence); fenceAt > len(norm)/2 {
		afterFence := strings.TrimSpace(norm[fenceAt+4:])
		if len(afterFence) > 0 && len(afterFence) < 2000 {
			return strings.TrimSpace(norm[:fenceAt+4]), afterFence
		}
	}
	firstBreak := strings.Index(norm, "\n\n")
	lastBreak := strings.LastIndex(norm, "\n\n")
	if firstBreak > 0 && firstBreak < 1000 && lastBreak > firstBreak {
		head := strings.TrimSpace(norm[:firstBreak])
		tail := strings.TrimSpace(norm[lastBreak+2:])
		if len(head) > 0 && (strings.HasSuffix(tail, "}") || strings.HasSuffix(tail, ";") || strings.HasSuffix(tail, "*/")) {
			return strings.TrimSpace(norm[firstBreak+2:]), head
		}
	}
	if lastBreak > pageChars/2 && len(norm)-lastBreak < 2000 {
		tail := strings.TrimSpace(norm[lastBreak+2:])
		if len(tail) > 0 {
			return strings.TrimSpace(norm[:lastBreak]), tail
		}
	}
	return norm, "Summarize and extract the key details from this document."
}

func splitPages(text string, pageChars, overlapChars int) []string {
	var pages []string
	n := len(text)
	if n == 0 || pageChars <= 0 {
		return pages
	}
	if overlapChars < 0 {
		overlapChars = 0
	}
	if overlapChars >= pageChars {
		overlapChars = pageChars / 10
	}
	for start := 0; start < n; {
		end := start + pageChars
		if end >= n {
			pages = append(pages, text[start:n])
			break
		}
		snapFloor := end - 2000
		if minSpan := start + (pageChars*3)/4; snapFloor < minSpan {
			snapFloor = minSpan
		}
		if nl := strings.LastIndexByte(text[snapFloor:end], '\n'); nl >= 0 {
			end = snapFloor + nl + 1
		} else {
			for end > start+4 && !utf8.RuneStart(text[end]) {
				end--
			}
		}
		pages = append(pages, text[start:end])
		nextStart := end - overlapChars
		if nextStart <= start {
			nextStart = end
		} else if nl := strings.IndexByte(text[nextStart:end], '\n'); nl >= 0 && nextStart+nl+1 < end {
			nextStart += nl + 1
		} else {
			for nextStart < end && !utf8.RuneStart(text[nextStart]) {
				nextStart++
			}
		}
		start = nextStart
	}
	return pages
}

func extractPinnedSystem(msgs []ChatMessage, maxPinnedChars int) string {
	if maxPinnedChars <= 0 {
		maxPinnedChars = 3000
	}
	var sysParts []string
	for _, m := range msgs {
		if strings.EqualFold(m.Role, "system") {
			if t := strings.TrimSpace(extractText(m.Content)); t != "" {
				sysParts = append(sysParts, t)
			}
		}
	}
	joined := strings.Join(sysParts, "\n\n")
	if len(joined) <= maxPinnedChars {
		return joined
	}
	cut := maxPinnedChars
	if nl := strings.LastIndexByte(joined[:cut], '\n'); nl > maxPinnedChars/2 {
		cut = nl
	} else {
		for cut > 0 && !utf8.RuneStart(joined[cut]) {
			cut--
		}
	}
	return strings.TrimSpace(joined[:cut])
}

func effectivePageBudget(basePageChars, pinnedChars int) int {
	if pinnedChars <= 0 {
		return basePageChars
	}
	shrunk := basePageChars - int(math.Ceil(1.25*float64(pinnedChars)))
	floor := 8000
	if basePageChars < floor {
		floor = basePageChars / 2
	}
	if shrunk < floor {
		return floor
	}
	return shrunk
}

func selectRelevantPages(pages []string, question string, maxHitPages int) []int {
	if len(pages) == 0 {
		return nil
	}
	if maxHitPages == 0 {
		all := make([]int, len(pages))
		for i := range pages {
			all[i] = i
		}
		return all
	}
	stopWords := map[string]bool{
		"extract": true, "exact": true, "verbatim": true, "code": true, "block": true,
		"for": true, "the": true, "and": true, "with": true, "from": true, "this": true,
		"that": true, "what": true, "where": true, "how": true, "find": true, "show": true,
		"please": true, "lines": true, "file": true, "cpp": true, "function": true,
		"return": true, "struct": true, "class": true, "const": true, "void": true,
		"string": true, "value": true, "error": true, "check": true, "change": true,
		"update": true, "explain": true, "describe": true, "using": true, "which": true,
		"into": true, "about": true, "between": true, "does": true, "have": true,
		"will": true, "should": true, "could": true, "would": true, "make": true,
		"only": true, "need": true, "there": true, "their": true, "these": true,
	}
	words := strings.FieldsFunc(question, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	seen := make(map[string]bool)
	var keywords []string
	for _, w := range words {
		lw := strings.ToLower(w)
		if stopWords[lw] || seen[lw] {
			continue
		}
		isAcronymOrSymbol := len(w) >= 2 && (w == strings.ToUpper(w) || strings.ContainsRune(w, '_'))
		if len(w) >= 4 || isAcronymOrSymbol {
			seen[lw] = true
			keywords = append(keywords, w)
		}
	}
	if len(keywords) > 0 {
		pagesLower := make([]string, len(pages))
		df := make([]int, len(keywords))
		for i, p := range pages {
			pagesLower[i] = strings.ToLower(p)
		}
		for k, kw := range keywords {
			lkw := strings.ToLower(kw)
			for i := range pages {
				if strings.Contains(pagesLower[i], lkw) {
					df[k]++
				}
			}
		}
		type scoredFloat struct {
			idx   int
			score float64
		}
		var scored []scoredFloat
		nPages := float64(len(pages))
		for i, p := range pages {
			score, distinct, pLow := 0.0, 0, pagesLower[i]
			for k, kw := range keywords {
				if df[k] == 0 {
					continue
				}
				idf := math.Log(1.0 + nPages/float64(1+df[k]))
				lkw := strings.ToLower(kw)
				cntLow := strings.Count(pLow, lkw)
				if cntLow == 0 {
					continue
				}
				distinct++
				if cntExact := strings.Count(p, kw); cntExact > 0 {
					score += (1.0 + math.Log(float64(cntExact))) * 2.0 * idf
				} else {
					score += (1.0 + math.Log(float64(cntLow))) * 0.8 * idf
				}
			}
			if distinct > 0 {
				scored = append(scored, scoredFloat{idx: i, score: score + 2.5*float64(distinct)})
			}
		}
		if len(scored) > 0 {
			sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
			limit := len(scored)
			if limit > maxHitPages {
				limit = maxHitPages
			}
			chosen := make([]int, limit)
			for i := 0; i < limit; i++ {
				chosen[i] = scored[i].idx
			}
			sort.Ints(chosen)
			return chosen
		}
	}
	if len(pages) <= maxHitPages {
		all := make([]int, len(pages))
		for i := range pages {
			all[i] = i
		}
		return all
	}
	if maxHitPages <= 1 {
		return []int{0}
	}
	chosen := make([]int, 0, maxHitPages)
	for i := 0; i < maxHitPages; i++ {
		idx := (i * (len(pages) - 1)) / (maxHitPages - 1)
		if len(chosen) == 0 || chosen[len(chosen)-1] != idx {
			chosen = append(chosen, idx)
		}
	}
	return chosen
}

func buildCacheStablePagePrompt(prefix, pinnedSys, pageText, question string, pageIdx, totalPages int) string {
	sum := sha256.Sum256([]byte(pageText))
	pageTag := hex.EncodeToString(sum[:4])
	var sb strings.Builder
	if pinnedSys != "" {
		sb.WriteString("=== PINNED CONTEXT ===\n")
		sb.WriteString(pinnedSys)
		sb.WriteString("\n=== END PINNED CONTEXT ===\n\n")
	}
	sb.WriteString("You are scanning a document page.\n")
	sb.WriteString(prefix)
	sb.WriteString(fmt.Sprintf("\n\n=== PAGE [%s] ===\n%s\n=== END PAGE ===\n\n", pageTag, pageText))
	sb.WriteString(fmt.Sprintf("Location: Page %d/%d\nQuestion: %s", pageIdx, totalPages, question))
	return sb.String()
}

func cleanPageAnswer(content, reasoning string) (string, bool) {
	ans := strings.TrimSpace(content)
	for {
		start := strings.Index(ans, "<think>")
		end := strings.Index(ans, "</think>")
		if start >= 0 && end > start {
			ans = strings.TrimSpace(ans[:start] + ans[end+len("</think>"):])
			continue
		}
		break
	}
	if ans == "" {
		if strings.TrimSpace(reasoning) != "" {
			log.Printf("[paged-proxy] page returned empty content with reasoning only; skipping")
		}
		return "", false
	}
	upper := strings.ToUpper(ans)
	if upper == "NONE" || strings.HasPrefix(upper, "NONE\n") || strings.HasPrefix(upper, "NONE.") {
		return "", false
	}
	return ans, true
}

func collectUserDocsAndScrub(msgs []interface{}, parsed []ChatMessage, pageChars int) ([]string, int) {
	lastIdx := len(parsed) - 1
	var docs []string
	for i := 0; i < lastIdx; i++ {
		if !strings.EqualFold(parsed[i].Role, "user") {
			continue
		}
		msgText := extractText(parsed[i].Content)
		if len(msgText) > pageChars {
			docText, priorQ := separateDocAndQuestion(msgText, pageChars)
			docs = append(docs, docText)
			if m, ok := msgs[i].(map[string]interface{}); ok {
				replaceTextPreservingImages(m, fmt.Sprintf("[Large document (%d chars) attached earlier for query: %s]", len(docText), priorQ))
			}
		}
	}
	return docs, lastIdx
}

func queryPage(cfg ProxyConfig, backendURL, model, pinnedSys string, pageIdx, totalPages int, pageText, question string) string {
	temp := cfg.Temperature
	prompt := buildCacheStablePagePrompt(cfg.PagePromptPrefix, pinnedSys, pageText, question, pageIdx, totalPages)
	reqBody := ChatRequest{
		Model:       model,
		Messages:    []ChatMessage{{Role: "user", Content: prompt}},
		MaxTokens:   cfg.PageMaxTokens,
		Temperature: &temp,
		Stream:      false,
	}
	if cfg.DisablePageThink {
		reqBody.ChatTemplateKwargs = map[string]interface{}{"enable_thinking": false}
	}
	raw, _ := json.Marshal(reqBody)
	client := &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second}
	resp, err := client.Post(strings.TrimRight(backendURL, "/")+"/v1/chat/completions", "application/json", bytes.NewReader(raw))
	if err != nil {
		log.Printf("[paged-proxy] page %d/%d error (%s): %v", pageIdx, totalPages, backendURL, err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		log.Printf("[paged-proxy] page %d/%d HTTP %d: %s", pageIdx, totalPages, resp.StatusCode, strings.TrimSpace(string(errBody)))
		return ""
	}
	var parsed ChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil || len(parsed.Choices) == 0 {
		return ""
	}
	ans, ok := cleanPageAnswer(parsed.Choices[0].Message.Content, parsed.Choices[0].Message.ReasoningContent)
	if !ok {
		return ""
	}
	return fmt.Sprintf("--- Relevant Extract from Page %d/%d ---\n%s", pageIdx, totalPages, ans)
}

func sweepPagesConcurrent(cfg ProxyConfig, pm *PageManager, model, pinnedSys string, allPages []string, targetIndices []int, question string) ([]string, int) {
	backends := cfg.ActiveBackends()
	if len(backends) == 0 {
		backends = []string{cfg.Backend}
	}
	results := make([]string, len(targetIndices))
	if len(backends) == 1 {
		for pos, idx := range targetIndices {
			pm.RegisterPage(fmt.Sprintf("page_%d/%d", idx+1, len(allPages)), allPages[idx], 0, false, cfg)
			results[pos] = queryPage(cfg, backends[0], model, pinnedSys, idx+1, len(allPages), allPages[idx], question)
		}
	} else {
		var wg sync.WaitGroup
		sem := make(chan struct{}, len(backends))
		for pos, idx := range targetIndices {
			wg.Add(1)
			go func(p, pageIdx int, be string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				pm.RegisterPage(fmt.Sprintf("page_%d/%d", pageIdx+1, len(allPages)), allPages[pageIdx], p%len(backends), false, cfg)
				results[p] = queryPage(cfg, be, model, pinnedSys, pageIdx+1, len(allPages), allPages[pageIdx], question)
			}(pos, idx, backends[pos%len(backends)])
		}
		wg.Wait()
	}

	var hits []string
	totalLen := 0
	for _, r := range results {
		if r == "" {
			continue
		}
		if totalLen+len(r) > cfg.MaxMergeChars {
			break
		}
		hits = append(hits, r)
		totalLen += len(r)
	}
	return hits, totalLen
}

// --- Modular Profiles & Proportional n_ctx Scaling ---

func ResolveProfile(cfg ProxyConfig, modelName string) (string, ModelProfile) {
	if strings.TrimSpace(modelName) != "" {
		var keys []string
		for k := range cfg.Profiles {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			prof := cfg.Profiles[k]
			if strings.TrimSpace(prof.ModelMatchRegex) == "" {
				continue
			}
			if re, err := regexp.Compile(prof.ModelMatchRegex); err == nil && re.MatchString(modelName) {
				if prof.CharsPerToken <= 0 {
					prof.CharsPerToken = 3.2
				}
				return k, prof
			}
		}
	}
	if p, ok := cfg.Profiles[cfg.ActiveProfile]; ok {
		if p.CharsPerToken <= 0 {
			p.CharsPerToken = 3.2
		}
		return cfg.ActiveProfile, p
	}
	return "bonsai-27b-8gb", defaultModelProfiles()["bonsai-27b-8gb"]
}

func EstimateTokensWithProfile(text string, prof ModelProfile) int {
	if text == "" {
		return 0
	}
	cpt := prof.CharsPerToken
	if cpt <= 0 {
		cpt = 3.2
	}
	return int(math.Ceil(float64(len(text)) / cpt))
}

func ProportionalVirtualPool(attWindow, multiplier int) int {
	if attWindow <= 0 {
		attWindow = 16384
	}
	if multiplier <= 0 {
		multiplier = 16
	}
	return attWindow * multiplier
}

func ShouldSmartBypass(estTokens, attWindow int) bool {
	if attWindow <= 0 {
		attWindow = 16384
	}
	return estTokens > 0 && float64(estTokens) <= float64(attWindow)*0.75
}

func DetectBackendNCtx(ctx context.Context, backendURL string) int {
	base := strings.TrimRight(strings.TrimSpace(backendURL), "/")
	if base == "" || base == "auto" {
		return 16384
	}
	client := &http.Client{Timeout: 2 * time.Second}
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/props", nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			var props struct {
				DefaultGenerationSettings struct {
					NCtx int `json:"n_ctx"`
				} `json:"default_generation_settings"`
				NCtx int `json:"n_ctx"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&props)
			resp.Body.Close()
			if props.DefaultGenerationSettings.NCtx > 0 {
				return props.DefaultGenerationSettings.NCtx
			}
			if props.NCtx > 0 {
				return props.NCtx
			}
		}
	}
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/slots", nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			var slots []struct {
				NCtx int `json:"n_ctx"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&slots)
			resp.Body.Close()
			if len(slots) > 0 && slots[0].NCtx > 0 {
				return slots[0].NCtx
			}
		}
	}
	return 16384
}

// --- Multi-Workspace Page 0, Brief Continuity, Undo Snapshots, Two-Tier Paging ---

type VirtualPage struct {
	ID             string    `json:"id"`
	Hash           string    `json:"hash"`
	WorkspaceID    string    `json:"workspace_id,omitempty"`
	Label          string    `json:"label"`
	Chars          int       `json:"chars"`
	EstTokens      int       `json:"est_tokens"`
	PrefixTokens   int       `json:"prefix_tokens"`
	SlotID         int       `json:"slot_id"`
	Tier           string    `json:"tier"` // pinned | hot_ram | cold_disk | evicted
	ColdPath       string    `json:"cold_path,omitempty"`
	Pinned         bool      `json:"pinned"`
	Hits           uint64    `json:"hits"`
	LastUsed       time.Time `json:"last_used"`
	RollingSummary string    `json:"rolling_summary,omitempty"`
	FilePaths      []string  `json:"file_paths,omitempty"`
	Identifiers    []string  `json:"identifiers,omitempty"`
	rawData        []byte
}

type KVCheckpoint struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	PageID    string    `json:"page_id"`
	Tokens    int       `json:"tokens"`
	SlotFile  string    `json:"slot_file"`
}

type WorkspacePool struct {
	WorkspaceID  string    `json:"workspace_id"`
	Page0ID      string    `json:"page0_id"`
	Page0Hash    string    `json:"page0_hash"`
	Page0Tokens  int       `json:"page0_tokens"`
	LatestPageID string    `json:"latest_page_id"`
	LastUsed     time.Time `json:"last_used"`
}

type WorkspaceBrief struct {
	WorkspaceID     string    `json:"workspace_id"`
	LastActiveFiles []string  `json:"last_active_files"`
	Last3Decisions  []string  `json:"last_3_decisions"`
	LatestPageID    string    `json:"latest_page_id"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type UndoSnapshot struct {
	ID         string    `json:"id"`
	FilePath   string    `json:"file_path"`
	BackupPath string    `json:"backup_path"`
	CreatedAt  time.Time `json:"created_at"`
	SizeBytes  int64     `json:"size_bytes"`
}

type PrebakedFileInfo struct {
	Path        string `json:"path"`
	Tokens      int    `json:"tokens"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Status      string `json:"status"`
}

type PageManager struct {
	mu                 sync.RWMutex
	pagesDir           string
	undoDir            string
	briefPath          string
	pages              map[string]*VirtualPage
	order              []string
	workspaces         map[string]*WorkspacePool
	wsOrder            []string
	briefs             map[string]WorkspaceBrief
	undoSnapshots      []UndoSnapshot
	prebakedFiles      map[string]PrebakedFileInfo
	readAheadCache     map[string]string
	page0ID            string
	page0Hash          string
	page0Tokens        int
	activePageID       string
	activeWorkDir      string
	symbols            map[string][]string
	checkpoints        map[string]KVCheckpoint
	totalVirtualTokens int
	scrubber           func(string) string
	lastSinkChars      atomic.Int64
	lastWindowChars    atomic.Int64
	prebakeCount       atomic.Uint64
	fullWriteGuards    atomic.Uint64
	symbolBounces      atomic.Uint64
	tracebacksCleaned  atomic.Uint64
}

func NewPageManager(pagesDir string) *PageManager {
	if strings.TrimSpace(pagesDir) == "" {
		pagesDir = "pages"
	}
	_ = os.MkdirAll(pagesDir, 0755)
	undoDir := ".paged_proxy_undo"
	briefPath := filepath.Join(pagesDir, "workspace_brief.json")
	pm := &PageManager{
		pagesDir:       pagesDir,
		undoDir:        undoDir,
		briefPath:      briefPath,
		pages:          make(map[string]*VirtualPage),
		workspaces:     make(map[string]*WorkspacePool),
		briefs:         make(map[string]WorkspaceBrief),
		prebakedFiles:  make(map[string]PrebakedFileInfo),
		readAheadCache: make(map[string]string),
		symbols:        make(map[string][]string),
		checkpoints:    make(map[string]KVCheckpoint),
	}
	pm.loadBriefsLocked()
	return pm
}

func (pm *PageManager) SetScrubber(fn func(string) string) {
	pm.mu.Lock()
	pm.scrubber = fn
	pm.mu.Unlock()
}

func (pm *PageManager) DataDir() string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.pagesDir
}

func (pm *PageManager) ScrubText(s string) string {
	pm.mu.RLock()
	fn := pm.scrubber
	pm.mu.RUnlock()
	if fn != nil {
		return fn(s)
	}
	return ScrubSecretRegexes(s)
}

func (pm *PageManager) scrubLocked(s string) string {
	if pm.scrubber != nil {
		return pm.scrubber(s)
	}
	return ScrubSecretRegexes(s)
}

func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	return int(math.Ceil(float64(len(text)) / 3.2))
}

func DeriveWorkspaceID(headerSessionID, pinnedSys string) string {
	if strings.TrimSpace(headerSessionID) != "" {
		sum := sha256.Sum256([]byte("session:" + strings.TrimSpace(headerSessionID)))
		return "ws_" + hex.EncodeToString(sum[:6])
	}
	if strings.TrimSpace(pinnedSys) != "" {
		sum := sha256.Sum256([]byte(strings.TrimSpace(pinnedSys)))
		return "ws_" + hex.EncodeToString(sum[:6])
	}
	return "ws_default"
}

func (pm *PageManager) loadBriefsLocked() {
	data, err := os.ReadFile(pm.briefPath)
	if err != nil {
		return
	}
	var m map[string]WorkspaceBrief
	if json.Unmarshal(data, &m) == nil && m != nil {
		pm.briefs = m
	}
}

func (pm *PageManager) saveBriefsLocked() {
	raw, err := json.MarshalIndent(pm.briefs, "", "  ")
	if err == nil {
		_ = os.WriteFile(pm.briefPath, []byte(pm.scrubLocked(string(raw))), 0644)
	}
}

func (pm *PageManager) RecordWorkspaceActivity(wsID string, files []string, decision, latestPageID string) {
	if strings.TrimSpace(wsID) == "" {
		wsID = "ws_default"
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	b := pm.briefs[wsID]
	b.WorkspaceID = wsID
	if latestPageID != "" {
		b.LatestPageID = latestPageID
	}
	seen := make(map[string]bool)
	for _, f := range b.LastActiveFiles {
		seen[f] = true
	}
	for _, f := range files {
		if f != "" && !seen[f] {
			seen[f] = true
			b.LastActiveFiles = append(b.LastActiveFiles, f)
		}
	}
	if len(b.LastActiveFiles) > 8 {
		b.LastActiveFiles = b.LastActiveFiles[len(b.LastActiveFiles)-8:]
	}
	if d := strings.TrimSpace(decision); d != "" {
		if len(d) > 120 {
			d = d[:120]
		}
		b.Last3Decisions = append(b.Last3Decisions, pm.scrubLocked(d))
		if len(b.Last3Decisions) > 3 {
			b.Last3Decisions = b.Last3Decisions[len(b.Last3Decisions)-3:]
		}
	}
	b.UpdatedAt = time.Now()
	pm.briefs[wsID] = b
	pm.saveBriefsLocked()
}

func (pm *PageManager) BuildContinuityAnchor(wsID string) string {
	pm.mu.RLock()
	b, ok := pm.briefs[wsID]
	pm.mu.RUnlock()
	if !ok || (len(b.LastActiveFiles) == 0 && len(b.Last3Decisions) == 0 && b.LatestPageID == "") {
		return ""
	}
	anchor := fmt.Sprintf("[Continuity Anchor ws=%s | files=%s | decisions=%s | page=%s]",
		wsID,
		strings.Join(b.LastActiveFiles, ","),
		strings.Join(b.Last3Decisions, " ; "),
		b.LatestPageID,
	)
	if len(anchor) > 480 { // <= ~150 tokens
		anchor = anchor[:480] + "]"
	}
	return anchor
}

var workDirLineRegex = regexp.MustCompile(`(?im)(?:^|[-*•>\s])(?:working[_ ]directory|workspace(?:[_ ]root|[_ ]path)?|project[_ ]root|current[_ ]directory|directory|cwd)\s*[:=>]\s*([^\r\n<]+)`)
var winAbsDirRegex = regexp.MustCompile(`(?i)([a-z]:\\(?:[^\\/:*?"<>|\r\n]+\\)*[^\\/:*?"<>|\r\n]+)`)

func extractWorkspaceDir(prefixText string) string {
	for _, m := range workDirLineRegex.FindAllStringSubmatch(prefixText, -1) {
		if len(m) > 1 {
			dir := strings.TrimSpace(strings.Trim(m[1], "\"'`<>"))
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				return filepath.Clean(dir)
			}
		}
	}
	for _, m := range winAbsDirRegex.FindAllStringSubmatch(prefixText, -1) {
		if len(m) > 1 {
			cand := filepath.Clean(strings.TrimSpace(m[1]))
			if info, err := os.Stat(cand); err == nil {
				if info.IsDir() {
					return cand
				}
				return filepath.Dir(cand)
			}
		}
	}
	return ""
}

func (pm *PageManager) resolveWorkPath(filePath string) string {
	cleaned := cleanToolPathArg(filePath)
	if cleaned == "" {
		return ""
	}
	clean := filepath.Clean(cleaned)
	isWinDriveAbs := len(clean) >= 3 && ((clean[0] >= 'a' && clean[0] <= 'z') || (clean[0] >= 'A' && clean[0] <= 'Z')) && clean[1] == ':' && (clean[2] == '\\' || clean[2] == '/')
	if filepath.IsAbs(clean) || isWinDriveAbs {
		return clean
	}
	pm.mu.RLock()
	wd := pm.activeWorkDir
	pm.mu.RUnlock()
	if wd != "" {
		return filepath.Join(wd, clean)
	}
	return clean
}

func (pm *PageManager) EnsurePage0(prefixText string, cfg ProxyConfig) (int, bool) {
	return pm.EnsureWorkspacePage0("ws_default", prefixText, cfg)
}

func (pm *PageManager) EnsureWorkspacePage0(wsID, prefixText string, cfg ProxyConfig) (int, bool) {
	if strings.TrimSpace(wsID) == "" {
		wsID = "ws_default"
	}
	sum := sha256.Sum256([]byte(prefixText))
	h := hex.EncodeToString(sum[:])
	toks := EstimateTokens(prefixText)

	maxWS := cfg.MaxCachedWorkspaces
	if maxWS <= 0 {
		maxWS = 4
	}

	pm.mu.Lock()
	if wd := extractWorkspaceDir(prefixText); wd != "" {
		pm.activeWorkDir = wd
	}
	ws, exists := pm.workspaces[wsID]
	if exists && ws.Page0Hash == h && ws.Page0ID != "" {
		ws.LastUsed = time.Now()
		if p0, ok := pm.pages[ws.Page0ID]; ok {
			p0.Hits++
			p0.LastUsed = time.Now()
		}
		pm.page0ID = ws.Page0ID
		pm.page0Hash = ws.Page0Hash
		pm.page0Tokens = ws.Page0Tokens
		pm.mu.Unlock()
		return toks, false
	}

	if exists && ws.Page0ID != "" {
		if old, ok := pm.pages[ws.Page0ID]; ok {
			pm.totalVirtualTokens -= old.EstTokens
			delete(pm.pages, ws.Page0ID)
		}
	}

	id := "page0_" + wsID + "_" + h[:8]
	p0 := &VirtualPage{
		ID:             id,
		Hash:           h,
		WorkspaceID:    wsID,
		Label:          fmt.Sprintf("Page 0 (%s Pinned Prefix)", wsID),
		Chars:          len(prefixText),
		EstTokens:      toks,
		SlotID:         0,
		Tier:           "pinned",
		Pinned:         true,
		Hits:           1,
		LastUsed:       time.Now(),
		RollingSummary: "Pinned system instructions and workspace symbol ledger",
		rawData:        []byte(prefixText),
	}
	pm.pages[id] = p0
	pm.page0ID = id
	pm.page0Hash = h
	pm.page0Tokens = toks
	pm.totalVirtualTokens += toks

	if !exists {
		ws = &WorkspacePool{WorkspaceID: wsID}
		pm.workspaces[wsID] = ws
		pm.wsOrder = append(pm.wsOrder, wsID)
	}
	ws.Page0ID = id
	ws.Page0Hash = h
	ws.Page0Tokens = toks
	ws.LastUsed = time.Now()

	// Enforce max_cached_workspaces LRU eviction.
	for len(pm.wsOrder) > maxWS {
		oldestID := pm.wsOrder[0]
		pm.wsOrder = pm.wsOrder[1:]
		if oldestID == wsID {
			pm.wsOrder = append(pm.wsOrder, oldestID)
			break
		}
		if ows, ok := pm.workspaces[oldestID]; ok {
			if op0, ok := pm.pages[ows.Page0ID]; ok {
				pm.totalVirtualTokens -= op0.EstTokens
				delete(pm.pages, ows.Page0ID)
			}
			delete(pm.workspaces, oldestID)
		}
	}

	found := false
	for _, oid := range pm.order {
		if oid == id {
			found = true
			break
		}
	}
	if !found {
		pm.order = append([]string{id}, pm.order...)
	}
	pm.mu.Unlock()

	go bestEffortSlotAction(cfg.Backend, 0, "save", id)
	return toks, true
}

func (pm *PageManager) GetWorkspacePool(wsID string) (WorkspacePool, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	ws, ok := pm.workspaces[wsID]
	if !ok {
		return WorkspacePool{}, false
	}
	return *ws, true
}

func (pm *PageManager) ListWorkspaces() []WorkspacePool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]WorkspacePool, 0, len(pm.wsOrder))
	for _, id := range pm.wsOrder {
		if ws, ok := pm.workspaces[id]; ok {
			out = append(out, *ws)
		}
	}
	return out
}

func (pm *PageManager) RegisterPage(label, content string, slotID int, pinned bool, cfg ProxyConfig) VirtualPage {
	return pm.RegisterWorkspacePage("ws_default", label, content, slotID, pinned, cfg)
}

func (pm *PageManager) RegisterWorkspacePage(wsID, label, content string, slotID int, pinned bool, cfg ProxyConfig) VirtualPage {
	if strings.TrimSpace(wsID) == "" {
		wsID = "ws_default"
	}
	pm.mu.Lock()
	cleanContent := pm.scrubLocked(content)
	sum := sha256.Sum256([]byte(cleanContent))
	tag := hex.EncodeToString(sum[:8])
	tokens := EstimateTokens(cleanContent)
	files := pathLineRegex.FindAllString(cleanContent, 12)
	idents := extractIdentifiers(cleanContent, 20)
	summary := cleanContent
	if len(summary) > 240 {
		summary = summary[:240]
	}

	if existing, ok := pm.pages[tag]; ok {
		existing.Hits++
		existing.LastUsed = time.Now()
		if existing.Tier == "cold_disk" || existing.Tier == "evicted" {
			existing.Tier = "hot_ram"
			existing.rawData = []byte(cleanContent)
		}
		pm.activePageID = tag
		if ws, ok := pm.workspaces[wsID]; ok {
			ws.LatestPageID = tag
		}
		res := *existing
		pm.mu.Unlock()
		return res
	}

	vp := &VirtualPage{
		ID:             tag,
		Hash:           hex.EncodeToString(sum[:]),
		WorkspaceID:    wsID,
		Label:          label,
		Chars:          len(cleanContent),
		EstTokens:      tokens,
		PrefixTokens:   pm.page0Tokens,
		SlotID:         slotID,
		Tier:           "hot_ram",
		Pinned:         pinned,
		Hits:           1,
		LastUsed:       time.Now(),
		RollingSummary: summary,
		FilePaths:      files,
		Identifiers:    idents,
		rawData:        []byte(cleanContent),
	}
	pm.pages[tag] = vp
	pm.order = append(pm.order, tag)
	pm.activePageID = tag
	pm.totalVirtualTokens += tokens
	if ws, ok := pm.workspaces[wsID]; ok {
		ws.LatestPageID = tag
	}

	var toCompress []*VirtualPage
	hotCount := 0
	for _, id := range pm.order {
		if p, ok := pm.pages[id]; ok && !p.Pinned && p.Tier == "hot_ram" {
			hotCount++
		}
	}
	for hotCount > cfg.V3Part2.HotRAMPages {
		demoted := false
		for _, id := range pm.order {
			if p, ok := pm.pages[id]; ok && !p.Pinned && p.Tier == "hot_ram" && id != tag {
				p.Tier = "cold_disk"
				p.ColdPath = filepath.Join(pm.pagesDir, "page_"+p.ID+".bin.gz")
				toCompress = append(toCompress, p)
				hotCount--
				demoted = true
				break
			}
		}
		if !demoted {
			break
		}
	}

	maxVirt := cfg.EffectiveMaxVirtualTokens()
	for pm.totalVirtualTokens > maxVirt && len(pm.order) > 1 {
		evicted := false
		for i, id := range pm.order {
			if cand, ok := pm.pages[id]; ok && !cand.Pinned && id != tag {
				pm.totalVirtualTokens -= cand.EstTokens
				delete(pm.pages, id)
				pm.order = append(pm.order[:i], pm.order[i+1:]...)
				go bestEffortSlotAction(cfg.Backend, cand.SlotID, "erase", cand.ID)
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
	res := *vp
	pm.mu.Unlock()

	for _, p := range toCompress {
		rawCopy := append([]byte(nil), p.rawData...)
		coldPath := p.ColdPath
		id := p.ID
		compressFn := func() {
			if cfg.V3Part2.ColdDiskCompress {
				_ = writeGzipPage(coldPath, rawCopy)
			} else {
				_ = os.WriteFile(coldPath, rawCopy, 0644)
			}
			pm.mu.Lock()
			if cur, ok := pm.pages[id]; ok && cur.Tier == "cold_disk" {
				cur.rawData = nil
			}
			pm.mu.Unlock()
		}
		go compressFn()
	}
	return res
}

func writeGzipPage(path string, data []byte) error {
	_ = os.MkdirAll(filepath.Dir(path), 0755)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	gw := gzip.NewWriter(f)
	_, wErr := gw.Write(data)
	cErr := gw.Close()
	fErr := f.Close()
	if wErr != nil {
		return wErr
	}
	if cErr != nil {
		return cErr
	}
	return fErr
}

func readGzipPage(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	return io.ReadAll(gr)
}

func (pm *PageManager) RestorePageData(id, backend string) ([]byte, string, error) {
	pm.mu.RLock()
	vp, ok := pm.pages[id]
	if !ok {
		pm.mu.RUnlock()
		return nil, "", fmt.Errorf("page %s not found", id)
	}
	if len(vp.rawData) > 0 {
		cp := append([]byte(nil), vp.rawData...)
		tier := vp.Tier
		pm.mu.RUnlock()
		return cp, tier, nil
	}
	coldPath := vp.ColdPath
	slotID := vp.SlotID
	pm.mu.RUnlock()

	data, err := readGzipPage(coldPath)
	if err != nil {
		data, err = os.ReadFile(coldPath)
		if err != nil {
			return nil, "", err
		}
	}
	pm.mu.Lock()
	if cur, ok := pm.pages[id]; ok {
		cur.rawData = data
		cur.Tier = "hot_ram"
		cur.Hits++
		cur.LastUsed = time.Now()
		pm.activePageID = id
	}
	pm.mu.Unlock()
	go bestEffortSlotAction(backend, slotID, "restore", id)
	return data, "cold_disk_restored", nil
}

func (pm *PageManager) ListPages() ([]VirtualPage, int, int) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]VirtualPage, 0, len(pm.order))
	for _, id := range pm.order {
		if vp, ok := pm.pages[id]; ok {
			out = append(out, *vp)
		}
	}
	return out, pm.totalVirtualTokens, pm.page0Tokens
}

func (pm *PageManager) EvictPage(id, backend string) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	vp, ok := pm.pages[id]
	if !ok || vp.Pinned {
		return false
	}
	pm.totalVirtualTokens -= vp.EstTokens
	if pm.totalVirtualTokens < 0 {
		pm.totalVirtualTokens = 0
	}
	slotID := vp.SlotID
	coldPath := vp.ColdPath
	delete(pm.pages, id)
	for i, oid := range pm.order {
		if oid == id {
			pm.order = append(pm.order[:i], pm.order[i+1:]...)
			break
		}
	}
	if coldPath != "" {
		_ = os.Remove(coldPath)
	}
	go bestEffortSlotAction(backend, slotID, "erase", id)
	return true
}

func (pm *PageManager) SaveCheckpoint(name, backend string) KVCheckpoint {
	pm.mu.Lock()
	activeID := pm.activePageID
	if activeID == "" {
		activeID = pm.page0ID
	}
	toks := int(pm.lastSinkChars.Load()+pm.lastWindowChars.Load()) / 3
	ck := KVCheckpoint{
		Name:      name,
		CreatedAt: time.Now(),
		PageID:    activeID,
		Tokens:    toks,
		SlotFile:  "ckpt_" + sanitizeName(name),
	}
	pm.checkpoints[name] = ck
	pm.mu.Unlock()
	go bestEffortSlotAction(backend, 0, "save", ck.SlotFile)
	return ck
}

func (pm *PageManager) RewindCheckpoint(name, backend string) (KVCheckpoint, bool) {
	pm.mu.RLock()
	ck, ok := pm.checkpoints[name]
	pm.mu.RUnlock()
	if !ok {
		return KVCheckpoint{}, false
	}
	go bestEffortSlotAction(backend, 0, "restore", ck.SlotFile)
	return ck, true
}

func (pm *PageManager) ListCheckpoints() []KVCheckpoint {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]KVCheckpoint, 0, len(pm.checkpoints))
	for _, ck := range pm.checkpoints {
		out = append(out, ck)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func sanitizeName(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			sb.WriteRune(r)
		}
	}
	if sb.Len() == 0 {
		return "default"
	}
	return sb.String()
}

func bestEffortSlotAction(backend string, slotID int, action, pageID string) {
	if strings.TrimSpace(backend) == "" || backend == "auto" {
		return
	}
	client := &http.Client{Timeout: 2 * time.Second}
	payload, _ := json.Marshal(map[string]string{"filename": fmt.Sprintf("page_%s.bin", pageID)})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/slots/%d?action=%s", strings.TrimRight(backend, "/"), slotID, action), bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
	}
}

var sigRegex = regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:func|def|class|struct|type|interface)\s+[A-Za-z_][A-Za-z0-9_]*[^\n{;]*`)
var errLineRegex = regexp.MustCompile(`(?i)(error:|fail:|panic:|undefined:|traceback|exception|exit status|syntaxerror)`)
var pathLineRegex = regexp.MustCompile(`((?:[A-Za-z]:)?[A-Za-z0-9_./\\-]+\.(?:go|py|ts|tsx|js|cpp|cc|h|hpp|rs|md|json))`)
var identRegex = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{3,}`)

func extractIdentifiers(content string, limit int) []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range identRegex.FindAllString(content, limit*3) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (pm *PageManager) ExtractAndRecordSymbols(filePath, content string) {
	if filePath == "" || content == "" {
		return
	}
	var sigs []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if m := sigRegex.FindString(trimmed); m != "" {
			clean := strings.TrimSpace(strings.TrimSuffix(m, "{"))
			if len(clean) > 96 {
				clean = clean[:96]
			}
			if !seen[clean] {
				seen[clean] = true
				sigs = append(sigs, clean)
				if len(sigs) >= 16 {
					break
				}
			}
		}
	}
	if len(sigs) == 0 {
		return
	}
	pm.mu.Lock()
	pm.symbols[filePath] = sigs
	pm.mu.Unlock()
}

func (pm *PageManager) BuildSymbolLedger(maxChars int) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if len(pm.symbols) == 0 || maxChars <= 0 {
		return ""
	}
	keys := make([]string, 0, len(pm.symbols))
	for k := range pm.symbols {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString("[WORKSPACE SYMBOL LEDGER]\n")
	for _, f := range keys {
		entry := fmt.Sprintf("%s: %s\n", f, strings.Join(pm.symbols[f], " | "))
		if sb.Len()+len(entry) > maxChars {
			break
		}
		sb.WriteString(entry)
	}
	return strings.TrimSpace(sb.String())
}

// SpeculativeReadAheadFromThink pre-warms relative files mentioned in <think> blocks.
func (pm *PageManager) SpeculativeReadAheadFromThink(text string) {
	if !strings.Contains(text, "<think>") {
		return
	}
	matches := pathLineRegex.FindAllString(text, 6)
	if len(matches) == 0 {
		return
	}
	go func() {
		for _, p := range matches {
			clean := filepath.Clean(p)
			if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || (len(clean) >= 2 && clean[1] == ':') {
				continue
			}
			info, err := os.Stat(clean)
			if err != nil || info.IsDir() || info.Size() > 256*1024 {
				continue
			}
			data, err := os.ReadFile(clean)
			if err != nil {
				continue
			}
			pm.mu.Lock()
			if len(pm.readAheadCache) > 24 {
				for k := range pm.readAheadCache {
					delete(pm.readAheadCache, k)
					break
				}
			}
			pm.readAheadCache[clean] = string(data)
			pm.mu.Unlock()
		}
	}()
}

// Pre-Edit File Snapshots & 2-Step Confirmed Undo
func (pm *PageManager) SnapshotFileForEdit(filePath string) (UndoSnapshot, bool) {
	clean := pm.resolveWorkPath(filePath)
	if clean == "" {
		return UndoSnapshot{}, false
	}
	data, err := os.ReadFile(clean)
	if err != nil {
		return UndoSnapshot{}, false
	}
	_ = os.MkdirAll(pm.undoDir, 0755)
	now := time.Now()
	id := fmt.Sprintf("snap_%d_%s", now.UnixNano(), sanitizeName(filepath.Base(clean)))
	bakPath := filepath.Join(pm.undoDir, id+".bak")
	if err := os.WriteFile(bakPath, data, 0644); err != nil {
		return UndoSnapshot{}, false
	}
	snap := UndoSnapshot{
		ID:         id,
		FilePath:   clean,
		BackupPath: bakPath,
		CreatedAt:  now,
		SizeBytes:  int64(len(data)),
	}
	pm.mu.Lock()
	pm.undoSnapshots = append([]UndoSnapshot{snap}, pm.undoSnapshots...)
	if len(pm.undoSnapshots) > 20 {
		for _, old := range pm.undoSnapshots[20:] {
			_ = os.Remove(old.BackupPath)
		}
		pm.undoSnapshots = pm.undoSnapshots[:20]
	}
	pm.mu.Unlock()
	return snap, true
}

func (pm *PageManager) ListUndoSnapshots() []UndoSnapshot {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]UndoSnapshot, len(pm.undoSnapshots))
	copy(out, pm.undoSnapshots)
	return out
}

func (pm *PageManager) UndoFileEdit(snapshotID string, confirm bool) (map[string]interface{}, error) {
	pm.mu.RLock()
	var target *UndoSnapshot
	for i := range pm.undoSnapshots {
		if snapshotID == "" || pm.undoSnapshots[i].ID == snapshotID {
			cp := pm.undoSnapshots[i]
			target = &cp
			break
		}
	}
	pm.mu.RUnlock()
	if target == nil {
		return nil, errors.New("no undo snapshot found")
	}
	if !confirm {
		return map[string]interface{}{
			"requires_confirmation": true,
			"snapshot_id":           target.ID,
			"file_path":             target.FilePath,
			"timestamp":             target.CreatedAt.Format(time.RFC3339),
		}, nil
	}

	bakData, err := os.ReadFile(target.BackupPath)
	if err != nil {
		return nil, err
	}
	redoDir := filepath.Join(pm.undoDir, "redo")
	_ = os.MkdirAll(redoDir, 0755)
	redoPath := ""
	if curData, rErr := os.ReadFile(target.FilePath); rErr == nil {
		redoPath = filepath.Join(redoDir, fmt.Sprintf("redo_%d_%s.bak", time.Now().UnixNano(), sanitizeName(filepath.Base(target.FilePath))))
		_ = os.WriteFile(redoPath, curData, 0644)
	}
	if err := os.WriteFile(target.FilePath, bakData, 0644); err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"restored":    true,
		"snapshot_id": target.ID,
		"file_path":   target.FilePath,
		"timestamp":   target.CreatedAt.Format(time.RFC3339),
		"redo_backup": redoPath,
	}, nil
}

// CollapseSupersededTracebacks collapses older tool error tracebacks once a later tool/test call succeeds.
func (pm *PageManager) CollapseSupersededTracebacks(msgs []interface{}) int {
	var errIndices []int
	collapsed := 0
	for i, item := range msgs {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if !strings.EqualFold(role, "tool") {
			continue
		}
		txt := extractText(m["content"])
		hasErr := errLineRegex.MatchString(txt) || (strings.Contains(txt, "EXIT_CODE:") && !strings.Contains(txt, "EXIT_CODE: 0"))
		isSuccess := (strings.Contains(txt, "EXIT_CODE: 0") || strings.Contains(strings.ToLower(txt), "exit code 0") || strings.Contains(txt, "PASS")) && !hasErr
		if hasErr {
			errIndices = append(errIndices, i)
		} else if isSuccess && len(errIndices) > 0 {
			for _, ei := range errIndices {
				if em, ok := msgs[ei].(map[string]interface{}); ok {
					em["content"] = "[Superseded error traceback collapsed after subsequent test/command exit code 0]"
					collapsed++
				}
			}
			errIndices = nil
		}
	}
	if collapsed > 0 {
		pm.tracebacksCleaned.Add(uint64(collapsed))
	}
	return collapsed
}

func compactToolOutput(raw string, maxChars int) (string, bool) {
	hasErr := errLineRegex.MatchString(raw) || (strings.Contains(raw, "EXIT_CODE:") && !strings.Contains(raw, "EXIT_CODE: 0"))
	if len(raw) <= maxChars {
		return raw, hasErr
	}
	var errLines []string
	for _, ln := range strings.Split(raw, "\n") {
		if errLineRegex.MatchString(ln) {
			errLines = append(errLines, strings.TrimSpace(ln))
			if len(errLines) >= 12 {
				break
			}
		}
	}
	notice := "\n...[paged-proxy: large output compacted to protect 16k VRAM; use read(filePath, offset, limit<=200) for verbatim lines or paged_scan_file(file_path, query) to search all pages]...\n"
	avail := maxChars - len(notice)
	if avail < 200 {
		avail = 200
	}
	headLen, tailLen := avail/2, avail/2
	var sb strings.Builder
	sb.WriteString(raw[:headLen])
	sb.WriteString(notice)
	if len(errLines) > 0 {
		sb.WriteString("[Extracted Diagnostics]\n")
		sb.WriteString(strings.Join(errLines, "\n"))
		sb.WriteString("\n")
	}
	sb.WriteString(raw[len(raw)-tailLen:])
	res := sb.String()
	if len(res) > maxChars {
		res = res[:maxChars]
	}
	return res, hasErr
}

func inferToolFilePath(msgs []interface{}, idx int) string {
	m, ok := msgs[idx].(map[string]interface{})
	if !ok {
		return ""
	}
	toolCallID, _ := m["tool_call_id"].(string)
	for j := idx - 1; j >= 0 && j >= idx-16; j-- {
		prev, ok := msgs[j].(map[string]interface{})
		if !ok {
			continue
		}
		if role, _ := prev["role"].(string); strings.EqualFold(role, "user") {
			break
		}
		if tcs, ok := prev["tool_calls"].([]interface{}); ok {
			for _, tc := range tcs {
				tcm, ok := tc.(map[string]interface{})
				if !ok {
					continue
				}
				if tid, _ := tcm["id"].(string); toolCallID == "" || tid == toolCallID {
					if fn, ok := tcm["function"].(map[string]interface{}); ok {
						name, _ := fn["name"].(string)
						args, _ := fn["arguments"].(string)
						if strings.Contains(strings.ToLower(name), "read") || strings.Contains(strings.ToLower(name), "view") || strings.Contains(strings.ToLower(name), "scan") {
							var parsedArgs map[string]interface{}
							if json.Unmarshal([]byte(RepairJSONString(args)), &parsedArgs) == nil {
								p := ""
								for _, k := range []string{"filePath", "file_path", "path", "target_file", "TargetFile"} {
									if v, ok := parsedArgs[k].(string); ok && cleanToolPathArg(v) != "" {
										p = cleanToolPathArg(v)
										break
									}
								}
								if p != "" {
									off, hasOff := parsedArgs["offset"]
									lim, hasLim := parsedArgs["limit"]
									sl, hasSL := parsedArgs["start_line"]
									el, hasEL := parsedArgs["end_line"]
									if hasOff || hasLim {
										return fmt.Sprintf("%s@%v:%v", p, off, lim)
									}
									if hasSL || hasEL {
										return fmt.Sprintf("%s@%v:%v", p, sl, el)
									}
									return p
								}
							}
							if match := pathLineRegex.FindString(args); match != "" {
								return cleanToolPathArg(match)
							}
						}
					}
				}
			}
		}
	}
	return ""
}

func (pm *PageManager) CompactAgentMessages(generic map[string]interface{}, cfg ProxyConfig, oracleRemaining, oracleLimit int, lessonsText string) (int, int, bool, string) {
	return pm.CompactAgentMessagesForWorkspace("ws_default", generic, cfg, oracleRemaining, oracleLimit, lessonsText)
}

func (pm *PageManager) CompactAgentMessagesForWorkspace(wsID string, generic map[string]interface{}, cfg ProxyConfig, oracleRemaining, oracleLimit int, lessonsText string) (int, int, bool, string) {
	rawMsgs, ok := generic["messages"].([]interface{})
	if !ok || len(rawMsgs) == 0 {
		return 0, 0, false, ""
	}
	ledger := pm.BuildSymbolLedger(cfg.AgentMode.WorkspaceMapMaxChars)
	var leadingSys []string
	sysIdx := -1
	for i, item := range rawMsgs {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); strings.EqualFold(role, "system") {
			if sysIdx < 0 {
				sysIdx = i
			}
			if txt := strings.TrimSpace(extractText(m["content"])); txt != "" {
				leadingSys = append(leadingSys, txt)
			}
		} else {
			break
		}
	}
	staticSys := strings.Join(leadingSys, "\n\n")
	if wd := extractWorkspaceDir(staticSys); wd != "" {
		pm.mu.Lock()
		pm.activeWorkDir = wd
		pm.mu.Unlock()
	}
	if wsID == "" || wsID == "ws_default" {
		wsID = DeriveWorkspaceID("", staticSys)
	}
	anchor := pm.BuildContinuityAnchor(wsID)

	var suffixBuilder strings.Builder
	if anchor != "" {
		suffixBuilder.WriteString("\n")
		suffixBuilder.WriteString(anchor)
	}
	if cfg.SimulacrumOracle.Enabled {
		suffixBuilder.WriteString(fmt.Sprintf("\n[ORACLE BUDGET: %d/%d left]", oracleRemaining, oracleLimit))
	}
	if lessonsText != "" {
		suffixBuilder.WriteString("\n[LESSONS]\n")
		suffixBuilder.WriteString(lessonsText)
	}
	if ledger != "" {
		suffixBuilder.WriteString("\n\n")
		suffixBuilder.WriteString(ledger)
	}
	suffixStr := suffixBuilder.String()
	sinkStr := staticSys + suffixStr
	if maxSys := cfg.MaxPinnedChars - len(suffixStr); maxSys > 0 && len(staticSys) > maxSys {
		cut := maxSys
		for cut > 0 && !utf8.RuneStart(staticSys[cut]) {
			cut--
		}
		sinkStr = staticSys[:cut] + suffixStr
	} else if len(sinkStr) > cfg.MaxPinnedChars {
		cut := cfg.MaxPinnedChars
		for cut > 0 && !utf8.RuneStart(sinkStr[cut]) {
			cut--
		}
		sinkStr = sinkStr[:cut]
	}
	if cfg.V3Part2.PinnedPage0 && sinkStr != "" {
		pm.EnsureWorkspacePage0(wsID, sinkStr, cfg)
	}
	if sysIdx >= 0 {
		if m, ok := rawMsgs[sysIdx].(map[string]interface{}); ok {
			m["content"] = sinkStr
		}
		// Collapse any extra leading system messages into index 0 so index 0 is the sole system message.
		var compactedLead []interface{}
		for i, item := range rawMsgs {
			if m, ok := item.(map[string]interface{}); ok {
				if r, _ := m["role"].(string); strings.EqualFold(r, "system") && i != sysIdx {
					continue
				}
			}
			compactedLead = append(compactedLead, item)
		}
		rawMsgs = compactedLead
		sysIdx = 0
	} else if sinkStr != "" {
		rawMsgs = append([]interface{}{map[string]interface{}{"role": "system", "content": sinkStr}}, rawMsgs...)
		sysIdx = 0
	}

	pm.CollapseSupersededTracebacks(rawMsgs)

	latestReadByFile := make(map[string]int)
	fileAtIdx := make(map[int]string)
	hasRecentErr := false
	var activeFiles []string
	for i, item := range rawMsgs {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); strings.EqualFold(role, "tool") {
			txt := extractText(m["content"])
			f := inferToolFilePath(rawMsgs, i)
			if f != "" {
				fileAtIdx[i] = f
				latestReadByFile[f] = i
				activeFiles = append(activeFiles, f)
				pm.ExtractAndRecordSymbols(strings.SplitN(f, "@", 2)[0], txt)
			}
			maxOut := cfg.AgentMode.ToolOutputMaxChars
			if strings.Contains(f, "@") && maxOut < 12000 {
				maxOut = 12000
			}
			compacted, isErr := compactToolOutput(txt, maxOut)

			if i >= len(rawMsgs)-3 && isErr {
				hasRecentErr = true
			}
			m["content"] = compacted
		}
	}
	for idx, f := range fileAtIdx {
		if latest, ok := latestReadByFile[f]; ok && idx < latest {
			if m, ok := rawMsgs[idx].(map[string]interface{}); ok {
				m["content"] = fmt.Sprintf("[Superseded read of %s; see latest state / workspace symbol ledger]", f)
			}
		}
	}

	budget := cfg.AgentMode.SlidingWindowCharBudget
	totalPostSys := func(list []interface{}) int {
		sum := 0
		for _, item := range list {
			if m, ok := item.(map[string]interface{}); ok {
				if r, _ := m["role"].(string); !strings.EqualFold(r, "system") {
					sum += len(extractText(m["content"])) + 48
					if tcs, ok := m["tool_calls"]; ok {
						if b, err := json.Marshal(tcs); err == nil {
							sum += len(b)
						}
					}
				}
			}
		}
		return sum
	}
	firstUserIdx := -1
	for i, item := range rawMsgs {
		if m, ok := item.(map[string]interface{}); ok {
			if r, _ := m["role"].(string); strings.EqualFold(r, "user") {
				firstUserIdx = i
				break
			}
		}
	}
	var evictedBuf strings.Builder
	for totalPostSys(rawMsgs) > budget && len(rawMsgs) > 4 {
		dropIdx := -1
		for i := 0; i < len(rawMsgs)-2; i++ {
			if i == sysIdx || i == firstUserIdx {
				continue
			}
			dropIdx = i
			break
		}
		if dropIdx < 0 {
			break
		}
		dropEnd := dropIdx + 1
		if dm, ok := rawMsgs[dropIdx].(map[string]interface{}); ok {
			if r, _ := dm["role"].(string); strings.EqualFold(r, "assistant") {
				for dropEnd < len(rawMsgs)-2 {
					nm, ok := rawMsgs[dropEnd].(map[string]interface{})
					if !ok {
						break
					}
					if nr, _ := nm["role"].(string); !strings.EqualFold(nr, "tool") {
						break
					}
					dropEnd++
				}
			}
		}
		if dropEnd > len(rawMsgs)-2 {
			break
		}
		for k := dropIdx; k < dropEnd; k++ {
			if dm, ok := rawMsgs[k].(map[string]interface{}); ok {
				evictedBuf.WriteString(extractText(dm["content"]))
				evictedBuf.WriteString("\n")
			}
		}
		rawMsgs = append(rawMsgs[:dropIdx], rawMsgs[dropEnd:]...)
		if firstUserIdx >= dropEnd {
			firstUserIdx -= (dropEnd - dropIdx)
		}
	}
	if evictedBuf.Len() > 0 {
		vp := pm.RegisterWorkspacePage(wsID, "archived_turns", evictedBuf.String(), 0, false, cfg)
		pm.RecordWorkspaceActivity(wsID, activeFiles, "", vp.ID)
	} else if len(activeFiles) > 0 {
		pm.RecordWorkspaceActivity(wsID, activeFiles, "", "")
	}

	rawMsgs = normalizeSingleLeadingSystem(rawMsgs)
	winChars := totalPostSys(rawMsgs)
	generic["messages"] = rawMsgs
	pm.lastSinkChars.Store(int64(len(sinkStr)))
	pm.lastWindowChars.Store(int64(winChars))
	return len(sinkStr), winChars, hasRecentErr, sinkStr
}

func normalizeSingleLeadingSystem(msgs []interface{}) []interface{} {
	var sysParts []string
	var rest []interface{}
	seenNonSys := false
	for _, item := range msgs {
		m, ok := item.(map[string]interface{})
		if !ok {
			rest = append(rest, item)
			continue
		}
		role, _ := m["role"].(string)
		if strings.EqualFold(role, "system") {
			txt := strings.TrimSpace(extractText(m["content"]))
			if !seenNonSys {
				if txt != "" {
					sysParts = append(sysParts, txt)
				}
			} else if txt != "" {
				m["role"] = "user"
				m["content"] = "[System Note]\n" + txt
				rest = append(rest, m)
			}
			continue
		}
		seenNonSys = true
		rest = append(rest, m)
	}
	if len(sysParts) == 0 {
		return rest
	}
	lead := map[string]interface{}{
		"role":    "system",
		"content": strings.Join(sysParts, "\n\n"),
	}
	return append([]interface{}{lead}, rest...)
}

func (pm *PageManager) CheckFullWriteGuard(toolName, argsJSON string, maxLines int) (bool, string) {
	ln := strings.ToLower(toolName)
	if !strings.Contains(ln, "write") && !strings.Contains(ln, "create") && !strings.Contains(ln, "replace") && !strings.Contains(ln, "edit") {
		return false, ""
	}
	var args map[string]interface{}
	if json.Unmarshal([]byte(argsJSON), &args) != nil {
		return false, ""
	}
	filePath := ""
	for _, k := range []string{"filePath", "file_path", "path", "target_file", "TargetFile"} {
		if v, ok := args[k].(string); ok && cleanToolPathArg(v) != "" {
			filePath = cleanToolPathArg(v)
			break
		}
	}
	if filePath != "" {
		pm.SnapshotFileForEdit(filePath)
	}
	if !strings.Contains(ln, "write") && !strings.Contains(ln, "create") {
		return false, ""
	}
	content, _ := args["content"].(string)
	if filePath == "" || content == "" {
		return false, ""
	}
	resolved := pm.resolveWorkPath(filePath)
	if resolved == "" {
		return false, ""
	}
	existing, err := os.ReadFile(resolved)
	if err != nil {
		return false, ""
	}
	existingLines := strings.Count(string(existing), "\n") + 1
	writeLines := strings.Count(content, "\n") + 1
	if existingLines > maxLines && writeLines > maxLines {
		pm.fullWriteGuards.Add(1)
		return true, fmt.Sprintf("[paged-proxy guard] Blocked full-file rewrite of %s (%d existing lines > %d max_full_write_lines). Use a targeted diff/edit tool instead.", filePath, existingLines, maxLines)
	}
	return false, ""
}

func (pm *PageManager) CheckSymbolCrossCheck(toolName, argsJSON string) (bool, string) {
	ln := strings.ToLower(toolName)
	if !strings.Contains(ln, "edit") && !strings.Contains(ln, "patch") && !strings.Contains(ln, "write") {
		return false, ""
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, sigs := range pm.symbols {
		for _, s := range sigs {
			fields := strings.Fields(s)
			if len(fields) >= 2 {
				name := strings.Split(fields[1], "(")[0]
				if len(name) >= 5 && (strings.Contains(argsJSON, name+"_v2") || strings.Contains(argsJSON, strings.ToLower(name)+"_helper")) {
					pm.symbolBounces.Add(1)
					return true, fmt.Sprintf("[paged-proxy symbol cross-check] Verify exact symbol '%s' from Workspace Symbol Ledger before editing.", name)
				}
			}
		}
	}
	return false, ""
}

func cleanToolPathArg(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, `\"`, `"`)
	s = strings.ReplaceAll(s, `\'`, `'`)
	for len(s) >= 2 {
		if (strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`)) ||
			(strings.HasPrefix(s, `'`) && strings.HasSuffix(s, `'`)) ||
			(strings.HasPrefix(s, "`") && strings.HasSuffix(s, "`")) {
			s = strings.TrimSpace(s[1 : len(s)-1])
			continue
		}
		break
	}
	if len(s) > 2 {
		unc := strings.HasPrefix(s, `\\`)
		body := s
		if unc {
			body = s[2:]
		}
		for strings.Contains(body, `\\`) {
			body = strings.ReplaceAll(body, `\\`, `\`)
		}
		if unc {
			s = `\\` + body
		} else {
			s = body
		}
	}
	return strings.TrimSpace(s)
}

func (pm *PageManager) RunPagedScanTool(cfg ProxyConfig, model, pinnedSys, argsJSON string) string {
	var args struct {
		FilePath   string `json:"file_path"`
		AltPath    string `json:"filePath"`
		Path       string `json:"path"`
		TargetFile string `json:"target_file"`
		Query      string `json:"query"`
	}
	if err := json.Unmarshal([]byte(RepairJSONString(argsJSON)), &args); err != nil {
		return "Error: paged_scan_file requires JSON arguments {\"file_path\": \"...\", \"query\": \"...\"}"
	}
	rawPath := cleanToolPathArg(args.FilePath)
	if rawPath == "" {
		rawPath = cleanToolPathArg(args.AltPath)
	}
	if rawPath == "" {
		rawPath = cleanToolPathArg(args.Path)
	}
	if rawPath == "" {
		rawPath = cleanToolPathArg(args.TargetFile)
	}
	if rawPath == "" {
		return "Error: paged_scan_file requires a non-empty file_path"
	}
	resolved := pm.resolveWorkPath(rawPath)
	data, err := os.ReadFile(resolved)
	if err != nil {
		return fmt.Sprintf("Error reading %s: %v", resolved, err)
	}
	pm.ExtractAndRecordSymbols(resolved, string(data))
	effChars := effectivePageBudget(cfg.PageChars, len(pinnedSys))
	pages := splitPages(string(data), effChars, cfg.OverlapChars)
	if len(pages) == 0 {
		return fmt.Sprintf("File %s is empty.", resolved)
	}
	q := strings.TrimSpace(args.Query)
	if q == "" {
		q = "Extract key definitions, signatures, and logic."
	}
	indices := selectRelevantPages(pages, q, cfg.MaxHitPages)
	hits, _ := sweepPagesConcurrent(cfg, pm, model, pinnedSys, pages, indices, q)
	if len(hits) == 0 {
		return fmt.Sprintf("No exact matches found across %s (%d pages) for: %s", resolved, len(pages), q)
	}
	out := cfg.MergePromptPrefix + "\n\n" + strings.Join(hits, "\n\n")
	if len(out) > cfg.MaxMergeChars {
		out = out[:cfg.MaxMergeChars]
	}
	return out
}

func (pm *PageManager) ListPrebakedFiles() []PrebakedFileInfo {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if len(pm.prebakedFiles) > 0 {
		out := make([]PrebakedFileInfo, 0, len(pm.prebakedFiles))
		for _, pf := range pm.prebakedFiles {
			out = append(out, pf)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
		return out
	}
	agg := make(map[string]*PrebakedFileInfo)
	for _, id := range pm.order {
		vp, ok := pm.pages[id]
		if !ok || !strings.HasPrefix(vp.Label, "prebake:") {
			continue
		}
		rest := strings.TrimPrefix(vp.Label, "prebake:")
		if hashIdx := strings.LastIndex(rest, "#"); hashIdx > 0 {
			rest = rest[:hashIdx]
		}
		cur, exists := agg[rest]
		if !exists {
			cur = &PrebakedFileInfo{
				Path:        rest,
				WorkspaceID: vp.WorkspaceID,
				Status:      "Pinned in Page 0",
			}
			agg[rest] = cur
		}
		cur.Tokens += vp.EstTokens
	}
	out := make([]PrebakedFileInfo, 0, len(agg))
	for _, pf := range agg {
		out = append(out, *pf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (pm *PageManager) PrebakeWorkspace(cfg ProxyConfig) {
	out, err := exec.Command("git", "diff", "--name-only").Output()
	if err != nil {
		return
	}
	wsID := "ws_default"
	pm.mu.RLock()
	if pm.page0ID != "" {
		if p0, ok := pm.pages[pm.page0ID]; ok && p0.WorkspaceID != "" {
			wsID = p0.WorkspaceID
		}
	}
	pm.mu.RUnlock()
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.TrimSpace(line)
		if f == "" {
			continue
		}
		data, rErr := os.ReadFile(f)
		if rErr != nil || len(data) == 0 {
			continue
		}
		pm.ExtractAndRecordSymbols(f, string(data))
		pm.mu.Lock()
		pm.prebakedFiles[f] = PrebakedFileInfo{
			Path:        f,
			Tokens:      EstimateTokens(string(data)),
			WorkspaceID: wsID,
			Status:      "Pinned in Page 0",
		}
		pm.mu.Unlock()
		for i, p := range splitPages(string(data), cfg.PageChars, cfg.OverlapChars) {
			pm.RegisterPage(fmt.Sprintf("prebake:%s#%d", f, i+1), p, 0, false, cfg)
			pm.prebakeCount.Add(1)
		}
	}
}