package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type MemoryEntry struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // "memory" or "lesson"
	Workspace string    `json:"workspace,omitempty"`
	Title     string    `json:"title,omitempty"`
	Content   string    `json:"content"`
	Tags      []string  `json:"tags,omitempty"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type MemoryStore struct {
	mu       sync.RWMutex
	dataDir  string
	path     string
	entries  []MemoryEntry
	scrubber func(string) string
}

const maxMemoryEntries = 500

var bm25StopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true,
	"this": true, "from": true, "have": true, "will": true, "your": true,
	"into": true, "when": true, "what": true, "where": true, "does": true,
	"about": true, "would": true, "could": true, "should": true, "just": true,
	"then": true, "than": true, "them": true, "they": true, "only": true,
	"also": true, "very": true, "been": true, "were": true, "here": true,
	"there": true, "their": true, "after": true, "before": true, "note": true,
	"remember": true,
}

var rememberFactRe = regexp.MustCompile(`(?im)\b(?:remember\s+that|note\s+that)\s+([^\r\n]+)`)

func NewMemoryStore(dataDir string, scrubber func(string) string) *MemoryStore {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "pages"
	}
	_ = os.MkdirAll(dataDir, 0755)
	ms := &MemoryStore{
		dataDir:  dataDir,
		path:     filepath.Join(dataDir, "memory.json"),
		scrubber: scrubber,
	}
	ms.loadLocked()
	return ms
}

func (ms *MemoryStore) SetScrubber(fn func(string) string) {
	ms.mu.Lock()
	ms.scrubber = fn
	ms.mu.Unlock()
}

func (ms *MemoryStore) scrub(s string) string {
	ms.mu.RLock()
	fn := ms.scrubber
	ms.mu.RUnlock()
	if fn != nil {
		return fn(s)
	}
	return ScrubSecretRegexes(s)
}

func (ms *MemoryStore) loadLocked() {
	raw, err := os.ReadFile(ms.path)
	if err != nil {
		return
	}
	var list []MemoryEntry
	if json.Unmarshal(raw, &list) == nil {
		ms.entries = list
		return
	}
	var wrapped struct {
		Entries []MemoryEntry `json:"entries"`
	}
	if json.Unmarshal(raw, &wrapped) == nil {
		ms.entries = wrapped.Entries
	}
}

func (ms *MemoryStore) saveLocked() error {
	raw, err := json.MarshalIndent(ms.entries, "", "  ")
	if err != nil {
		return err
	}
	_ = os.MkdirAll(filepath.Dir(ms.path), 0755)
	tmp, err := os.CreateTemp(filepath.Dir(ms.path), ".memory_*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, ms.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func tokenizeMemoryBM25(text string) []string {
	raw := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if len(tok) < 2 || bm25StopWords[tok] {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func bm25Rank(docs []string, query string, topK int) []int {
	qTerms := tokenizeMemoryBM25(query)
	if len(qTerms) == 0 || len(docs) == 0 || topK <= 0 {
		return nil
	}
	seenQ := make(map[string]bool, len(qTerms))
	uniqQ := make([]string, 0, len(qTerms))
	for _, t := range qTerms {
		if !seenQ[t] {
			seenQ[t] = true
			uniqQ = append(uniqQ, t)
		}
	}
	docTokens := make([][]string, len(docs))
	docFreq := make(map[string]int, len(uniqQ))
	avgDL := 0.0
	for i, d := range docs {
		toks := tokenizeMemoryBM25(d)
		docTokens[i] = toks
		avgDL += float64(len(toks))
		seenD := make(map[string]bool, len(toks))
		for _, t := range toks {
			if seenQ[t] && !seenD[t] {
				seenD[t] = true
				docFreq[t]++
			}
		}
	}
	avgDL /= float64(len(docs))
	if avgDL == 0 {
		avgDL = 1
	}
	const k1 = 1.2
	const b = 0.75
	n := float64(len(docs))
	type scored struct {
		idx   int
		score float64
	}
	var results []scored
	for i, toks := range docTokens {
		if len(toks) == 0 {
			continue
		}
		tf := make(map[string]int, len(uniqQ))
		for _, t := range toks {
			if seenQ[t] {
				tf[t]++
			}
		}
		if len(tf) == 0 {
			continue
		}
		dl := float64(len(toks))
		score := 0.0
		for _, qt := range uniqQ {
			f := float64(tf[qt])
			if f == 0 {
				continue
			}
			df := float64(docFreq[qt])
			idf := math.Log(1.0 + (n-df+0.5)/(df+0.5))
			score += idf * (f * (k1 + 1.0)) / (f + k1*(1.0-b+b*(dl/avgDL)))
		}
		if score > 0 {
			results = append(results, scored{idx: i, score: score})
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].score == results[j].score {
			return results[i].idx > results[j].idx
		}
		return results[i].score > results[j].score
	})
	if len(results) > topK {
		results = results[:topK]
	}
	out := make([]int, len(results))
	for i, r := range results {
		out[i] = r.idx
	}
	return out
}

func (ms *MemoryStore) Upsert(entry MemoryEntry) (MemoryEntry, error) {
	content := strings.TrimSpace(ms.scrub(entry.Content))
	if content == "" {
		return MemoryEntry{}, fmt.Errorf("memory content required")
	}
	title := strings.TrimSpace(ms.scrub(entry.Title))
	kind := strings.ToLower(strings.TrimSpace(entry.Kind))
	if kind != "lesson" {
		kind = "memory"
	}
	tags := make([]string, 0, len(entry.Tags))
	for _, t := range entry.Tags {
		if ct := strings.TrimSpace(ms.scrub(t)); ct != "" {
			tags = append(tags, ct)
		}
	}
	now := time.Now().UTC()
	id := strings.TrimSpace(entry.ID)
	if id == "" {
		sum := sha256.Sum256([]byte(kind + ":" + strings.ToLower(content)))
		id = "mem_" + hex.EncodeToString(sum[:6])
	}

	ms.mu.Lock()
	defer ms.mu.Unlock()
	for i := range ms.entries {
		if ms.entries[i].ID == id || (entry.ID == "" && ms.entries[i].Kind == kind && strings.EqualFold(ms.entries[i].Content, content)) {
			ms.entries[i].Title = title
			ms.entries[i].Content = content
			ms.entries[i].Workspace = strings.TrimSpace(entry.Workspace)
			ms.entries[i].Tags = tags
			if entry.Source != "" {
				ms.entries[i].Source = strings.TrimSpace(entry.Source)
			}
			ms.entries[i].UpdatedAt = now
			saved := ms.entries[i]
			if err := ms.saveLocked(); err != nil {
				return MemoryEntry{}, err
			}
			return saved, nil
		}
	}
	created := MemoryEntry{
		ID:        id,
		Kind:      kind,
		Workspace: strings.TrimSpace(entry.Workspace),
		Title:     title,
		Content:   content,
		Tags:      tags,
		Source:    strings.TrimSpace(entry.Source),
		CreatedAt: now,
		UpdatedAt: now,
	}
	ms.entries = append(ms.entries, created)
	if len(ms.entries) > maxMemoryEntries {
		ms.entries = ms.entries[len(ms.entries)-maxMemoryEntries:]
	}
	if err := ms.saveLocked(); err != nil {
		return MemoryEntry{}, err
	}
	return created, nil
}

func (ms *MemoryStore) Delete(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	for i := range ms.entries {
		if ms.entries[i].ID == id {
			ms.entries = append(ms.entries[:i], ms.entries[i+1:]...)
			_ = ms.saveLocked()
			return true
		}
	}
	return false
}

func (ms *MemoryStore) List(query, kind, workspace string) []MemoryEntry {
	kind = strings.ToLower(strings.TrimSpace(kind))
	workspace = strings.TrimSpace(workspace)
	query = strings.TrimSpace(query)

	ms.mu.RLock()
	filtered := make([]MemoryEntry, 0, len(ms.entries))
	for _, e := range ms.entries {
		if kind != "" && e.Kind != kind {
			continue
		}
		if workspace != "" && e.Workspace != "" && !strings.EqualFold(e.Workspace, workspace) {
			continue
		}
		filtered = append(filtered, e)
	}
	ms.mu.RUnlock()

	if query == "" {
		sort.SliceStable(filtered, func(i, j int) bool {
			return filtered[i].UpdatedAt.After(filtered[j].UpdatedAt)
		})
		return filtered
	}
	docs := make([]string, len(filtered))
	for i, e := range filtered {
		docs[i] = e.Title + " " + e.Content + " " + strings.Join(e.Tags, " ")
	}
	indices := bm25Rank(docs, query, len(filtered))
	out := make([]MemoryEntry, 0, len(indices))
	for _, idx := range indices {
		out = append(out, filtered[idx])
	}
	return out
}

func (ms *MemoryStore) SearchMemories(query, workspace string, topK int) []MemoryEntry {
	if topK <= 0 {
		topK = 4
	}
	if strings.TrimSpace(query) == "" {
		return nil
	}
	matches := ms.List(query, "memory", workspace)
	if len(matches) > topK {
		matches = matches[:topK]
	}
	return matches
}

func workspaceLessonsPath(workDir string) string {
	return filepath.Join(workDir, ".paged_proxy_undo", "lessons.md")
}

func cleanLessonLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if len(s) > 220 {
		s = s[:217] + "..."
	}
	return s
}

func readLessonLines(workDir string) []string {
	if strings.TrimSpace(workDir) == "" {
		return nil
	}
	raw, err := os.ReadFile(workspaceLessonsPath(workDir))
	if err != nil {
		return nil
	}
	var out []string
	for _, ln := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		t = strings.TrimPrefix(t, "- ")
		t = strings.TrimSpace(t)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (ms *MemoryStore) AppendLesson(workDir, lesson string) error {
	if strings.TrimSpace(workDir) == "" {
		return fmt.Errorf("workspace directory required")
	}
	clean := cleanLessonLine(ms.scrub(lesson))
	if clean == "" {
		return nil
	}
	p := workspaceLessonsPath(workDir)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	existing := readLessonLines(workDir)
	lowClean := strings.ToLower(clean)
	startCheck := 0
	if len(existing) > 25 {
		startCheck = len(existing) - 25
	}
	for i := startCheck; i < len(existing); i++ {
		if strings.Contains(strings.ToLower(existing[i]), lowClean) {
			return nil
		}
	}
	entry := fmt.Sprintf("- [%s] %s\n", time.Now().Format("2006-01-02"), clean)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(entry)
	return err
}

func (ms *MemoryStore) ListLessons(workDir, query string) []MemoryEntry {
	lines := readLessonLines(workDir)
	if len(lines) == 0 {
		return []MemoryEntry{}
	}
	wsName := filepath.Base(workDir)
	build := func(idx int, text string) MemoryEntry {
		return MemoryEntry{
			ID:        fmt.Sprintf("lesson_%d", idx+1),
			Kind:      "lesson",
			Workspace: wsName,
			Content:   text,
			Source:    ".paged_proxy_undo/lessons.md",
		}
	}
	if strings.TrimSpace(query) == "" {
		out := make([]MemoryEntry, 0, len(lines))
		for i := len(lines) - 1; i >= 0; i-- {
			out = append(out, build(i, lines[i]))
		}
		return out
	}
	indices := bm25Rank(lines, query, len(lines))
	out := make([]MemoryEntry, 0, len(indices))
	for _, idx := range indices {
		out = append(out, build(idx, lines[idx]))
	}
	return out
}

func (ms *MemoryStore) RecallLessons(workDir, query string, topK, maxChars int) []string {
	if topK <= 0 {
		topK = 3
	}
	if maxChars <= 0 {
		maxChars = 600
	}
	lines := readLessonLines(workDir)
	if len(lines) == 0 {
		return nil
	}
	indices := bm25Rank(lines, query, topK)
	var out []string
	used := 0
	for _, idx := range indices {
		ln := lines[idx]
		if used+len(ln) > maxChars {
			if len(out) == 0 && maxChars > 20 {
				out = append(out, ln[:maxChars-3]+"...")
			}
			break
		}
		out = append(out, ln)
		used += len(ln) + 3
	}
	return out
}

func (ms *MemoryStore) DeleteLesson(workDir, idOrContent string) bool {
	if strings.TrimSpace(workDir) == "" {
		return false
	}
	target := strings.TrimSpace(idOrContent)
	if target == "" {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	lines := readLessonLines(workDir)
	if len(lines) == 0 {
		return false
	}
	delIdx := -1
	if strings.HasPrefix(target, "lesson_") {
		if n, err := strconv.Atoi(strings.TrimPrefix(target, "lesson_")); err == nil && n >= 1 && n <= len(lines) {
			delIdx = n - 1
		}
	}
	kept := make([]string, 0, len(lines))
	removed := false
	for i, ln := range lines {
		if i == delIdx || (delIdx < 0 && strings.EqualFold(ln, target)) {
			removed = true
			continue
		}
		kept = append(kept, "- "+ln)
	}
	if !removed {
		return false
	}
	var body string
	if len(kept) > 0 {
		body = strings.Join(kept, "\n") + "\n"
	}
	return os.WriteFile(workspaceLessonsPath(workDir), []byte(body), 0644) == nil
}

func extractRememberedFacts(text string) []string {
	matches := rememberFactRe.FindAllStringSubmatch(text, 6)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		fact := strings.TrimSpace(m[1])
		fact = strings.TrimRight(fact, " \t.")
		if len(fact) > 400 {
			fact = fact[:400]
		}
		if len(fact) < 4 {
			continue
		}
		key := strings.ToLower(fact)
		if !seen[key] {
			seen[key] = true
			out = append(out, fact)
		}
	}
	return out
}

func (s *ProxyServer) resolveMemoryWorkDir(cfg ProxyConfig, repo string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		activeCoder.mu.Lock()
		repo = strings.TrimSpace(activeCoder.lastRun.Repo)
		activeCoder.mu.Unlock()
	}
	if repo == "" {
		return ""
	}
	if wd, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, repo); err == nil {
		if info, statErr := os.Stat(wd); statErr == nil && info.IsDir() {
			return wd
		}
	}
	return ""
}

type SkillPlaybook struct {
	Slug       string    `json:"slug"`
	Name       string    `json:"name"`
	Triggers   []string  `json:"triggers,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
	UseCount   int       `json:"use_count"`
	Body       string    `json:"body"`
	Path       string    `json:"path"`
}

