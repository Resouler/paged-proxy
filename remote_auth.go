package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const totpSessionCookieName = "paged_proxy_2fa_session"
const totpSessionsFile = "2fa_sessions.json"

type persistedSessionsFile struct {
	SessionKey string               `json:"session_key"`
	Sessions   map[string]time.Time `json:"sessions"`
}

type rateLimitState struct {
	failures    int
	lockedUntil time.Time
	lastAttempt time.Time
}

type RemoteAuthManager struct {
	cfgStore   *ConfigStore
	alerts     *AlertDispatcher
	mu         sync.Mutex
	sessionKey []byte
	sessions   map[string]time.Time
	attempts   map[string]*rateLimitState
}

func NewRemoteAuthManager(cs *ConfigStore, alerts *AlertDispatcher) *RemoteAuthManager {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	am := &RemoteAuthManager{
		cfgStore:   cs,
		alerts:     alerts,
		sessionKey: key,
		sessions:   make(map[string]time.Time),
		attempts:   make(map[string]*rateLimitState),
	}
	am.loadSessionsLocked()
	return am
}

func (am *RemoteAuthManager) loadSessionsLocked() {
	raw, err := os.ReadFile(totpSessionsFile)
	if err != nil {
		return
	}
	var pf persistedSessionsFile
	if err := json.Unmarshal(raw, &pf); err != nil {
		return
	}
	keyBytes, err := hex.DecodeString(strings.TrimSpace(pf.SessionKey))
	if err != nil || len(keyBytes) != 32 {
		return
	}
	am.sessionKey = keyBytes
	now := time.Now()
	for tok, exp := range pf.Sessions {
		if now.Before(exp) {
			am.sessions[tok] = exp
		}
	}
}

func (am *RemoteAuthManager) saveSessionsLocked() {
	now := time.Now()
	active := make(map[string]time.Time, len(am.sessions))
	for tok, exp := range am.sessions {
		if now.Before(exp) {
			active[tok] = exp
		} else {
			delete(am.sessions, tok)
		}
	}
	payload, err := json.MarshalIndent(persistedSessionsFile{
		SessionKey: hex.EncodeToString(am.sessionKey),
		Sessions:   active,
	}, "", "  ")
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(".", "2fa_sessions-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_ = tmp.Chmod(0600)
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, totpSessionsFile); err != nil {
		_ = os.Remove(tmpName)
	}
}

func GenerateTOTPSecret() (string, error) {
	buf := make([]byte, 20) // 160-bit secret per RFC 6238
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf), nil
}

func BuildOTPAuthURI(issuer, account, secret string) string {
	if strings.TrimSpace(issuer) == "" {
		issuer = "PagedProxy"
	}
	if strings.TrimSpace(account) == "" {
		account = "TurtleProxy:HomeRig"
	}
	label := url.PathEscape(account)
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", "30")
	return fmt.Sprintf("otpauth://totp/%s?%s", label, q.Encode())
}

func ComputeTOTP(secret string, at time.Time) (string, error) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	clean = strings.TrimRight(clean, "=")
	if clean == "" {
		return "", fmt.Errorf("empty TOTP secret")
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(clean)
	if err != nil {
		return "", fmt.Errorf("invalid base32 secret: %w", err)
	}
	counter := uint64(at.Unix() / 30)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	binCode := (int(sum[offset])&0x7f)<<24 |
		(int(sum[offset+1])&0xff)<<16 |
		(int(sum[offset+2])&0xff)<<8 |
		(int(sum[offset+3]) & 0xff)
	return fmt.Sprintf("%06d", binCode%1000000), nil
}

func VerifyTOTP(secret, code string, now time.Time) bool {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return false
	}
	for _, delta := range []int64{-30, 0, 30} {
		expected, err := ComputeTOTP(secret, now.Add(time.Duration(delta)*time.Second))
		if err == nil && subtle.ConstantTimeCompare([]byte(code), []byte(expected)) == 1 {
			return true
		}
	}
	return false
}

func (am *RemoteAuthManager) VerifyCode(code string) bool {
	cfg := am.cfgStore.Get()
	if strings.TrimSpace(cfg.Security.TOTPSecret) == "" {
		return false
	}
	return VerifyTOTP(cfg.Security.TOTPSecret, code, time.Now())
}

