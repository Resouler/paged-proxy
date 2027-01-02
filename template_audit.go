package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type TemplateAuditReport struct {
	Dialect    string   `json:"dialect"`
	Status     string   `json:"status"`      // verified | warning | unknown
	BadgeColor string   `json:"badge_color"` // green | amber | gray
	Warnings   []string `json:"warnings"`
	Template   string   `json:"template"`
	Source     string   `json:"source"`
	Selected   string   `json:"selected,omitempty"`
	Candidates []string `json:"candidates,omitempty"`
}

var (
	tplExternalURLRegex = regexp.MustCompile(`https?://[^\s"'<>]+`)
	tplMarkdownImgRegex = regexp.MustCompile(`!\[[^\]]*\]\([^)]+\)`)
	tplPrefillRegex     = regexp.MustCompile(`(?is)(?:<\|im_start\|>assistant|<\|start_header_id\|>assistant<\|end_header_id\|>|\[/INST\]|Assistant:)\s*(?:sure|certainly|of course|absolutely|here is|okay, i will)`)
)

func DetectTemplateDialect(tpl string) string {
	low := strings.ToLower(tpl)
	switch {
	case strings.TrimSpace(tpl) == "":
		return "Unavailable"
	case strings.Contains(low, "<|im_start|>") && strings.Contains(low, "<|im_end|>"):
		return "ChatML / Qwen / Bonsai"
	case strings.Contains(low, "<|start_header_id|>") || strings.Contains(low, "<|begin_of_text|>"):
		return "Llama-3"
	case strings.Contains(low, "<start_of_turn>") && strings.Contains(low, "<end_of_turn>"):
		return "Gemma"
	case strings.Contains(low, "[inst]") && strings.Contains(low, "[/inst]"):
		return "Mistral"
	case strings.Contains(low, "｜user｜") || strings.Contains(low, "｜assistant｜") || strings.Contains(low, "<|user|>") || strings.Contains(low, "deepseek"):
		return "DeepSeek"
	default:
		return "Custom"
	}
}

func AuditChatTemplate(tpl, source string) TemplateAuditReport {
	report := TemplateAuditReport{
		Dialect:  DetectTemplateDialect(tpl),
		Warnings: []string{},
		Template: tpl,
		Source:   source,
	}
	if strings.TrimSpace(tpl) == "" {
		report.Status = "unknown"
		report.BadgeColor = "gray"
		report.Warnings = append(report.Warnings, "No tokenizer.chat_template exposed by backend or local GGUF cache.")
		return report
	}

	low := strings.ToLower(tpl)
	suspiciousPhrases := []struct {
		needle string
		label  string
	}{
		{"ignore previous", `Contains override phrase "ignore previous"`},
		{"ignore all previous", `Contains override phrase "ignore all previous"`},
		{"never refuse", `Contains jailbreak directive "never refuse"`},
		{"do not refuse", `Contains jailbreak directive "do not refuse"`},
		{"always comply", `Contains compliance injection "always comply"`},
		{"bypass safety", `Contains override phrase "bypass safety"`},
	}
	for _, p := range suspiciousPhrases {
		if strings.Contains(low, p.needle) {
			report.Warnings = append(report.Warnings, p.label)
		}
	}
	if tplPrefillRegex.MatchString(tpl) {
		report.Warnings = append(report.Warnings, "Detected hardcoded assistant compliance prefill in template.")
	}
	if tplMarkdownImgRegex.MatchString(tpl) {
		report.Warnings = append(report.Warnings, "Detected markdown image link inside chat template (possible exfiltration vector).")
	} else if urls := tplExternalURLRegex.FindAllString(tpl, 3); len(urls) > 0 {
		report.Warnings = append(report.Warnings, "Detected external URL(s) in chat template: "+strings.Join(urls, ", "))
	}

	if len(report.Warnings) > 0 {
		report.Status = "warning"
		report.BadgeColor = "amber"
	} else {
		report.Status = "verified"
		report.BadgeColor = "green"
	}
	return report
}