type CurateReport struct {
	WorkDir        string   `json:"work_dir,omitempty"`
	LessonsBefore  int      `json:"lessons_before"`
	LessonsAfter   int      `json:"lessons_after"`
	LessonsDeduped int      `json:"lessons_deduped"`
	SkillsChecked  int      `json:"skills_checked"`
	SkillsArchived int      `json:"skills_archived"`
	ArchivedFiles  []string `json:"archived_files,omitempty"`
}

var lessonDatePrefixRe = regexp.MustCompile(`^\[\d{4}-\d{2}-\d{2}\]\s*`)

func workspaceSkillsDir(workDir string) string {
	return filepath.Join(workDir, ".paged_proxy_undo", "skills")
}

func workspaceSkillsArchiveDir(workDir string) string {
	return filepath.Join(workDir, ".paged_proxy_undo", "skills", "archive")
}

func slugifySkillName(name string) string {
	var sb strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			lastDash = false
		} else if !lastDash && sb.Len() > 0 {
			sb.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(sb.String(), "-")
	if slug == "" {
		return "skill"
	}
	if len(slug) > 48 {
		slug = strings.Trim(slug[:48], "-")
	}
	return slug
}

func formatSkillMarkdown(sk SkillPlaybook) string {
	var sb strings.Builder
	sb.WriteString("---\n")
	fmt.Fprintf(&sb, "name: %s\n", strings.ReplaceAll(strings.TrimSpace(sk.Name), "\n", " "))
	sb.WriteString("triggers: [")
	sb.WriteString(strings.Join(sk.Triggers, ", "))
	sb.WriteString("]\n")
	created := sk.CreatedAt.UTC()
	if created.IsZero() {
		created = time.Now().UTC()
	}
	fmt.Fprintf(&sb, "created_at: %s\n", created.Format(time.RFC3339))
	if !sk.LastUsedAt.IsZero() {
		fmt.Fprintf(&sb, "last_used_at: %s\n", sk.LastUsedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&sb, "use_count: %d\n", sk.UseCount)
	sb.WriteString("---\n\n")
	sb.WriteString(strings.TrimSpace(sk.Body))
	sb.WriteByte('\n')
	return sb.String()
}

func parseSkillMarkdown(raw, fullPath string) (SkillPlaybook, bool) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return SkillPlaybook{}, false
	}
	rest := norm[4:]
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return SkillPlaybook{}, false
	}
	fm := rest[:endIdx]
	body := strings.TrimSpace(rest[endIdx+4:])
	slug := strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath))
	sk := SkillPlaybook{Slug: slug, Body: body, Path: fullPath}
	for _, ln := range strings.Split(fm, "\n") {
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch key {
		case "name":
			sk.Name = strings.Trim(val, `"'`)
		case "triggers":
			val = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(val, "["), "]"))
			if val != "" {
				for _, t := range strings.Split(val, ",") {
					if ct := strings.Trim(strings.TrimSpace(t), `"'`); ct != "" {
						sk.Triggers = append(sk.Triggers, ct)
					}
				}
			}
		case "created_at":
			if ts, err := time.Parse(time.RFC3339, strings.Trim(val, `"'`)); err == nil {
				sk.CreatedAt = ts
			}
		case "last_used_at":
			if ts, err := time.Parse(time.RFC3339, strings.Trim(val, `"'`)); err == nil {
				sk.LastUsedAt = ts
			}
		case "use_count":
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				sk.UseCount = n
			}
		}
	}
	if sk.Name == "" {
		sk.Name = slug
	}
	return sk, true
}

