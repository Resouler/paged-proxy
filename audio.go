package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	audioThinkTagRe   = regexp.MustCompile(`(?is)<think>.*?</think>`)
	audioUnclosedThRe = regexp.MustCompile(`(?is)<think>.*$`)
	audioCodeBlockRe  = regexp.MustCompile("(?s)```.*?```")
	audioMoodTagRe    = regexp.MustCompile(`(?i)\[(happy|thinking|alert)\]`)
	audioInlineCodeRe = regexp.MustCompile("`([^`]*)`")
	audioHeadingRe    = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
)

func cleanSpeechText(raw string) string {
	s := audioThinkTagRe.ReplaceAllString(raw, " ")
	s = audioUnclosedThRe.ReplaceAllString(s, " ")
	s = audioCodeBlockRe.ReplaceAllString(s, " ")
	s = audioMoodTagRe.ReplaceAllString(s, " ")
	s = audioInlineCodeRe.ReplaceAllString(s, "$1")
	s = audioHeadingRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "*", "")
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	return s
}

func audioFileExists(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func (s *ProxyServer) resolveAudioAPIKey(secretName string) string {
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		return ""
	}
	if s.vault != nil {
		type getterBool interface {
			GetSecret(name string) (string, bool)
		}
		type getterErr interface {
			GetSecret(name string) (string, error)
		}
		type getterShort interface {
			Get(name string) (string, bool)
		}
		var v interface{} = s.vault
		if g, ok := v.(getterBool); ok {
			if val, found := g.GetSecret(secretName); found && strings.TrimSpace(val) != "" {
				return strings.TrimSpace(val)
			}
		}
		if g, ok := v.(getterErr); ok {
			if val, err := g.GetSecret(secretName); err == nil && strings.TrimSpace(val) != "" {
				return strings.TrimSpace(val)
			}
		}
		if g, ok := v.(getterShort); ok {
			if val, found := g.Get(secretName); found && strings.TrimSpace(val) != "" {
				return strings.TrimSpace(val)
			}
		}
	}
	if env := strings.TrimSpace(os.Getenv(secretName)); env != "" {
		return env
	}
	return ""
}

func (s *ProxyServer) handleAudioStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgStore.Get()
	piperBinOK := audioFileExists(cfg.AudioPiperBin)
	piperModelOK := audioFileExists(cfg.AudioPiperModel)
	whisperBinOK := audioFileExists(cfg.AudioWhisperBin)
	whisperModelOK := audioFileExists(cfg.AudioWhisperModel)
	apiConfigured := cfg.AudioAPIBaseURL != "" && s.resolveAudioAPIKey(cfg.AudioAPIKeySecret) != ""

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"audio_mode":           cfg.AudioMode,
		"vram_usage":           "0.00 GB VRAM",
		"device":               "CPU",
		"piper_bin":            cfg.AudioPiperBin,
		"piper_bin_exists":     piperBinOK,
		"piper_model":          cfg.AudioPiperModel,
		"piper_model_exists":   piperModelOK,
		"tts_ready":            piperBinOK && piperModelOK,
		"whisper_bin":          cfg.AudioWhisperBin,
		"whisper_bin_exists":   whisperBinOK,
		"whisper_model":        cfg.AudioWhisperModel,
		"whisper_model_exists": whisperModelOK,
		"stt_ready":            whisperBinOK && whisperModelOK,
		"api_base_url":         cfg.AudioAPIBaseURL,
		"api_key_secret":       cfg.AudioAPIKeySecret,
		"api_key_configured":   apiConfigured,
		"api_voice":            cfg.AudioAPIVoice,
	})
}

