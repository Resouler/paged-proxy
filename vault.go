package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type SecretFinding struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Kind    string `json:"kind"`
	Preview string `json:"preview"`
}

var secretPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"Private Key", regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)},
	{"OpenAI/API Key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`)},
	{"Stripe Key", regexp.MustCompile(`\b(?:sk|rk)_live_[0-9a-zA-Z]{16,}\b`)},
	{"GitHub PAT", regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs)_[A-Za-z0-9]{20,}\b`)},
	{"GitHub Fine-Grained PAT", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`)},
	{"AWS Access Key", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"Google API Key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`)},
	{"Bearer Token", regexp.MustCompile(`Bearer\s+[A-Za-z0-9._-]{20,}`)},
}

var diffHunkStartRegex = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

func maskSecretPreview(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) <= 10 {
		return "[REDACTED]"
	}
	return raw[:4] + "..." + raw[len(raw)-4:]
}

func isSecretScannerExcludedFile(path string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	return base == "selftest.go" || strings.HasSuffix(base, "_test.go")
}

func ScanTextForSecrets(fileLabel, text string) []SecretFinding {
	var out []SecretFinding
	if isSecretScannerExcludedFile(fileLabel) || strings.TrimSpace(text) == "" {
		return out
	}
	if pm := secretPatterns[0].re.FindStringIndex(text); pm != nil {
		out = append(out, SecretFinding{
			File:    fileLabel,
			Line:    1 + strings.Count(text[:pm[0]], "\n"),
			Kind:    secretPatterns[0].kind,
			Preview: maskSecretPreview(text[pm[0]:pm[1]]),
		})
	}
	lines := strings.Split(text, "\n")
	for idx, line := range lines {
		for _, pat := range secretPatterns[1:] {
			if m := pat.re.FindString(line); m != "" {
				out = append(out, SecretFinding{
					File:    fileLabel,
					Line:    idx + 1,
					Kind:    pat.kind,
					Preview: maskSecretPreview(m),
				})
			}
		}
	}
	return out
}

func ScanDirectoryForSecrets(root string) []SecretFinding {
	var findings []SecretFinding
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			base := info.Name()
			if base == ".git" || base == "node_modules" || base == ".paged_proxy_undo" {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Size() > 512*1024 || isSecretScannerExcludedFile(info.Name()) {
			return nil
		}
		data, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if rel == "" {
			rel = path
		}
		findings = append(findings, ScanTextForSecrets(rel, string(data))...)
		if len(findings) >= 50 {
			return io.EOF
		}
		return nil
	})
	return findings
}