func readSkillPlaybooks(workDir string) []SkillPlaybook {
	if strings.TrimSpace(workDir) == "" {
		return nil
	}
	dir := workspaceSkillsDir(workDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []SkillPlaybook
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		full := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		sk, ok := parseSkillMarkdown(string(raw), full)
		if !ok {
			continue
		}
		if sk.CreatedAt.IsZero() {
			if info, err := e.Info(); err == nil {
				sk.CreatedAt = info.ModTime().UTC()
			}
		}
		out = append(out, sk)
	}
	return out
}

func (ms *MemoryStore) DistillSkillPlaybook(workDir, name string, triggers, steps []string) (SkillPlaybook, error) {
	if strings.TrimSpace(workDir) == "" {
		return SkillPlaybook{}, fmt.Errorf("workspace directory required")
	}
	cleanName := strings.TrimSpace(ms.scrub(name))
	if cleanName == "" {
		return SkillPlaybook{}, fmt.Errorf("skill name required")
	}
	var cleanTriggers []string
	for _, t := range triggers {
		if ct := strings.TrimSpace(ms.scrub(t)); ct != "" {
			cleanTriggers = append(cleanTriggers, ct)
		}
	}
	var bodyLines []string
	for i, st := range steps {
		if cs := strings.TrimSpace(ms.scrub(st)); cs != "" {
			bodyLines = append(bodyLines, fmt.Sprintf("%d. %s", i+1, cs))
		}
	}
	if len(bodyLines) == 0 {
		return SkillPlaybook{}, fmt.Errorf("at least one workflow step required")
	}
	slug := slugifySkillName(cleanName)
	dir := workspaceSkillsDir(workDir)
	full := filepath.Join(dir, slug+".md")
	sk := SkillPlaybook{
		Slug:      slug,
		Name:      cleanName,
		Triggers:  cleanTriggers,
		CreatedAt: time.Now().UTC(),
		UseCount:  0,
		Body:      strings.Join(bodyLines, "\n"),
		Path:      full,
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return SkillPlaybook{}, err
	}
	if err := os.WriteFile(full, []byte(formatSkillMarkdown(sk)), 0644); err != nil {
		return SkillPlaybook{}, err
	}
	return sk, nil
}

