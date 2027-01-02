package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type AlertEvent struct {
	Time      time.Time `json:"time"`
	Event     string    `json:"event"`
	Title     string    `json:"title"`
	Message   string    `json:"message"`
	Delivered bool      `json:"delivered"`
	Error     string    `json:"error,omitempty"`
}

type AlertDispatcher struct {
	cfgStore *ConfigStore
	mu       sync.Mutex
	history  []AlertEvent
}

func NewAlertDispatcher(cs *ConfigStore) *AlertDispatcher {
	return &AlertDispatcher{cfgStore: cs}
}

func (ad *AlertDispatcher) record(ev AlertEvent) {
	ad.mu.Lock()
	defer ad.mu.Unlock()
	ad.history = append(ad.history, ev)
	if len(ad.history) > 30 {
		ad.history = ad.history[len(ad.history)-30:]
	}
}

func (ad *AlertDispatcher) History() []AlertEvent {
	ad.mu.Lock()
	defer ad.mu.Unlock()
	out := make([]AlertEvent, len(ad.history))
	copy(out, ad.history)
	return out
}

func (ad *AlertDispatcher) shouldTrigger(cfg AlertsConfig, eventType string) bool {
	if !cfg.Enabled {
		return false
	}
	switch eventType {
	case "on_task_complete":
		return cfg.OnTaskComplete
	case "on_blocked_or_loop":
		return cfg.OnBlockedOrLoop
	case "on_watchdog_restart":
		return cfg.OnWatchdogRestart
	case "on_2fa_or_vault_access":
		return cfg.On2FAOrVaultAccess
	case "test":
		return true
	default:
		return true
	}
}

func (ad *AlertDispatcher) Dispatch(eventType, title, message string) error {
	cfg := ad.cfgStore.Get().Alerts
	if !ad.shouldTrigger(cfg, eventType) {
		return nil
	}
	return ad.sendNow(cfg, eventType, title, message)
}

func (ad *AlertDispatcher) SendTestAlert() error {
	cfg := ad.cfgStore.Get().Alerts
	return ad.sendNow(cfg, "test", "PagedProxy Test Alert", "TurtleProxy mobile push alert check succeeded.")
}

func (ad *AlertDispatcher) sendNow(cfg AlertsConfig, eventType, title, message string) error {
	target := strings.TrimSpace(cfg.WebhookURL)
	if target == "" {
		return fmt.Errorf("alerts.webhook_url is empty")
	}

	var req *http.Request
	var err error
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	switch provider {
	case "discord":
		body, _ := json.Marshal(map[string]string{
			"content": fmt.Sprintf("**%s**\n%s", title, message),
		})
		req, err = http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	case "telegram":
		body, _ := json.Marshal(map[string]string{
			"chat_id": cfg.Topic,
			"text":    fmt.Sprintf("%s\n%s", title, message),
		})
		req, err = http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	default: // "ntfy" or generic webhook
		ntfyURL := strings.TrimRight(target, "/")
		if cfg.Topic != "" && (ntfyURL == "https://ntfy.sh" || ntfyURL == "http://ntfy.sh") {
			ntfyURL = ntfyURL + "/" + strings.TrimLeft(cfg.Topic, "/")
		}
		req, err = http.NewRequest(http.MethodPost, ntfyURL, strings.NewReader(message))
		if err == nil {
			req.Header.Set("Content-Type", "text/plain; charset=utf-8")
			req.Header.Set("Title", title)
			if cfg.Topic != "" {
				req.Header.Set("X-Topic", cfg.Topic)
			}
		}
	}
	if err != nil {
		ad.record(AlertEvent{Time: time.Now(), Event: eventType, Title: title, Message: message, Delivered: false, Error: err.Error()})
		return err
	}

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		ad.record(AlertEvent{Time: time.Now(), Event: eventType, Title: title, Message: message, Delivered: false, Error: err.Error()})
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		e := fmt.Errorf("alert webhook HTTP %d", resp.StatusCode)
		ad.record(AlertEvent{Time: time.Now(), Event: eventType, Title: title, Message: message, Delivered: false, Error: e.Error()})
		return e
	}
	ad.record(AlertEvent{Time: time.Now(), Event: eventType, Title: title, Message: message, Delivered: true})
	return nil
}

func (ad *AlertDispatcher) HandleTestAlert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if err := ad.SendTestAlert(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"sent": false, "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"sent": true})
}