func IsLocalhostRequest(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" || r.Header.Get("Tailscale-User-Login") != "" {
		return false
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func clientKeyForRateLimit(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

func (am *RemoteAuthManager) checkAndRecordAttempt(clientKey string, ok bool) (locked bool, retryAfterSec int) {
	am.mu.Lock()
	defer am.mu.Unlock()
	now := time.Now()
	if len(am.attempts) > 64 {
		for k, v := range am.attempts {
			if now.After(v.lockedUntil) && now.Sub(v.lastAttempt) > 10*time.Minute {
				delete(am.attempts, k)
			}
		}
	}
	st, exists := am.attempts[clientKey]
	if !exists {
		st = &rateLimitState{}
		am.attempts[clientKey] = st
	}
	if now.Before(st.lockedUntil) {
		return true, int(time.Until(st.lockedUntil).Seconds()) + 1
	}
	if now.Sub(st.lastAttempt) > 10*time.Minute {
		st.failures = 0
	}
	st.lastAttempt = now
	if ok {
		st.failures = 0
		st.lockedUntil = time.Time{}
		return false, 0
	}
	st.failures++
	if st.failures >= 5 {
		st.lockedUntil = now.Add(5 * time.Minute)
		return true, 300
	}
	return false, 0
}

func (am *RemoteAuthManager) isRateLimited(clientKey string) (bool, int) {
	am.mu.Lock()
	defer am.mu.Unlock()
	st, ok := am.attempts[clientKey]
	if !ok {
		return false, 0
	}
	if time.Now().Before(st.lockedUntil) {
		return true, int(time.Until(st.lockedUntil).Seconds()) + 1
	}
	return false, 0
}

func (am *RemoteAuthManager) createSessionToken() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	tokenID := hex.EncodeToString(raw[:])
	mac := hmac.New(sha256.New, am.sessionKey)
	mac.Write([]byte(tokenID))
	sig := hex.EncodeToString(mac.Sum(nil)[:16])
	full := tokenID + "." + sig

	am.mu.Lock()
	now := time.Now()
	if len(am.sessions) > 64 {
		for k, exp := range am.sessions {
			if now.After(exp) {
				delete(am.sessions, k)
			}
		}
	}
	am.sessions[full] = now.Add(24 * time.Hour)
	am.saveSessionsLocked()
	am.mu.Unlock()
	return full
}

func (am *RemoteAuthManager) hasValidSession(r *http.Request) bool {
	c, err := r.Cookie(totpSessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 2 {
		return false
	}
	mac := hmac.New(sha256.New, am.sessionKey)
	mac.Write([]byte(parts[0]))
	expectedSig := hex.EncodeToString(mac.Sum(nil)[:16])
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(expectedSig)) != 1 {
		return false
	}
	am.mu.Lock()
	defer am.mu.Unlock()
	exp, ok := am.sessions[c.Value]
	if !ok || time.Now().After(exp) {
		if ok {
			delete(am.sessions, c.Value)
			am.saveSessionsLocked()
		}
		return false
	}
	return true
}

func (am *RemoteAuthManager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := am.cfgStore.Get()
		if !cfg.Security.Remote2FAEnabled {
			next.ServeHTTP(w, r)
			return
		}
		if IsLocalhostRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/v1/2fa/verify" || r.URL.Path == "/health" || r.URL.Path == "/manifest.json" {
			next.ServeHTTP(w, r)
			return
		}
		if am.hasValidSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		accept := r.Header.Get("Accept")
		if r.URL.Path == "/" || strings.Contains(accept, "text/html") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(render2FALockScreenHTML(cfg.Security.TOTPIssuer)))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":        "2fa_required",
			"message":      "Non-localhost access requires TOTP 2FA verification via /v1/2fa/verify.",
			"verify_route": "/v1/2fa/verify",
		})
	})
}