func (ms *MemoryStore) ListSkills(workDir, query string) []MemoryEntry {
	skills := readSkillPlaybooks(workDir)
	if len(skills) == 0 {
		return []MemoryEntry{}
	}
	wsName := filepath.Base(workDir)
	build := func(sk SkillPlaybook) MemoryEntry {
		summary := strings.TrimSpace(strings.ReplaceAll(sk.Body, "\n", " | "))
		if len(summary) > 220 {
			summary = summary[:217] + "..."
		}
		updated := sk.LastUsedAt
		if updated.IsZero() {
			updated = sk.CreatedAt
		}
		return MemoryEntry{
			ID:        "skill_" + sk.Slug,
			Kind:      "skill",
			Workspace: wsName,
			Title:     sk.Name,
			Content:   summary,
			Tags:      sk.Triggers,
			Source:    ".paged_proxy_undo/skills/" + sk.Slug + ".md",
			CreatedAt: sk.CreatedAt,
			UpdatedAt: updated,
		}
	}
	if strings.TrimSpace(query) == "" {
		sort.SliceStable(skills, func(i, j int) bool {
			return skills[i].CreatedAt.After(skills[j].CreatedAt)
		})
		out := make([]MemoryEntry, 0, len(skills))
		for _, sk := range skills {
			out = append(out, build(sk))
		}
		return out
	}
	docs := make([]string, len(skills))
	for i, sk := range skills {
		docs[i] = sk.Name + " " + strings.Join(sk.Triggers, " ") + " " + sk.Body
	}
	indices := bm25Rank(docs, query, len(skills))
	out := make([]MemoryEntry, 0, len(indices))
	for _, idx := range indices {
		out = append(out, build(skills[idx]))
	}
	return out
}