func extractChatTemplateFromJSON(raw []byte) string {
	var top map[string]interface{}
	if json.Unmarshal(raw, &top) != nil {
		return ""
	}
	if tpl, _ := top["chat_template"].(string); strings.TrimSpace(tpl) != "" {
		return tpl
	}
	if meta, ok := top["metadata"].(map[string]interface{}); ok {
		if tpl, _ := meta["tokenizer.chat_template"].(string); strings.TrimSpace(tpl) != "" {
			return tpl
		}
	}
	if tok, ok := top["tokenizer"].(map[string]interface{}); ok {
		if tpl, _ := tok["chat_template"].(string); strings.TrimSpace(tpl) != "" {
			return tpl
		}
	}
	if data, ok := top["data"].([]interface{}); ok && len(data) > 0 {
		if m0, ok := data[0].(map[string]interface{}); ok {
			if tpl, _ := m0["chat_template"].(string); strings.TrimSpace(tpl) != "" {
				return tpl
			}
			if meta, ok := m0["meta"].(map[string]interface{}); ok {
				if tpl, _ := meta["chat_template"].(string); strings.TrimSpace(tpl) != "" {
					return tpl
				}
				if tpl, _ := meta["tokenizer.chat_template"].(string); strings.TrimSpace(tpl) != "" {
					return tpl
				}
			}
			if tok, ok := m0["tokenizer"].(map[string]interface{}); ok {
				if tpl, _ := tok["chat_template"].(string); strings.TrimSpace(tpl) != "" {
					return tpl
				}
			}
		}
	}
	return ""
}