func (am *RemoteAuthManager) HandleSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Force  bool   `json:"force"`
		Enable *bool  `json:"enable"`
		Issuer string `json:"issuer"`
		Label  string `json:"account"`
	}
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	cfg := am.cfgStore.Get()
	if strings.TrimSpace(req.Issuer) != "" {
		cfg.Security.TOTPIssuer = strings.TrimSpace(req.Issuer)
	}
	if strings.TrimSpace(req.Label) != "" {
		cfg.Security.TOTPAccount = strings.TrimSpace(req.Label)
	}
	if strings.TrimSpace(cfg.Security.TOTPSecret) == "" || req.Force {
		sec, err := GenerateTOTPSecret()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cfg.Security.TOTPSecret = sec
	}
	if req.Enable != nil {
		cfg.Security.Remote2FAEnabled = *req.Enable
	}
	if err := am.cfgStore.Save(cfg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	uri := BuildOTPAuthURI(cfg.Security.TOTPIssuer, cfg.Security.TOTPAccount, cfg.Security.TOTPSecret)
	qrSVG, err := GenerateQRCodeSVG(uri, 220)
	if err != nil {
		http.Error(w, "QR generation failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"secret":             cfg.Security.TOTPSecret,
		"otpauth_uri":        uri,
		"qr_svg":             qrSVG,
		"remote_2fa_enabled": cfg.Security.Remote2FAEnabled,
	})
}

func (am *RemoteAuthManager) HandleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	clientKey := clientKeyForRateLimit(r)
	if locked, retrySec := am.isRateLimited(clientKey); locked {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"verified":          false,
			"error":             "rate_limited",
			"retry_after_sec":   retrySec,
			"max_attempts":      5,
			"lockout_remaining": retrySec,
		})
		return
	}

	var req struct {
		Code          string `json:"code"`
		EnableRemote  bool   `json:"enable_remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cfg := am.cfgStore.Get()
	ok := VerifyTOTP(cfg.Security.TOTPSecret, req.Code, time.Now())
	locked, retrySec := am.checkAndRecordAttempt(clientKey, ok)
	if !ok {
		status := http.StatusUnauthorized
		if locked {
			status = http.StatusTooManyRequests
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"verified":        false,
			"error":           "invalid_totp_code",
			"rate_limited":    locked,
			"retry_after_sec": retrySec,
		})
		return
	}

	if req.EnableRemote && !cfg.Security.Remote2FAEnabled {
		cfg.Security.Remote2FAEnabled = true
		_ = am.cfgStore.Save(cfg)
	}

	tok := am.createSessionToken()
	http.SetCookie(w, &http.Cookie{
		Name:     totpSessionCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   86400,
	})
	if am.alerts != nil {
		go am.alerts.Dispatch("on_2fa_or_vault_access", "Remote 2FA Verified", fmt.Sprintf("2FA session granted for %s", clientKey))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"verified":           true,
		"remote_2fa_enabled": cfg.Security.Remote2FAEnabled,
		"session_ttl_hours":  24,
	})
}

func render2FALockScreenHTML(issuer string) string {
	safeIssuer := html.EscapeString(issuer)
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>` + safeIssuer + ` — Remote 2FA Gate</title>
<style>
  body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center; background:#0d1117; color:#e6edf3; font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; padding:20px; }
  .box { width:100%; max-width:380px; background:#161b22; border:1px solid #30363d; border-radius:10px; padding:22px; text-align:center; }
  h1 { font-size:16px; margin:0 0 8px 0; }
  p { font-size:12px; color:#8b949e; margin:0 0 16px 0; line-height:1.5; }
  input { width:100%; text-align:center; letter-spacing:8px; font-size:24px; padding:12px; border-radius:6px; border:1px solid #30363d; background:#090c10; color:#e6edf3; font-family:inherit; margin-bottom:12px; }
  button { width:100%; background:#1f6feb; color:#fff; border:1px solid #388bfd; border-radius:6px; padding:10px; font-family:inherit; font-size:13px; cursor:pointer; }
  #err { margin-top:10px; font-size:12px; color:#f85149; min-height:18px; }
</style>
</head>
<body>
<div class="box">
  <h1>🐢 ` + safeIssuer + ` Remote Lock</h1>
  <p>Enter the 6-digit code from your Authenticator app to unlock telemetry, GPU controls, and Ask Turtle.</p>
  <input id="code" type="text" inputmode="numeric" maxlength="6" placeholder="000000" autofocus />
  <button onclick="unlock()">Verify &amp; Unlock</button>
  <div id="err"></div>
</div>
<script>
async function unlock() {
  const code = document.getElementById('code').value.trim();
  const r = await fetch('/v1/2fa/verify', { method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({code}) });
  if (r.ok) { location.reload(); return; }
  const d = await r.json().catch(() => ({}));
  document.getElementById('err').textContent = d.rate_limited ? ('Locked out for ' + d.retry_after_sec + 's') : 'Invalid 6-digit code';
}
document.getElementById('code').addEventListener('keydown', (e) => { if (e.key === 'Enter') unlock(); });
</script>
</body>
</html>`
}