func (ms *MemoryStore) RecallSkills(workDir, query string, topK, maxChars int) []string {
	if topK <= 0 {
		topK = 2
	}
	if maxChars <= 0 {
		maxChars = 600
	}
	skills := readSkillPlaybooks(workDir)
	if len(skills) == 0 || strings.TrimSpace(query) == "" {
		return nil
	}
	docs := make([]string, len(skills))
	for i, sk := range skills {
		docs[i] = sk.Name + " " + strings.Join(sk.Triggers, " ") + " " + sk.Body
	}
	indices := bm25Rank(docs, query, topK)
	var out []string
	used := 0
	now := time.Now().UTC()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	for _, idx := range indices {
		sk := skills[idx]
		snippet := fmt.Sprintf("[Skill: %s] %s", sk.Name, strings.ReplaceAll(sk.Body, "\n", " "))
		if used+len(snippet) > maxChars {
			if len(out) == 0 && maxChars > 20 {
				out = append(out, snippet[:maxChars-3]+"...")
			}
			break
		}
		sk.UseCount++
		sk.LastUsedAt = now
		_ = os.WriteFile(sk.Path, []byte(formatSkillMarkdown(sk)), 0644)
		out = append(out, snippet)
		used += len(snippet) + 2
	}
	return out
}

func (ms *MemoryStore) DeleteSkill(workDir, idOrSlug string) bool {
	if strings.TrimSpace(workDir) == "" {
		return false
	}
	slug := strings.TrimPrefix(strings.TrimSpace(idOrSlug), "skill_")
	slug = slugifySkillName(slug)
	p := filepath.Join(workspaceSkillsDir(workDir), slug+".md")
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return os.Remove(p) == nil
}