func ScanGitDiffForSecrets(diffText string) []SecretFinding {
	var findings []SecretFinding
	if strings.TrimSpace(diffText) == "" {
		return findings
	}
	curFile := "git_diff"
	curLine := 0
	var addedLines []string
	var addedLineNums []int
	flushAdded := func() {
		if len(addedLines) == 0 || isSecretScannerExcludedFile(curFile) {
			addedLines = addedLines[:0]
			addedLineNums = addedLineNums[:0]
			return
		}
		joined := strings.Join(addedLines, "\n")
		if pm := secretPatterns[0].re.FindStringIndex(joined); pm != nil {
			idx := strings.Count(joined[:pm[0]], "\n")
			ln := 0
			if idx < len(addedLineNums) {
				ln = addedLineNums[idx]
			}
			findings = append(findings, SecretFinding{
				File:    curFile,
				Line:    ln,
				Kind:    secretPatterns[0].kind,
				Preview: maskSecretPreview(joined[pm[0]:pm[1]]),
			})
		}
		addedLines = addedLines[:0]
		addedLineNums = addedLineNums[:0]
	}
	for _, line := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flushAdded()
			fields := strings.Fields(line)
			if len(fields) >= 4 {
				curFile = strings.TrimPrefix(fields[3], "b/")
			}
			curLine = 0
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			flushAdded()
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p != "/dev/null" {
				curFile = strings.TrimPrefix(p, "b/")
			}
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			continue
		}
		if m := diffHunkStartRegex.FindStringSubmatch(line); len(m) > 1 {
			_, _ = fmt.Sscanf(m[1], "%d", &curLine)
			continue
		}
		if strings.HasPrefix(line, "+") {
			if !isSecretScannerExcludedFile(curFile) {
				added := line[1:]
				addedLines = append(addedLines, added)
				addedLineNums = append(addedLineNums, curLine)
				for _, pat := range secretPatterns[1:] {
					if m := pat.re.FindString(added); m != "" {
						findings = append(findings, SecretFinding{
							File:    curFile,
							Line:    curLine,
							Kind:    pat.kind,
							Preview: maskSecretPreview(m),
						})
					}
				}
			}
			curLine++
		} else if !strings.HasPrefix(line, "-") && !strings.HasPrefix(line, `\`) && curLine > 0 {
			curLine++
		}
	}
	flushAdded()
	return findings
}

func ScrubSecretRegexes(text string) string {
	out := text
	for _, pat := range secretPatterns {
		out = pat.re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	return out
}

type VaultManager struct {
	cfgStore      *ConfigStore
	auth          *RemoteAuthManager
	alerts        *AlertDispatcher
	mu            sync.Mutex
	secrets       map[string]string
	unlockedUntil time.Time
}

func NewVaultManager(cs *ConfigStore, auth *RemoteAuthManager, alerts *AlertDispatcher) *VaultManager {
	return &VaultManager{
		cfgStore: cs,
		auth:     auth,
		alerts:   alerts,
		secrets:  make(map[string]string),
	}
}

func deriveVaultKey(totpSecret string) [32]byte {
	return sha256.Sum256([]byte(strings.TrimSpace(totpSecret) + ":vault"))
}

func (vm *VaultManager) is2FAActive(cfg ProxyConfig) bool {
	return cfg.Security.Remote2FAEnabled && strings.TrimSpace(cfg.Security.TOTPSecret) != ""
}

func (vm *VaultManager) IsUnlocked() bool {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return vm.isUnlockedLocked()
}

func (vm *VaultManager) isUnlockedLocked() bool {
	if vm.unlockedUntil.IsZero() || time.Now().After(vm.unlockedUntil) {
		for k := range vm.secrets {
			delete(vm.secrets, k)
		}
		vm.unlockedUntil = time.Time{}
		return false
	}
	return true
}

func (vm *VaultManager) Lock() {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	for k := range vm.secrets {
		delete(vm.secrets, k)
	}
	vm.unlockedUntil = time.Time{}
}

func (vm *VaultManager) Unlock(totpCode string) (time.Time, int, error) {
	cfg := vm.cfgStore.Get()
	if !vm.is2FAActive(cfg) {
		return time.Time{}, 0, errors.New("2FA prerequisite not active: enable TOTP 2FA before unlocking vault")
	}
	if !VerifyTOTP(cfg.Security.TOTPSecret, totpCode, time.Now()) {
		return time.Time{}, 0, errors.New("invalid 6-digit TOTP code")
	}

	ttl := cfg.Security.VaultUnlockTTLMinutes
	if ttl < HardcodedMinVaultTTLMinutes {
		ttl = HardcodedMinVaultTTLMinutes
	}

	vm.mu.Lock()
	defer vm.mu.Unlock()

	loaded, err := vm.loadAndDecryptLocked(cfg)
	if err != nil {
		return time.Time{}, 0, err
	}
	vm.secrets = loaded
	vm.unlockedUntil = time.Now().Add(time.Duration(ttl) * time.Minute)
	if vm.alerts != nil {
		go vm.alerts.Dispatch("on_2fa_or_vault_access", "Secret Vault Unlocked", fmt.Sprintf("Vault unlocked for %d minutes", ttl))
	}
	return vm.unlockedUntil, ttl, nil
}

func (vm *VaultManager) loadAndDecryptLocked(cfg ProxyConfig) (map[string]string, error) {
	path := cfg.Security.VaultFile
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		raw = data
	}
	key := deriveVaultKey(cfg.Security.TOTPSecret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return nil, errors.New("corrupt vault.enc payload")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return nil, fmt.Errorf("vault decryption failed: %w", err)
	}
	out := make(map[string]string)
	if len(plain) > 0 {
		if err := json.Unmarshal(plain, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (vm *VaultManager) saveEncryptedLocked(cfg ProxyConfig) error {
	plain, err := json.Marshal(vm.secrets)
	if err != nil {
		return err
	}
	key := deriveVaultKey(cfg.Security.TOTPSecret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	sealed := gcm.Seal(nonce, nonce, plain, nil)
	encoded := base64.StdEncoding.EncodeToString(sealed)
	if dir := filepath.Dir(cfg.Security.VaultFile); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0700)
	}
	return os.WriteFile(cfg.Security.VaultFile, []byte(encoded), 0600)
}

func (vm *VaultManager) SetSecret(name, value string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("secret name required")
	}
	cfg := vm.cfgStore.Get()
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if !vm.isUnlockedLocked() {
		return errors.New("vault is locked")
	}
	vm.secrets[name] = value
	return vm.saveEncryptedLocked(cfg)
}

func (vm *VaultManager) DeleteSecret(name string) error {
	cfg := vm.cfgStore.Get()
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if !vm.isUnlockedLocked() {
		return errors.New("vault is locked")
	}
	delete(vm.secrets, name)
	return vm.saveEncryptedLocked(cfg)
}

func (vm *VaultManager) GetSecrets() (map[string]string, error) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if !vm.isUnlockedLocked() {
		return nil, errors.New("vault is locked")
	}
	cp := make(map[string]string, len(vm.secrets))
	for k, v := range vm.secrets {
		cp[k] = v
	}
	return cp, nil
}

func (vm *VaultManager) ScrubSecrets(text string) string {
	out := ScrubSecretRegexes(text)
	if vm == nil {
		return out
	}
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if !vm.isUnlockedLocked() {
		return out
	}
	for _, val := range vm.secrets {
		if len(val) >= 6 && strings.Contains(out, val) {
			out = strings.ReplaceAll(out, val, "[REDACTED_VAULT_SECRET]")
		}
	}
	return out
}

func (vm *VaultManager) Status() map[string]interface{} {
	cfg := vm.cfgStore.Get()
	vm.mu.Lock()
	unlocked := vm.isUnlockedLocked()
	until := vm.unlockedUntil
	count := len(vm.secrets)
	vm.mu.Unlock()

	ttl := cfg.Security.VaultUnlockTTLMinutes
	if ttl < HardcodedMinVaultTTLMinutes {
		ttl = HardcodedMinVaultTTLMinutes
	}
	remSec := 0
	if unlocked {
		remSec = int(time.Until(until).Seconds())
		if remSec < 0 {
			remSec = 0
		}
	}
	_, existsErr := os.Stat(cfg.Security.VaultFile)
	return map[string]interface{}{
		"twofa_active":       vm.is2FAActive(cfg),
		"unlocked":           unlocked,
		"remaining_seconds":  remSec,
		"ttl_minutes":        ttl,
		"min_ttl_floor":      HardcodedMinVaultTTLMinutes,
		"secret_count":       count,
		"vault_file_present": existsErr == nil,
	}
}

func (vm *VaultManager) HandleVaultStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(vm.Status())
}

func (vm *VaultManager) HandleVaultUnlock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	clientKey := clientKeyForRateLimit(r)
	if vm.auth != nil {
		if locked, retrySec := vm.auth.isRateLimited(clientKey); locked {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"unlocked":        false,
				"error":           "rate_limited",
				"retry_after_sec": retrySec,
			})
			return
		}
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	until, ttl, err := vm.Unlock(req.Code)
	if err != nil {
		status := http.StatusForbidden
		if vm.auth != nil {
			if locked, _ := vm.auth.checkAndRecordAttempt(clientKey, false); locked {
				status = http.StatusTooManyRequests
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"unlocked": false, "error": err.Error()})
		return
	}
	if vm.auth != nil {
		_, _ = vm.auth.checkAndRecordAttempt(clientKey, true)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"unlocked":       true,
		"ttl_minutes":    ttl,
		"unlocked_until": until.Format(time.RFC3339),
	})
}

func (vm *VaultManager) HandleVaultLock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	vm.Lock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"unlocked": false})
}

func (vm *VaultManager) HandleVaultSecrets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		sec, err := vm.GetSecrets()
		if err != nil {
			http.Error(w, err.Error(), http.StatusLocked)
			return
		}
		keys := make([]string, 0, len(sec))
		masked := make(map[string]string, len(sec))
		for k, v := range sec {
			keys = append(keys, k)
			masked[k] = maskSecretPreview(v)
		}
		sort.Strings(keys)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": keys, "masked": masked})
	case http.MethodPost:
		var req struct {
			Action string `json:"action"`
			Name   string `json:"name"`
			Value  string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Action == "delete" {
			if err := vm.DeleteSecret(req.Name); err != nil {
				http.Error(w, err.Error(), http.StatusLocked)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"deleted": req.Name})
			return
		}
		if err := vm.SetSecret(req.Name, req.Value); err != nil {
			http.Error(w, err.Error(), http.StatusLocked)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"saved": req.Name})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Project Git Repo Sandbox ---

func sanitizeRepoDirName(repoURL string) string {
	clean := strings.TrimRight(strings.TrimSpace(repoURL), "/")
	clean = strings.TrimSuffix(clean, ".git")
	base := filepath.Base(clean)
	var sb strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			sb.WriteRune(r)
		}
	}
	res := strings.Trim(sb.String(), ".")
	if res == "" || res == "." || res == ".." {
		return "project_repo"
	}
	return res
}

func resolveWorkspaceRepoPath(workspacesDir, repoName string) (string, error) {
	if strings.TrimSpace(workspacesDir) == "" {
		workspacesDir = "workspaces"
	}
	safeName := sanitizeRepoDirName(repoName)
	absRoot, err := filepath.Abs(workspacesDir)
	if err != nil {
		return "", err
	}
	absTarget := filepath.Join(absRoot, safeName)
	if !strings.HasPrefix(absTarget, absRoot+string(filepath.Separator)) {
		return "", errors.New("invalid repository path")
	}
	return absTarget, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func resolveSyncBaseRef(dest string) string {
	if _, err := runGit(dest, "remote", "get-url", "origin"); err == nil {
		_, _ = runGit(dest, "fetch", "origin", "--prune")
		if _, err := runGit(dest, "rev-parse", "--verify", "refs/remotes/origin/main"); err == nil {
			return "origin/main"
		}
		if sym, err := runGit(dest, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil && sym != "" {
			return sym
		}
		if _, err := runGit(dest, "rev-parse", "--verify", "refs/remotes/origin/master"); err == nil {
			return "origin/master"
		}
	}
	if _, err := runGit(dest, "rev-parse", "--verify", "refs/heads/main"); err == nil {
		return "main"
	}
	if _, err := runGit(dest, "rev-parse", "--verify", "refs/heads/master"); err == nil {
		return "master"
	}
	return "HEAD"
}

func (vm *VaultManager) ImportGitRepo(repoURL string, useFork bool) (map[string]interface{}, error) {
	cfg := vm.cfgStore.Get()
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		return nil, errors.New("repo_url is required")
	}
	wsDir := cfg.WorkspacesDir
	if strings.TrimSpace(wsDir) == "" {
		wsDir = "workspaces"
	}
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		return nil, err
	}
	repoName := sanitizeRepoDirName(repoURL)
	dest, err := resolveWorkspaceRepoPath(wsDir, repoName)
	if err != nil {
		return nil, err
	}

	if _, statErr := os.Stat(dest); statErr != nil {
		forked := false
		if useFork && strings.Contains(repoURL, "github.com") {
			if _, ghErr := exec.LookPath("gh"); ghErr == nil {
				cmd := exec.Command("gh", "repo", "fork", repoURL, "--clone")
				cmd.Dir = wsDir
				if out, fErr := cmd.CombinedOutput(); fErr == nil {
					forked = true
				} else {
					_ = out
				}
			}
		}
		if !forked {
			if out, cErr := runGit("", "clone", repoURL, dest); cErr != nil {
				return nil, fmt.Errorf("git clone failed: %s (%v)", out, cErr)
			}
		}
	}

	baseRef := resolveSyncBaseRef(dest)
	if out, bErr := runGit(dest, "checkout", "-B", "turtle-agent-work", baseRef); bErr != nil {
		return nil, fmt.Errorf("git checkout turtle-agent-work (%s) failed: %s (%v)", baseRef, out, bErr)
	}
	branch, _ := runGit(dest, "rev-parse", "--abbrev-ref", "HEAD")
	status, _ := runGit(dest, "status", "--short")
	findings := ScanDirectoryForSecrets(dest)

	return map[string]interface{}{
		"repo":            repoName,
		"path":            dest,
		"branch":          branch,
		"status":          status,
		"secret_findings": findings,
	}, nil
}

func (vm *VaultManager) DiffGitRepo(repoName string) (map[string]interface{}, error) {
	if strings.TrimSpace(repoName) == "" {
		return nil, errors.New("repo is required")
	}
	cfg := vm.cfgStore.Get()
	dest, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, repoName)
	if err != nil {
		return nil, err
	}
	branch, _ := runGit(dest, "rev-parse", "--abbrev-ref", "HEAD")
	status, _ := runGit(dest, "status", "--short")
	diff, _ := runGit(dest, "diff")
	remoteURL, _ := runGit(dest, "remote", "get-url", "origin")
	findings := ScanGitDiffForSecrets(diff)
	return map[string]interface{}{
		"repo":            sanitizeRepoDirName(repoName),
		"branch":          branch,
		"status":          status,
		"diff":            diff,
		"remote_url":      strings.TrimSpace(remoteURL),
		"secret_findings": findings,
	}, nil
}

func (vm *VaultManager) CommitAndPushGitRepo(repoName, commitMsg string, pushRemote bool) (map[string]interface{}, error) {
	if strings.TrimSpace(repoName) == "" {
		return nil, errors.New("repo is required")
	}
	cfg := vm.cfgStore.Get()
	dest, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, repoName)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(commitMsg) == "" {
		commitMsg = "turtle-agent-work: automated update"
	}
	_, _ = runGit(dest, "add", "-A")
	stagedDiff, _ := runGit(dest, "diff", "--cached")
	findings := ScanGitDiffForSecrets(stagedDiff)
	if len(findings) > 0 {
		_, _ = runGit(dest, "reset", "HEAD")
		if vm.alerts != nil {
			go vm.alerts.Dispatch("on_blocked_or_loop", "Secret Commit Blocked", fmt.Sprintf("Blocked commit in %s (%d secret findings)", repoName, len(findings)))
		}
		return map[string]interface{}{
			"blocked":         true,
			"reason":          "Secrets detected in staged changes; commit blocked.",
			"secret_findings": findings,
		}, errors.New("secret scan blocked commit")
	}

	commitOut, cErr := runGit(dest, "commit", "-m", commitMsg)
	if cErr != nil && !strings.Contains(strings.ToLower(commitOut), "nothing to commit") {
		return nil, fmt.Errorf("git commit failed: %s (%v)", commitOut, cErr)
	}
	pushOut := "skipped (local commit only)"
	if pushRemote {
		branch, _ := runGit(dest, "rev-parse", "--abbrev-ref", "HEAD")
		if branch == "" {
			branch = "turtle-agent-work"
		}
		out, pErr := runGit(dest, "push", "-u", "origin", branch)
		if pErr != nil {
			return nil, fmt.Errorf("git push failed: %s (%v)", out, pErr)
		}
		pushOut = out
	}
	return map[string]interface{}{
		"blocked":    false,
		"commit_out": commitOut,
		"push_out":   pushOut,
	}, nil
}

func (vm *VaultManager) ResetGitRepo(repoName string, confirm bool) error {
	if !confirm {
		return errors.New("explicit confirmation required: confirm=true")
	}
	if strings.TrimSpace(repoName) == "" {
		return errors.New("repo is required")
	}
	cfg := vm.cfgStore.Get()
	dest, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, repoName)
	if err != nil {
		return err
	}
	baseRef := resolveSyncBaseRef(dest)
	if out, err := runGit(dest, "checkout", "-B", "turtle-agent-work", baseRef); err != nil {
		return fmt.Errorf("git checkout failed: %s (%v)", out, err)
	}
	if out, err := runGit(dest, "reset", "--hard", baseRef); err != nil {
		return fmt.Errorf("git reset failed: %s (%v)", out, err)
	}
	_, _ = runGit(dest, "clean", "-fd")
	return nil
}

func (vm *VaultManager) ListWorkspaceRepos() []string {
	cfg := vm.cfgStore.Get()
	wsDir := cfg.WorkspacesDir
	if strings.TrimSpace(wsDir) == "" {
		wsDir = "workspaces"
	}
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		return []string{}
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func (vm *VaultManager) HandleProjectsImport(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"repos": vm.ListWorkspaceRepos()})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RepoURL string `json:"repo_url"`
		UseFork bool   `json:"use_fork"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := vm.ImportGitRepo(req.RepoURL, req.UseFork)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (vm *VaultManager) HandleProjectsDiff(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	if r.Method == http.MethodPost && repo == "" {
		var req struct {
			Repo string `json:"repo"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		repo = req.Repo
	}
	res, err := vm.DiffGitRepo(repo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (vm *VaultManager) HandleProjectsPush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo    string `json:"repo"`
		Message string `json:"message"`
		Push    bool   `json:"push"`
		Reset   bool   `json:"reset"`
		Confirm bool   `json:"confirm"`
		Sync    bool   `json:"sync"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Reset {
		if err := vm.ResetGitRepo(req.Repo, req.Confirm); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"reset": true, "repo": req.Repo})
		return
	}
	if req.Sync && req.Confirm {
		cfg := vm.cfgStore.Get()
		repoDir, err := resolveWorkspaceRepoPath(cfg.WorkspacesDir, req.Repo)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if out, err := runGit(repoDir, "fetch", "origin"); err != nil {
			http.Error(w, fmt.Sprintf("git fetch failed: %s (%v)", out, err), http.StatusBadRequest)
			return
		}
		if _, err := runGit(repoDir, "checkout", "-f", "-B", "main", "origin/main"); err != nil {
			if out2, err2 := runGit(repoDir, "checkout", "-f", "-B", "main", "origin/master"); err2 != nil {
				http.Error(w, fmt.Sprintf("git checkout failed: %s (%v)", out2, err2), http.StatusBadRequest)
				return
			}
		}
		if out, err := runGit(repoDir, "checkout", "-f", "-B", "turtle-agent-work", "main"); err != nil {
			http.Error(w, fmt.Sprintf("git checkout failed: %s (%v)", out, err), http.StatusBadRequest)
			return
		}
		branch, _ := runGit(repoDir, "rev-parse", "--abbrev-ref", "HEAD")
		status, _ := runGit(repoDir, "status", "--short")
		diff, _ := runGit(repoDir, "diff")
		findings := ScanGitDiffForSecrets(diff)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"repo":            req.Repo,
			"path":            repoDir,
			"branch":          branch,
			"status":          status,
			"diff":            diff,
			"secret_findings": findings,
		})
		return
	}
	res, err := vm.CommitAndPushGitRepo(req.Repo, req.Message, req.Push)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if res != nil {
			_ = json.NewEncoder(w).Encode(res)
		} else {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": err.Error()})
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}