// --- Pure Go Stdlib QR Code Encoder (ISO/IEC 18004 Byte Mode, Versions 1..10, ECC-L) ---

type qrVersionSpec struct {
	dataCodewords int
	ecPerBlock    int
	g1Blocks      int
	g1Data        int
	g2Blocks      int
	g2Data        int
	align         []int
}

var qrVersionsL = []qrVersionSpec{
	{},                                                                                // 0 unused
	{dataCodewords: 19, ecPerBlock: 7, g1Blocks: 1, g1Data: 19},                       // V1
	{dataCodewords: 34, ecPerBlock: 10, g1Blocks: 1, g1Data: 34, align: []int{6, 18}}, // V2
	{dataCodewords: 55, ecPerBlock: 15, g1Blocks: 1, g1Data: 55, align: []int{6, 22}}, // V3
	{dataCodewords: 80, ecPerBlock: 20, g1Blocks: 1, g1Data: 80, align: []int{6, 26}}, // V4
	{dataCodewords: 108, ecPerBlock: 26, g1Blocks: 1, g1Data: 108, align: []int{6, 30}},
	{dataCodewords: 136, ecPerBlock: 18, g1Blocks: 2, g1Data: 68, align: []int{6, 34}},
	{dataCodewords: 156, ecPerBlock: 20, g1Blocks: 2, g1Data: 78, align: []int{6, 22, 38}},
	{dataCodewords: 194, ecPerBlock: 24, g1Blocks: 2, g1Data: 97, align: []int{6, 24, 42}},
	{dataCodewords: 232, ecPerBlock: 30, g1Blocks: 2, g1Data: 116, align: []int{6, 26, 46}},
	{dataCodewords: 274, ecPerBlock: 18, g1Blocks: 2, g1Data: 68, g2Blocks: 2, g2Data: 69, align: []int{6, 28, 50}},
}

var gfExp [512]byte
var gfLog [256]byte

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func rsGeneratorPoly(ecCount int) []byte {
	poly := []byte{1}
	for i := 0; i < ecCount; i++ {
		next := make([]byte, len(poly)+1)
		root := gfExp[i]
		for j := 0; j < len(poly); j++ {
			next[j] ^= poly[j]
			next[j+1] ^= gfMul(poly[j], root)
		}
		poly = next
	}
	return poly
}

func rsEncodeBlock(data []byte, ecCount int) []byte {
	gen := rsGeneratorPoly(ecCount)
	rem := make([]byte, len(data)+ecCount)
	copy(rem, data)
	for i := 0; i < len(data); i++ {
		coef := rem[i]
		if coef != 0 {
			for j := 0; j < len(gen); j++ {
				rem[i+j] ^= gfMul(gen[j], coef)
			}
		}
	}
	return rem[len(data):]
}

type bitBuffer struct {
	bits []bool
}

func (b *bitBuffer) push(val uint32, count int) {
	for i := count - 1; i >= 0; i-- {
		b.bits = append(b.bits, ((val>>i)&1) == 1)
	}
}