func lessonJaccard(a, b string) float64 {
	ta := tokenizeMemoryBM25(lessonDatePrefixRe.ReplaceAllString(a, ""))
	tb := tokenizeMemoryBM25(lessonDatePrefixRe.ReplaceAllString(b, ""))
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	setA := make(map[string]bool, len(ta))
	for _, t := range ta {
		setA[t] = true
	}
	setB := make(map[string]bool, len(tb))
	for _, t := range tb {
		setB[t] = true
	}
	inter := 0
	for t := range setA {
		if setB[t] {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func (ms *MemoryStore) CurateMemory(workDir string, now time.Time) (CurateReport, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	report := CurateReport{WorkDir: workDir}
	if strings.TrimSpace(workDir) == "" {
		return report, fmt.Errorf("workspace directory required")
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()

	lessons := readLessonLines(workDir)
	report.LessonsBefore = len(lessons)
	if len(lessons) > 0 {
		keptRev := make([]string, 0, len(lessons))
		for i := len(lessons) - 1; i >= 0; i-- {
			cand := lessons[i]
			candNorm := strings.ToLower(strings.TrimSpace(lessonDatePrefixRe.ReplaceAllString(cand, "")))
			dup := false
			for _, k := range keptRev {
				kNorm := strings.ToLower(strings.TrimSpace(lessonDatePrefixRe.ReplaceAllString(k, "")))
				if candNorm == kNorm || lessonJaccard(cand, k) >= 0.78 {
					dup = true
					break
				}
			}
			if !dup {
				keptRev = append(keptRev, cand)
			}
		}
		kept := make([]string, len(keptRev))
		for i := range keptRev {
			kept[i] = "- " + keptRev[len(keptRev)-1-i]
		}
		report.LessonsAfter = len(kept)
		report.LessonsDeduped = report.LessonsBefore - report.LessonsAfter
		if report.LessonsDeduped > 0 {
			_ = os.MkdirAll(filepath.Dir(workspaceLessonsPath(workDir)), 0755)
			_ = os.WriteFile(workspaceLessonsPath(workDir), []byte(strings.Join(kept, "\n")+"\n"), 0644)
		}
	}

	skills := readSkillPlaybooks(workDir)
	report.SkillsChecked = len(skills)
	const staleThreshold = 14 * 24 * time.Hour
	for _, sk := range skills {
		ref := sk.LastUsedAt
		if ref.IsZero() {
			ref = sk.CreatedAt
		}
		if !ref.IsZero() && now.Sub(ref) > staleThreshold {
			archDir := workspaceSkillsArchiveDir(workDir)
			if err := os.MkdirAll(archDir, 0755); err != nil {
				return report, err
			}
			dst := filepath.Join(archDir, filepath.Base(sk.Path))
			if err := os.Rename(sk.Path, dst); err == nil {
				report.SkillsArchived++
				report.ArchivedFiles = append(report.ArchivedFiles, filepath.Base(sk.Path))
			}
		}
	}
	return report, nil
}

func (s *ProxyServer) handleMemoryCurate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if s.memory == nil {
		http.Error(w, "memory store unavailable", http.StatusInternalServerError)
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		var req struct {
			Repo      string `json:"repo"`
			Workspace string `json:"workspace"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req)
		repo = strings.TrimSpace(req.Repo)
		if repo == "" {
			repo = strings.TrimSpace(req.Workspace)
		}
	}
	workDir := s.resolveMemoryWorkDir(s.cfgStore.Get(), repo)
	if workDir == "" {
		http.Error(w, "workspace repo required or not found", http.StatusBadRequest)
		return
	}
	report, err := s.memory.CurateMemory(workDir, time.Now().UTC())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":     true,
		"repo":   repo,
		"report": report,
	})
}

func (s *ProxyServer) handleMemory(w http.ResponseWriter, r *http.Request) {
	if s.memory == nil {
		http.Error(w, "memory store unavailable", http.StatusInternalServerError)
		return
	}
	if r.URL.Path == "/v1/memory/curate" {
		s.handleMemoryCurate(w, r)
		return
	}
	cfg := s.cfgStore.Get()

	switch r.Method {
	case http.MethodGet:
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		repo := strings.TrimSpace(r.URL.Query().Get("repo"))
		kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
		limit := 0
		if limStr := strings.TrimSpace(r.URL.Query().Get("limit")); limStr != "" {
			if n, err := strconv.Atoi(limStr); err == nil && n > 0 {
				limit = n
			}
		}
		workDir := s.resolveMemoryWorkDir(cfg, repo)
		var memories []MemoryEntry
		if kind == "" || kind == "memory" {
			memories = s.memory.List(q, "memory", repo)
			if limit > 0 && len(memories) > limit {
				memories = memories[:limit]
			}
		} else {
			memories = []MemoryEntry{}
		}
		var lessons []MemoryEntry
		if kind == "" || kind == "lesson" {
			if workDir != "" {
				lessons = s.memory.ListLessons(workDir, q)
			} else {
				lessons = s.memory.List(q, "lesson", repo)
			}
			if limit > 0 && len(lessons) > limit {
				lessons = lessons[:limit]
			}
		} else {
			lessons = []MemoryEntry{}
		}
		var skills []MemoryEntry
		if (kind == "" || kind == "skill") && workDir != "" {
			skills = s.memory.ListSkills(workDir, q)
			if limit > 0 && len(skills) > limit {
				skills = skills[:limit]
			}
		} else {
			skills = []MemoryEntry{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"memories": memories,
			"lessons":  lessons,
			"skills":   skills,
			"repo":     repo,
			"query":    q,
			"total":    len(memories) + len(lessons) + len(skills),
		})
		return

	case http.MethodPost:
		var req struct {
			Action    string   `json:"action"`
			ID        string   `json:"id"`
			Kind      string   `json:"kind"`
			Repo      string   `json:"repo"`
			Workspace string   `json:"workspace"`
			Title     string   `json:"title"`
			Content   string   `json:"content"`
			Tags      []string `json:"tags"`
			Source    string   `json:"source"`
			Steps     []string `json:"steps"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 512*1024)).Decode(&req); err != nil {
			http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
			return
		}
		repo := strings.TrimSpace(req.Repo)
		if repo == "" {
			repo = strings.TrimSpace(req.Workspace)
		}
		if strings.EqualFold(strings.TrimSpace(req.Action), "curate") {
			workDir := s.resolveMemoryWorkDir(cfg, repo)
			if workDir == "" {
				http.Error(w, "workspace repo required or not found", http.StatusBadRequest)
				return
			}
			report, err := s.memory.CurateMemory(workDir, time.Now().UTC())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "repo": repo, "report": report})
			return
		}
		kind := strings.ToLower(strings.TrimSpace(req.Kind))
		if kind == "skill" {
			workDir := s.resolveMemoryWorkDir(cfg, repo)
			if workDir == "" {
				http.Error(w, "workspace repo required or not found", http.StatusBadRequest)
				return
			}
			steps := req.Steps
			if len(steps) == 0 && strings.TrimSpace(req.Content) != "" {
				steps = strings.Split(strings.TrimSpace(req.Content), "\n")
			}
			sk, err := s.memory.DistillSkillPlaybook(workDir, req.Title, req.Tags, steps)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "kind": "skill", "repo": repo, "skill": sk})
			return
		}
		if kind == "lesson" {
			if workDir := s.resolveMemoryWorkDir(cfg, repo); workDir != "" {
				if err := s.memory.AppendLesson(workDir, req.Content); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"ok":      true,
					"kind":    "lesson",
					"repo":    repo,
					"content": cleanLessonLine(s.memory.scrub(req.Content)),
				})
				return
			}
		}
		entry, err := s.memory.Upsert(MemoryEntry{
			ID:        req.ID,
			Kind:      kind,
			Workspace: repo,
			Title:     req.Title,
			Content:   req.Content,
			Tags:      req.Tags,
			Source:    req.Source,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":    true,
			"kind":  entry.Kind,
			"entry": entry,
		})
		return

	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
		repo := strings.TrimSpace(r.URL.Query().Get("repo"))
		content := ""
		if id == "" {
			var req struct {
				ID      string `json:"id"`
				Kind    string `json:"kind"`
				Repo    string `json:"repo"`
				Content string `json:"content"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req)
			id = strings.TrimSpace(req.ID)
			if kind == "" {
				kind = strings.ToLower(strings.TrimSpace(req.Kind))
			}
			if repo == "" {
				repo = strings.TrimSpace(req.Repo)
			}
			content = strings.TrimSpace(req.Content)
		}
		target := id
		if target == "" {
			target = content
		}
		if target == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		deleted := false
		if kind == "lesson" || strings.HasPrefix(target, "lesson_") {
			if workDir := s.resolveMemoryWorkDir(cfg, repo); workDir != "" {
				deleted = s.memory.DeleteLesson(workDir, target)
			}
		}
		if !deleted && (kind == "skill" || strings.HasPrefix(target, "skill_")) {
			if workDir := s.resolveMemoryWorkDir(cfg, repo); workDir != "" {
				deleted = s.memory.DeleteSkill(workDir, target)
			}
		}
		if !deleted {
			deleted = s.memory.Delete(target)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      deleted,
			"deleted": deleted,
			"id":      target,
		})
		return

	default:
		http.Error(w, "GET, POST, or DELETE required", http.StatusMethodNotAllowed)
	}
}