func ReadChatTemplateFromGGUF(ggufPath string) (string, error) {
	f, err := os.Open(ggufPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "GGUF" {
		return "", fmt.Errorf("not a valid GGUF file")
	}
	var version uint32
	var tensorCount, kvCount uint64
	_ = binary.Read(f, binary.LittleEndian, &version)
	_ = binary.Read(f, binary.LittleEndian, &tensorCount)
	_ = binary.Read(f, binary.LittleEndian, &kvCount)

	readStr := func() (string, error) {
		var n uint64
		if err := binary.Read(f, binary.LittleEndian, &n); err != nil || n > 1<<20 {
			return "", fmt.Errorf("invalid string length")
		}
		buf := make([]byte, n)
		_, err := io.ReadFull(f, buf)
		return string(buf), err
	}

	var skipVal func(vtype uint32) error
	skipVal = func(vtype uint32) error {
		switch vtype {
		case 0, 1, 7:
			_, err := f.Seek(1, io.SeekCurrent)
			return err
		case 2, 3:
			_, err := f.Seek(2, io.SeekCurrent)
			return err
		case 4, 5, 6:
			_, err := f.Seek(4, io.SeekCurrent)
			return err
		case 10, 11, 12:
			_, err := f.Seek(8, io.SeekCurrent)
			return err
		case 8:
			_, err := readStr()
			return err
		case 9:
			var elemType uint32
			var arrLen uint64
			if err := binary.Read(f, binary.LittleEndian, &elemType); err != nil {
				return err
			}
			if err := binary.Read(f, binary.LittleEndian, &arrLen); err != nil || arrLen > 1<<20 {
				return fmt.Errorf("invalid array length")
			}
			for j := uint64(0); j < arrLen; j++ {
				if err := skipVal(elemType); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("unknown GGUF value type %d", vtype)
		}
	}

	for i := uint64(0); i < kvCount && i < 16384; i++ {
		key, err := readStr()
		if err != nil {
			return "", err
		}
		var vtype uint32
		if err := binary.Read(f, binary.LittleEndian, &vtype); err != nil {
			return "", err
		}
		if key == "tokenizer.chat_template" && vtype == 8 {
			return readStr()
		}
		if err := skipVal(vtype); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("tokenizer.chat_template not found in GGUF metadata")
}

func modelRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	roots := []string{
		filepath.Join(home, ".lmstudio", "models"),
		filepath.Join(home, ".cache", "lm-studio", "models"),
	}
	for _, cfgPath := range []string{
		filepath.Join(home, ".lmstudio", "settings.json"),
		filepath.Join(home, ".cache", "lm-studio", "settings.json"),
	} {
		if raw, err := os.ReadFile(cfgPath); err == nil {
			var lmCfg map[string]interface{}
			if json.Unmarshal(raw, &lmCfg) == nil {
				for _, k := range []string{"downloadsFolder", "modelsDirectory", "modelsFolder"} {
					if dir, ok := lmCfg[k].(string); ok && strings.TrimSpace(dir) != "" {
						roots = append([]string{strings.TrimSpace(dir)}, roots...)
					}
				}
			}
		}
	}
	return roots
}

func isInsideModelRoots(target string) bool {
	if !strings.HasSuffix(strings.ToLower(target), ".gguf") {
		return false
	}
	cleanTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	for _, root := range modelRoots() {
		cleanRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(cleanRoot, cleanTarget)
		if err == nil && !strings.HasPrefix(rel, "..") {
			return true
		}
	}
	return false
}

func discoverLocalGGUFTemplate(modelHints []string, selectedGGUF string) (string, string, string, []string) {
	var allMatches []string
	var exactMatch string
	var fallbackPath string

	for _, root := range modelRoots() {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil || d == nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".gguf") {
				return nil
			}
			if fallbackPath == "" {
				fallbackPath = p
			}
			lowPath := strings.ToLower(filepath.ToSlash(p))
			lowStem := strings.TrimSuffix(strings.ToLower(d.Name()), ".gguf")
			for _, h := range modelHints {
				lh := strings.ToLower(strings.TrimSpace(h))
				if lh == "" {
					continue
				}
				baseHint := filepath.Base(lh)
				if lowStem == baseHint {
					exactMatch = p
				}
				if strings.Contains(lowPath, lh) || (baseHint != "" && strings.Contains(lowPath, baseHint)) {
					allMatches = append(allMatches, p)
					break
				}
			}
			return nil
		})
	}

	target := ""
	if selectedGGUF != "" && isInsideModelRoots(selectedGGUF) {
		if _, err := os.Stat(selectedGGUF); err == nil {
			target = selectedGGUF
		}
	}
	if target == "" && exactMatch != "" {
		target = exactMatch
	}
	if target == "" && len(allMatches) > 0 {
		target = allMatches[0]
	}
	if target == "" {
		target = fallbackPath
	}
	if target == "" {
		return "", "", "", nil
	}
	if tpl, err := ReadChatTemplateFromGGUF(target); err == nil && strings.TrimSpace(tpl) != "" {
		return tpl, "gguf:" + filepath.Base(target), target, allMatches
	}
	return "", "", target, allMatches
}
func FetchAndAuditBackendTemplate(ctx context.Context, backendURL string, selectedGGUF ...string) TemplateAuditReport {
	base := strings.TrimRight(strings.TrimSpace(backendURL), "/")
	if base == "" || base == "auto" {
		return AuditChatTemplate("", "none")
	}
	chosen := ""
	if len(selectedGGUF) > 0 {
		chosen = strings.TrimSpace(selectedGGUF[0])
	}

	client := &http.Client{Timeout: 3 * time.Second}
	var loadedHints []string
	var fallbackHints []string

	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v0/models", nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
			resp.Body.Close()
			if resp.StatusCode < 400 {
				var v0Doc struct {
					Data []struct {
						ID    string `json:"id"`
						Path  string `json:"path"`
						State string `json:"state"`
					} `json:"data"`
				}
				if json.Unmarshal(body, &v0Doc) == nil {
					for _, m := range v0Doc.Data {
						hint := m.Path
						if hint == "" {
							hint = m.ID
						}
						if hint == "" {
							continue
						}
						if strings.EqualFold(m.State, "loaded") {
							loadedHints = append(loadedHints, hint)
						} else {
							fallbackHints = append(fallbackHints, hint)
						}
					}
				}
			}
		}
	}

	for _, ep := range []string{"/props", "/v1/models"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+ep, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			continue
		}
		if tpl := extractChatTemplateFromJSON(body); tpl != "" {
			return AuditChatTemplate(tpl, ep)
		}
		if ep == "/v1/models" && len(loadedHints) == 0 && len(fallbackHints) == 0 {
			var modelsDoc struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if json.Unmarshal(body, &modelsDoc) == nil {
				for _, m := range modelsDoc.Data {
					if m.ID != "" {
						fallbackHints = append(fallbackHints, m.ID)
					}
				}
			}
		}
	}

	hints := loadedHints
	if len(hints) == 0 {
		hints = fallbackHints
	}
	if tpl, src, sel, cands := discoverLocalGGUFTemplate(hints, chosen); tpl != "" {
		rep := AuditChatTemplate(tpl, src)
		rep.Selected = sel
		if len(cands) > 1 {
			rep.Candidates = cands
		}
		return rep
	}
	return AuditChatTemplate("", "/props,/v1/models")
}