func (s *ProxyServer) handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgStore.Get()
	var req struct {
		Input string `json:"input"`
		Text  string `json:"text"`
		Voice string `json:"voice"`
		Model string `json:"model"`
		Mode  string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	rawText := req.Input
	if strings.TrimSpace(rawText) == "" {
		rawText = req.Text
	}
	cleanText := cleanSpeechText(rawText)
	if cleanText == "" {
		http.Error(w, "no speakable text after stripping tags/code", http.StatusBadRequest)
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "offline" && mode != "api" {
		mode = cfg.AudioMode
	}

	if mode == "api" {
		if cfg.AudioAPIBaseURL == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
				"error": "audio_api_base_url is not configured",
				"hint":  "Set audio_api_base_url and audio_api_key_secret in config (or switch audio_mode to offline).",
			})
			return
		}
		voice := strings.TrimSpace(req.Voice)
		if voice == "" {
			voice = cfg.AudioAPIVoice
		}
		if voice == "" {
			voice = "alloy"
		}
		model := strings.TrimSpace(req.Model)
		if model == "" {
			model = "tts-1"
		}
		payload, _ := json.Marshal(map[string]interface{}{
			"model":           model,
			"input":           cleanText,
			"voice":           voice,
			"response_format": "wav",
		})
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.AudioAPIBaseURL+"/v1/audio/speech", bytes.NewReader(payload))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if apiKey := s.resolveAudioAPIKey(cfg.AudioAPIKeySecret); apiKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		}
		client := &http.Client{Timeout: 60 * time.Second}
		resp, err := client.Do(httpReq)
		if err != nil {
			http.Error(w, "audio API error: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = "audio/wav"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Audio-Mode", "api")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 25*1024*1024))
		return
	}

	if !audioFileExists(cfg.AudioPiperBin) || !audioFileExists(cfg.AudioPiperModel) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"error":                "Offline Piper TTS binaries or model not found",
			"piper_bin":            cfg.AudioPiperBin,
			"piper_bin_exists":     audioFileExists(cfg.AudioPiperBin),
			"piper_model":          cfg.AudioPiperModel,
			"piper_model_exists":   audioFileExists(cfg.AudioPiperModel),
			"hint":                 "Place piper.exe and en_US-lessac-medium.onnx (+ .json) in audio_bin/piper/, or switch audio_mode to api.",
		})
		return
	}

	absBin, err := filepath.Abs(cfg.AudioPiperBin)
	if err != nil {
		absBin = cfg.AudioPiperBin
	}
	absModel, err := filepath.Abs(cfg.AudioPiperModel)
	if err != nil {
		absModel = cfg.AudioPiperModel
	}
	tmpFile, err := os.CreateTemp("", "page_tts_*.wav")
	if err != nil {
		http.Error(w, "temp file error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmpWav := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpWav)

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, absBin, "--model", absModel, "--output_file", tmpWav)
	cmd.Dir = filepath.Dir(absBin)
	cmd.Stdin = strings.NewReader(cleanText)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		http.Error(w, fmt.Sprintf("piper error: %v (%s)", err, strings.TrimSpace(stderr.String())), http.StatusInternalServerError)
		return
	}
	wavBytes, err := os.ReadFile(tmpWav)
	if err != nil || len(wavBytes) == 0 {
		http.Error(w, "piper produced empty audio output", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("X-Audio-Mode", "offline")
	w.Header().Set("X-Audio-VRAM", "0.00GB")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(wavBytes)
}

func (s *ProxyServer) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgStore.Get()

	var audioBytes []byte
	filename := "recording.wav"
	modeOverride := ""
	modelOverride := ""

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(25 << 20); err != nil {
			http.Error(w, "invalid multipart form: "+err.Error(), http.StatusBadRequest)
			return
		}
		modeOverride = strings.TrimSpace(r.FormValue("mode"))
		modelOverride = strings.TrimSpace(r.FormValue("model"))
		file, hdr, err := r.FormFile("file")
		if err != nil {
			file, hdr, err = r.FormFile("audio")
		}
		if err != nil {
			http.Error(w, "multipart audio file field ('file' or 'audio') required", http.StatusBadRequest)
			return
		}
		defer file.Close()
		if hdr != nil && strings.TrimSpace(hdr.Filename) != "" {
			filename = filepath.Base(hdr.Filename)
		}
		audioBytes, err = io.ReadAll(io.LimitReader(file, 25<<20))
		if err != nil {
			http.Error(w, "failed reading audio upload: "+err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		var req struct {
			AudioBase64 string `json:"audio_base64"`
			Audio       string `json:"audio"`
			Data        string `json:"data"`
			Filename    string `json:"filename"`
			Mode        string `json:"mode"`
			Model       string `json:"model"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 35<<20)).Decode(&req); err != nil {
			http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
			return
		}
		b64 := req.AudioBase64
		if strings.TrimSpace(b64) == "" {
			b64 = req.Audio
		}
		if strings.TrimSpace(b64) == "" {
			b64 = req.Data
		}
		if idx := strings.Index(b64, ","); idx >= 0 && strings.HasPrefix(strings.ToLower(b64[:idx]), "data:") {
			b64 = b64[idx+1:]
		}
		b64 = strings.TrimSpace(b64)
		if b64 == "" {
			http.Error(w, "audio payload required", http.StatusBadRequest)
			return
		}
		var err error
		audioBytes, err = base64.StdEncoding.DecodeString(b64)
		if err != nil {
			http.Error(w, "invalid base64 audio: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Filename) != "" {
			filename = filepath.Base(req.Filename)
		}
		modeOverride = strings.TrimSpace(req.Mode)
		modelOverride = strings.TrimSpace(req.Model)
	}

	if len(audioBytes) == 0 {
		http.Error(w, "empty audio payload", http.StatusBadRequest)
		return
	}

	mode := strings.ToLower(modeOverride)
	if mode != "offline" && mode != "api" {
		mode = cfg.AudioMode
	}

	if mode == "api" {
		if cfg.AudioAPIBaseURL == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
				"error": "audio_api_base_url is not configured",
				"hint":  "Set audio_api_base_url and audio_api_key_secret in config (or switch audio_mode to offline).",
			})
			return
		}
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = fw.Write(audioBytes)
		model := modelOverride
		if model == "" {
			model = "whisper-1"
		}
		_ = mw.WriteField("model", model)
		_ = mw.Close()

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.AudioAPIBaseURL+"/v1/audio/transcriptions", &buf)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpReq.Header.Set("Content-Type", mw.FormDataContentType())
		if apiKey := s.resolveAudioAPIKey(cfg.AudioAPIKeySecret); apiKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		}
		client := &http.Client{Timeout: 60 * time.Second}
		resp, err := client.Do(httpReq)
		if err != nil {
			http.Error(w, "audio API error: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		if resp.StatusCode >= 400 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(raw)
			return
		}
		var parsed map[string]interface{}
		if json.Unmarshal(raw, &parsed) == nil {
			parsed["mode"] = "api"
			writeJSON(w, http.StatusOK, parsed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"text": strings.TrimSpace(string(raw)),
			"mode": "api",
		})
		return
	}

	if !audioFileExists(cfg.AudioWhisperBin) || !audioFileExists(cfg.AudioWhisperModel) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"error":                "Offline Whisper CLI or model not found",
			"whisper_bin":          cfg.AudioWhisperBin,
			"whisper_bin_exists":   audioFileExists(cfg.AudioWhisperBin),
			"whisper_model":        cfg.AudioWhisperModel,
			"whisper_model_exists": audioFileExists(cfg.AudioWhisperModel),
			"hint":                 "Place whisper-cli.exe and ggml-base.en.bin in audio_bin/whisper/, or switch audio_mode to api.",
		})
		return
	}

	absBin, err := filepath.Abs(cfg.AudioWhisperBin)
	if err != nil {
		absBin = cfg.AudioWhisperBin
	}
	absModel, err := filepath.Abs(cfg.AudioWhisperModel)
	if err != nil {
		absModel = cfg.AudioWhisperModel
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == "" || len(ext) > 8 {
		ext = ".wav"
	}
	tmpFile, err := os.CreateTemp("", "page_stt_*"+ext)
	if err != nil {
		http.Error(w, "temp file error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmpAudio := tmpFile.Name()
	if _, err := tmpFile.Write(audioBytes); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpAudio)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = tmpFile.Close()
	defer os.Remove(tmpAudio)

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, absBin, "-m", absModel, "-f", tmpAudio, "-nt")
	cmd.Dir = filepath.Dir(absBin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		http.Error(w, fmt.Sprintf("whisper error: %v (%s)", err, strings.TrimSpace(stderr.String())), http.StatusInternalServerError)
		return
	}
	transcript := strings.TrimSpace(stdout.String())
	transcript = strings.ReplaceAll(transcript, "[BLANK_AUDIO]", "")
	transcript = strings.Join(strings.Fields(transcript), " ")
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"text":       transcript,
		"mode":       "offline",
		"vram_usage": "0.00 GB VRAM",
	})
}
