package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type TurtleNetBeaconEntry struct {
	Hostname    string `json:"hostname"`
	URL         string `json:"url"`
	TailscaleIP string `json:"tailscale_ip,omitempty"`
	Port        string `json:"port,omitempty"`
	GPU         string `json:"gpu,omitempty"`
	ActiveModel string `json:"active_model,omitempty"`
	UptimeSec   int64  `json:"uptime_seconds"`
	Version     string `json:"version"`
	UpdatedAt   string `json:"updated_at"`
}

type TurtleNetPeerStatus struct {
	URL           string `json:"url"`
	Source        string `json:"source"`
	Hostname      string `json:"hostname,omitempty"`
	Online        bool   `json:"online"`
	LatencyMS     int64  `json:"latency_ms"`
	ActiveModel   string `json:"active_model,omitempty"`
	GPU           string `json:"gpu,omitempty"`
	UptimeSeconds int64  `json:"uptime_seconds,omitempty"`
	Version       string `json:"version,omitempty"`
	UpdatedAt     string `json:"updated_at,omitempty"`
	Error         string `json:"error,omitempty"`
}

var tailscaleCGNAT = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

func isTailscaleIP(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil || ip.IsLoopback() || tailscaleCGNAT == nil {
		return false
	}
	return tailscaleCGNAT.Contains(ip)
}

func (s *ProxyServer) wrapTurtleNetSandbox(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isTailscaleIP(r.RemoteAddr) {
			auth := strings.TrimSpace(r.Header.Get("Authorization"))
			if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
				cfg := s.cfgStore.Get()
				got := strings.TrimSpace(auth[7:])
				want := strings.TrimSpace(cfg.TurtleNetToken)
				if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
					http.Error(w, "forbidden: invalid TurtleNet bearer token", http.StatusForbidden)
					return
				}
				switch r.URL.Path {
				case "/v1/turtlenet/ping", "/v1/coder/run", "/v1/coder/inspire", "/v1/chat/completions":
					next.ServeHTTP(w, r)
					return
				default:
					http.Error(w, "forbidden: remote TurtleNet peer sandboxed", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *ProxyServer) getTurtleNetGitHubToken(cfg ProxyConfig) string {
	if s.vault != nil {
		if secrets, err := s.vault.GetSecrets(); err == nil {
			for _, k := range []string{"TURTLENET_GH_TOKEN", "turtlenet_github_token", "GH_TOKEN", "GITHUB_TOKEN"} {
				if v := strings.TrimSpace(secrets[k]); v != "" {
					return v
				}
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("TURTLENET_GH_TOKEN")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("GH_TOKEN")); v != "" {
		return v
	}
	return strings.TrimSpace(cfg.TurtleNetGitHubToken)
}

func parseTurtleNetRepo(repo string) (string, string, error) {
	clean := strings.Trim(strings.TrimSpace(repo), "/")
	clean = strings.TrimSuffix(clean, ".git")
	parts := strings.Split(clean, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid GitHub repo format (expected owner/repo): %q", repo)
	}
	return parts[0], parts[1], nil
}

func getLocalListenPort(cfg ProxyConfig) string {
	listen := strings.TrimSpace(cfg.Listen)
	if listen == "" {
		return "8080"
	}
	if _, port, err := net.SplitHostPort(listen); err == nil && port != "" {
		return port
	}
	return strings.TrimPrefix(listen, ":")
}

func getLocalTailscaleIP() string {
	if _, err := exec.LookPath("tailscale"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return ""
	}
	for _, ln := range strings.Split(string(out), "\n") {
		if ip := strings.TrimSpace(ln); ip != "" {
			return ip
		}
	}
	return ""
}

func getLocalGPUInfo(s *ProxyServer) string {
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		out, cmdErr := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output()
		if cmdErr == nil {
			line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
			if line != "" {
				return line + " MB"
			}
		}
	}
	if s.wd != nil && s.wd.IsSleeping() {
		return "sleeping"
	}
	if s.gpuBusy.Load() {
		return "busy"
	}
	return "idle"
}

func (s *ProxyServer) handleTurtleNetPing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgStore.Get()
	hostname, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"hostname":       hostname,
		"uptime_seconds": int64(time.Since(proxyStartTime).Seconds()),
		"active_model":   cfg.ActiveProfile,
		"gpu":            getLocalGPUInfo(s),
		"gpu_busy":       s.gpuBusy.Load(),
		"gpu_sleeping":   s.wd.IsSleeping(),
		"live_phase":     s.currentPhase.Load(),
		"version":        "v3.1",
	})
}