func GenerateQRCodeSVG(payload string, sizePx int) (string, error) {
	data := []byte(payload)
	version := 0
	for v := 1; v < len(qrVersionsL); v++ {
		headerBits := 4 + 8
		if v >= 10 {
			headerBits = 4 + 16
		}
		if headerBits+len(data)*8 <= qrVersionsL[v].dataCodewords*8 {
			version = v
			break
		}
	}
	if version == 0 {
		return "", fmt.Errorf("payload too large (%d bytes) for QR V1-10", len(data))
	}
	spec := qrVersionsL[version]

	var bb bitBuffer
	bb.push(0x4, 4) // Byte mode
	if version >= 10 {
		bb.push(uint32(len(data)), 16)
	} else {
		bb.push(uint32(len(data)), 8)
	}
	for _, ch := range data {
		bb.push(uint32(ch), 8)
	}
	totalBits := spec.dataCodewords * 8
	term := totalBits - len(bb.bits)
	if term > 4 {
		term = 4
	}
	if term > 0 {
		bb.push(0, term)
	}
	for len(bb.bits)%8 != 0 {
		bb.push(0, 1)
	}
	padBytes := []uint32{0xEC, 0x11}
	for pi := 0; len(bb.bits) < totalBits; pi++ {
		bb.push(padBytes[pi%2], 8)
	}

	rawCodewords := make([]byte, spec.dataCodewords)
	for i := 0; i < spec.dataCodewords; i++ {
		var v byte
		for b := 0; b < 8; b++ {
			if bb.bits[i*8+b] {
				v |= 1 << (7 - b)
			}
		}
		rawCodewords[i] = v
	}

	var dataBlocks, ecBlocks [][]byte
	offset := 0
	for i := 0; i < spec.g1Blocks; i++ {
		blk := rawCodewords[offset : offset+spec.g1Data]
		offset += spec.g1Data
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsEncodeBlock(blk, spec.ecPerBlock))
	}
	for i := 0; i < spec.g2Blocks; i++ {
		blk := rawCodewords[offset : offset+spec.g2Data]
		offset += spec.g2Data
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsEncodeBlock(blk, spec.ecPerBlock))
	}

	var finalBytes []byte
	maxD := spec.g1Data
	if spec.g2Data > maxD {
		maxD = spec.g2Data
	}
	for col := 0; col < maxD; col++ {
		for _, blk := range dataBlocks {
			if col < len(blk) {
				finalBytes = append(finalBytes, blk[col])
			}
		}
	}
	for col := 0; col < spec.ecPerBlock; col++ {
		for _, blk := range ecBlocks {
			finalBytes = append(finalBytes, blk[col])
		}
	}

	dim := 17 + 4*version
	mods := make([][]bool, dim)
	funcMask := make([][]bool, dim)
	for i := 0; i < dim; i++ {
		mods[i] = make([]bool, dim)
		funcMask[i] = make([]bool, dim)
	}
	setFunc := func(r, c int, dark bool) {
		if r >= 0 && r < dim && c >= 0 && c < dim {
			mods[r][c] = dark
			funcMask[r][c] = true
		}
	}
	drawFinder := func(top, left int) {
		for r := -1; r <= 7; r++ {
			for c := -1; c <= 7; c++ {
				if r == -1 || r == 7 || c == -1 || c == 7 {
					setFunc(top+r, left+c, false)
					continue
				}
				dark := r == 0 || r == 6 || c == 0 || c == 6 || (r >= 2 && r <= 4 && c >= 2 && c <= 4)
				setFunc(top+r, left+c, dark)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, dim-7)
	drawFinder(dim-7, 0)

	for _, ar := range spec.align {
		for _, ac := range spec.align {
			if funcMask[ar][ac] {
				continue
			}
			for r := -2; r <= 2; r++ {
				for c := -2; c <= 2; c++ {
					dark := r == -2 || r == 2 || c == -2 || c == 2 || (r == 0 && c == 0)
					setFunc(ar+r, ac+c, dark)
				}
			}
		}
	}
	for i := 8; i < dim-8; i++ {
		setFunc(6, i, i%2 == 0)
		setFunc(i, 6, i%2 == 0)
	}
	setFunc(4*version+9, 8, true)

	// Reserve format info zones.
	for i := 0; i < 9; i++ {
		if i != 6 {
			funcMask[8][i] = true
			funcMask[i][8] = true
		}
	}
	for i := 0; i < 8; i++ {
		funcMask[8][dim-1-i] = true
		funcMask[dim-1-i][8] = true
	}
	// Version info for V7+.
	if version >= 7 {
		vBits := versionBCH(version)
		for i := 0; i < 18; i++ {
			dark := ((vBits >> i) & 1) == 1
			r := i / 3
			c := dim - 11 + (i % 3)
			setFunc(r, c, dark)
			setFunc(c, r, dark)
		}
	}

	// Place data bits in zig-zag order.
	bitIdx := 0
	totalDataBits := len(finalBytes) * 8
	up := true
	for right := dim - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for step := 0; step < dim; step++ {
			r := dim - 1 - step
			if !up {
				r = step
			}
			for dx := 0; dx < 2; dx++ {
				c := right - dx
				if funcMask[r][c] {
					continue
				}
				var bit bool
				if bitIdx < totalDataBits {
					bit = ((finalBytes[bitIdx/8] >> (7 - (bitIdx % 8))) & 1) == 1
				}
				mods[r][c] = bit
				bitIdx++
			}
		}
		up = !up
	}

	// Pick mask 0..7 minimizing penalty.
	bestMask := 0
	bestPenalty := 1 << 30
	bestGrid := mods
	for mask := 0; mask < 8; mask++ {
		grid := make([][]bool, dim)
		for r := 0; r < dim; r++ {
			grid[r] = make([]bool, dim)
			for c := 0; c < dim; c++ {
				v := mods[r][c]
				if !funcMask[r][c] && qrMaskCondition(mask, r, c) {
					v = !v
				}
				grid[r][c] = v
			}
		}
		applyFormatInfo(grid, dim, mask)
		if p := qrPenalty(grid, dim); p < bestPenalty {
			bestPenalty = p
			bestMask = mask
			bestGrid = grid
		}
	}
	_ = bestMask

	quiet := 4
	vb := dim + 2*quiet
	var path strings.Builder
	for r := 0; r < dim; r++ {
		for c := 0; c < dim; c++ {
			if bestGrid[r][c] {
				path.WriteString(fmt.Sprintf("M%d,%dh1v1h-1z", c+quiet, r+quiet))
			}
		}
	}
	if sizePx <= 0 {
		sizePx = 220
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" shape-rendering="crispEdges"><rect width="100%%" height="100%%" fill="#ffffff"/><path d="%s" fill="#000000"/></svg>`,
		vb, vb, sizePx, sizePx, path.String()), nil
}