func fetchGitHubBeaconFile(ctx context.Context, owner, repo, token string) ([]TurtleNetBeaconEntry, string, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/turtlenet-peers.json", owner, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "paged-proxy-turtlenet")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return []TurtleNetBeaconEntry{}, "", nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("GitHub HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var fileResp struct {
		SHA     string `json:"sha"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &fileResp); err != nil {
		return nil, "", err
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(fileResp.Content, "\n", ""))
	if err != nil {
		return nil, "", err
	}
	var entries []TurtleNetBeaconEntry
	if len(bytes.TrimSpace(decoded)) > 0 {
		if err := json.Unmarshal(decoded, &entries); err != nil {
			return nil, "", err
		}
	}
	return entries, fileResp.SHA, nil
}

func (s *ProxyServer) handleTurtleNetAnnounce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgStore.Get()
	owner, repo, err := parseTurtleNetRepo(cfg.TurtleNetGitHubRepo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	token := s.getTurtleNetGitHubToken(cfg)
	if token == "" {
		http.Error(w, "GitHub token missing: unlock Vault and save TURTLENET_GH_TOKEN, or set env TURTLENET_GH_TOKEN / GH_TOKEN", http.StatusBadRequest)
		return
	}

	entries, sha, err := fetchGitHubBeaconFile(r.Context(), owner, repo, token)
	if err != nil {
		http.Error(w, "failed reading turtlenet-peers.json: "+err.Error(), http.StatusBadGateway)
		return
	}

	hostname, _ := os.Hostname()
	tsIP := getLocalTailscaleIP()
	port := getLocalListenPort(cfg)
	nodeURL := fmt.Sprintf("http://%s:%s", hostname, port)
	if tsIP != "" {
		nodeURL = fmt.Sprintf("http://%s:%s", tsIP, port)
	}
	entry := TurtleNetBeaconEntry{
		Hostname:    hostname,
		URL:         nodeURL,
		TailscaleIP: tsIP,
		Port:        port,
		GPU:         getLocalGPUInfo(s),
		ActiveModel: cfg.ActiveProfile,
		UptimeSec:   int64(time.Since(proxyStartTime).Seconds()),
		Version:     "v3.1",
		UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
	}

	updated := false
	for i := range entries {
		if strings.EqualFold(entries[i].Hostname, hostname) || strings.EqualFold(strings.TrimRight(entries[i].URL, "/"), nodeURL) {
			entries[i] = entry
			updated = true
			break
		}
	}
	if !updated {
		entries = append(entries, entry)
	}

	rawJSON, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	payload := map[string]interface{}{
		"message": fmt.Sprintf("turtlenet: announce %s", hostname),
		"content": base64.StdEncoding.EncodeToString(append(rawJSON, '\n')),
	}
	if sha != "" {
		payload["sha"] = sha
	}
	putBody, _ := json.Marshal(payload)
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/turtlenet-peers.json", owner, repo)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPut, apiURL, bytes.NewReader(putBody))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "paged-proxy-turtlenet")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "GitHub PUT failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		http.Error(w, fmt.Sprintf("GitHub PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody))), http.StatusBadGateway)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":          true,
		"repo":        owner + "/" + repo,
		"entry":       entry,
		"peers_count": len(entries),
	})
}

func discoverTailscalePeers(port string) []TurtleNetPeerStatus {
	if _, err := exec.LookPath("tailscale"); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return nil
	}
	var st struct {
		Peer map[string]struct {
			HostName     string   `json:"HostName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
			Online       bool     `json:"Online"`
		} `json:"Peer"`
	}
	if json.Unmarshal(out, &st) != nil {
		return nil
	}
	var peers []TurtleNetPeerStatus
	for _, p := range st.Peer {
		if !p.Online || len(p.TailscaleIPs) == 0 {
			continue
		}
		ipv4 := ""
		for _, ip := range p.TailscaleIPs {
			if !strings.Contains(ip, ":") {
				ipv4 = ip
				break
			}
		}
		if ipv4 == "" {
			continue
		}
		peers = append(peers, TurtleNetPeerStatus{
			URL:      fmt.Sprintf("http://%s:%s", ipv4, port),
			Source:   "tailscale",
			Hostname: p.HostName,
		})
	}
	return peers
}

func (s *ProxyServer) handleTurtleNetPeers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgStore.Get()
	port := getLocalListenPort(cfg)
	seen := make(map[string]TurtleNetPeerStatus)
	addPeer := func(p TurtleNetPeerStatus) {
		u := strings.TrimRight(strings.TrimSpace(p.URL), "/")
		if u == "" {
			return
		}
		p.URL = u
		if prev, exists := seen[u]; exists {
			if prev.Hostname == "" {
				prev.Hostname = p.Hostname
			}
			if prev.UpdatedAt == "" {
				prev.UpdatedAt = p.UpdatedAt
			}
			seen[u] = prev
			return
		}
		seen[u] = p
	}

	// 1. GitHub beacon registry
	if owner, repo, err := parseTurtleNetRepo(cfg.TurtleNetGitHubRepo); err == nil {
		tok := s.getTurtleNetGitHubToken(cfg)
		if entries, _, fErr := fetchGitHubBeaconFile(r.Context(), owner, repo, tok); fErr == nil {
			for _, e := range entries {
				addPeer(TurtleNetPeerStatus{
					URL:         e.URL,
					Source:      "github",
					Hostname:    e.Hostname,
					ActiveModel: e.ActiveModel,
					GPU:         e.GPU,
					UpdatedAt:   e.UpdatedAt,
				})
			}
		}
	}

	// 2. Local tailscale status --json
	for _, p := range discoverTailscalePeers(port) {
		addPeer(p)
	}

	// 3. Manual configured peers
	for _, raw := range cfg.TurtleNetPeers {
		addPeer(TurtleNetPeerStatus{
			URL:    raw,
			Source: "manual",
		})
	}

	candidates := make([]TurtleNetPeerStatus, 0, len(seen))
	for _, p := range seen {
		candidates = append(candidates, p)
	}

	results := make([]TurtleNetPeerStatus, len(candidates))
	var wg sync.WaitGroup
	var mu sync.Mutex
	onlineCount := 0
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	swarmTok := strings.TrimSpace(cfg.TurtleNetToken)

	for i, peer := range candidates {
		wg.Add(1)
		go func(idx int, p TurtleNetPeerStatus) {
			defer wg.Done()
			start := time.Now()
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, p.URL+"/v1/turtlenet/ping", nil)
			if err != nil {
				p.Error = err.Error()
				results[idx] = p
				return
			}
			if swarmTok != "" {
				req.Header.Set("Authorization", "Bearer "+swarmTok)
			}
			resp, err := client.Do(req)
			p.LatencyMS = time.Since(start).Milliseconds()
			if err != nil {
				p.Error = err.Error()
				results[idx] = p
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				p.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
				results[idx] = p
				return
			}
			var ping struct {
				Hostname      string `json:"hostname"`
				UptimeSeconds int64  `json:"uptime_seconds"`
				ActiveModel   string `json:"active_model"`
				GPU           string `json:"gpu"`
				Version       string `json:"version"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 32*1024)).Decode(&ping); err != nil {
				p.Error = "invalid ping json"
				results[idx] = p
				return
			}
			p.Online = true
			if ping.Hostname != "" {
				p.Hostname = ping.Hostname
			}
			p.UptimeSeconds = ping.UptimeSeconds
			p.ActiveModel = ping.ActiveModel
			p.GPU = ping.GPU
			p.Version = ping.Version
			results[idx] = p
			mu.Lock()
			onlineCount++
			mu.Unlock()
		}(i, peer)
	}
	wg.Wait()

	hostname, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"peers":             results,
		"online_count":      onlineCount,
		"total_count":       len(results),
		"self_hostname":     hostname,
		"github_repo":       cfg.TurtleNetGitHubRepo,
		"github_configured": cfg.TurtleNetGitHubRepo != "" && s.getTurtleNetGitHubToken(cfg) != "",
		"token_configured":  swarmTok != "",
	})
}

func (s *ProxyServer) handleTurtleNetConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		GitHubRepo  *string   `json:"turtlenet_github_repo"`
		GitHubToken *string   `json:"turtlenet_github_token"`
		Peers       *[]string `json:"turtlenet_peers"`
		SwarmToken  *string   `json:"turtlenet_token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	cfg := s.cfgStore.Get()
	msg := "TurtleNet config saved."
	if req.GitHubRepo != nil {
		cfg.TurtleNetGitHubRepo = strings.TrimSpace(*req.GitHubRepo)
	}
	if req.GitHubToken != nil {
		tok := strings.TrimSpace(*req.GitHubToken)
		if tok != "[CONFIGURED]" {
			if tok != "" && s.vault != nil && s.vault.IsUnlocked() {
				if err := s.vault.SetSecret("TURTLENET_GH_TOKEN", tok); err != nil {
					http.Error(w, "vault save failed: "+err.Error(), http.StatusInternalServerError)
					return
				}
				cfg.TurtleNetGitHubToken = ""
				msg = "Saved GitHub token into encrypted Secret Vault (TURTLENET_GH_TOKEN)."
			} else {
				cfg.TurtleNetGitHubToken = tok
				if tok != "" {
					msg = "TurtleNet config saved (tip: unlock Vault to store GitHub PAT encrypted)."
				}
			}
		}
	}
	if req.Peers != nil {
		cleaned := make([]string, 0, len(*req.Peers))
		for _, p := range *req.Peers {
			if trimmed := strings.TrimRight(strings.TrimSpace(p), "/"); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		cfg.TurtleNetPeers = cleaned
	}
	if req.SwarmToken != nil {
		stok := strings.TrimSpace(*req.SwarmToken)
		if stok != "[CONFIGURED]" {
			cfg.TurtleNetToken = stok
		}
	}
	if err := s.cfgStore.Save(cfg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":                 true,
		"message":            msg,
		"github_repo":        cfg.TurtleNetGitHubRepo,
		"github_token_ready": s.getTurtleNetGitHubToken(cfg) != "",
		"token_configured":   cfg.TurtleNetToken != "",
		"peers_count":        len(cfg.TurtleNetPeers),
	})
}