func qrMaskCondition(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	default:
		return ((r+c)%2+(r*c)%3)%2 == 0
	}
}

func formatBCH(eccAndMask int) int {
	d := eccAndMask << 10
	g := 0x537
	for bit := 14; bit >= 10; bit-- {
		if (d>>bit)&1 != 0 {
			d ^= g << (bit - 10)
		}
	}
	return ((eccAndMask << 10) | d) ^ 0x5412
}

func versionBCH(ver int) int {
	d := ver << 12
	g := 0x1f25
	for bit := 17; bit >= 12; bit-- {
		if (d>>bit)&1 != 0 {
			d ^= g << (bit - 12)
		}
	}
	return (ver << 12) | d
}

func applyFormatInfo(grid [][]bool, dim, mask int) {
	// ECC Level L = 01
	bits := formatBCH((1 << 3) | mask)
	for i := 0; i <= 5; i++ {
		grid[8][i] = ((bits >> i) & 1) == 1
	}
	grid[8][7] = ((bits >> 6) & 1) == 1
	grid[8][8] = ((bits >> 7) & 1) == 1
	grid[7][8] = ((bits >> 8) & 1) == 1
	for i := 9; i < 15; i++ {
		grid[14-i][8] = ((bits >> i) & 1) == 1
	}
	for i := 0; i < 8; i++ {
		grid[8][dim-1-i] = ((bits >> i) & 1) == 1
	}
	for i := 8; i < 15; i++ {
		grid[dim-15+i][8] = ((bits >> i) & 1) == 1
	}
}

func qrPenalty(grid [][]bool, dim int) int {
	pen := 0
	for r := 0; r < dim; r++ {
		run := 1
		for c := 1; c < dim; c++ {
			if grid[r][c] == grid[r][c-1] {
				run++
			} else {
				if run >= 5 {
					pen += 3 + (run - 5)
				}
				run = 1
			}
		}
		if run >= 5 {
			pen += 3 + (run - 5)
		}
	}
	for c := 0; c < dim; c++ {
		run := 1
		for r := 1; r < dim; r++ {
			if grid[r][c] == grid[r-1][c] {
				run++
			} else {
				if run >= 5 {
					pen += 3 + (run - 5)
				}
				run = 1
			}
		}
		if run >= 5 {
			pen += 3 + (run - 5)
		}
	}
	return pen
}