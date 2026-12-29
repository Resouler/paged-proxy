//go:generate go run gen_icon.go
package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type BackendDiscovery struct {
	URL         string
	Kind        string
	NativeSlots bool
	NCtx        int
}

func AutoDiscoverBackend(ctx context.Context, candidates []string) (BackendDiscovery, bool) {
	if len(candidates) == 0 {
		candidates = []string{
			"http://127.0.0.1:8081", // llama-server
			"http://127.0.0.1:1234", // LM Studio
			"http://127.0.0.1:11434", // Ollama
		}
	}
	client := &http.Client{Timeout: 1200 * time.Millisecond}
	for _, base := range candidates {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if base == "" || base == "auto" {
			continue
		}
		reachable := false
		for _, ep := range []string{"/health", "/v1/models", "/api/tags"} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+ep, nil)
			if err != nil {
				continue
			}
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode < 500 {
					reachable = true
					break
				}
			}
		}
		if !reachable {
			continue
		}

		kind := "openai-compatible"
		switch {
		case strings.Contains(base, ":8081"):
			kind = "llama-server"
		case strings.Contains(base, ":1234"):
			kind = "lm-studio"
		case strings.Contains(base, ":11434"):
			kind = "ollama"
		}

		nativeSlots := false
		if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/slots", nil); err == nil {
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
				nativeSlots = resp.StatusCode < 400
			}
		}
		nCtx := DetectBackendNCtx(ctx, base)
		return BackendDiscovery{
			URL:         base,
			Kind:        kind,
			NativeSlots: nativeSlots,
			NCtx:        nCtx,
		}, true
	}
	return BackendDiscovery{}, false
}

func main() {
	listenFlag := flag.String("listen", "", "Override listen address from paged_proxy.json")
	backendFlag := flag.String("backend", "", "Override backend URL from paged_proxy.json")
	configFlag := flag.String("config", "", "Optional explicit path to paged_proxy.json")
	selfTestFlag := flag.Bool("self-test", false, "Run verbose self-test scorecard and exit")
	flag.Parse()

	if *selfTestFlag {
		if err := runBuiltInSelfTest(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	logRing := NewLogRing(200)
	log.SetOutput(io.MultiWriter(os.Stderr, logRing))

	cfgStore := NewConfigStore(*configFlag)
	if *backendFlag != "" {
		cfgStore.SetBackendOverride(*backendFlag)
	}
	bootCfg := cfgStore.Get()

	probeCtx, probeCancel := context.WithTimeout(context.Background(), 4*time.Second)
	if strings.EqualFold(bootCfg.Backend, "auto") || bootCfg.Backend == "" {
		if found, ok := AutoDiscoverBackend(probeCtx, nil); ok {
			log.Printf("[paged-proxy] Auto-discovered %s at %s (native_slots=%v, n_ctx=%d)", found.Kind, found.URL, found.NativeSlots, found.NCtx)
			cfgStore.SetBackendOverride(found.URL)
			if bootCfg.AttentionWindowTokens == 0 {
				bootCfg.AttentionWindowTokens = found.NCtx
				bootCfg.MaxVirtualTokens = ProportionalVirtualPool(found.NCtx, bootCfg.VirtualPoolMultiplier)
				_ = cfgStore.Save(bootCfg)
			}
		} else {
			log.Printf("[paged-proxy] Auto-discovery found no live local backend; defaulting to http://127.0.0.1:8081")
			cfgStore.SetBackendOverride("http://127.0.0.1:8081")
		}
	} else if bootCfg.AttentionWindowTokens == 0 {
		nCtx := DetectBackendNCtx(probeCtx, bootCfg.Backend)
		bootCfg.AttentionWindowTokens = nCtx
		bootCfg.MaxVirtualTokens = ProportionalVirtualPool(nCtx, bootCfg.VirtualPoolMultiplier)
		_ = cfgStore.Save(bootCfg)
	}
	probeCancel()

	bootCfg = cfgStore.Get()
	listenAddr := bootCfg.Listen
	if *listenFlag != "" {
		listenAddr = *listenFlag
	}

	statsStore := NewStatsStore(bootCfg.V3Part2.StatsFile)
	pm := NewPageManager(bootCfg.V3Part2.PagesDir)
	wd := NewWatchdog(cfgStore, logRing)
	alerts := NewAlertDispatcher(cfgStore)
	authMgr := NewRemoteAuthManager(cfgStore, alerts)
	vaultMgr := NewVaultManager(cfgStore, authMgr, alerts)

	srv := NewProxyServer(cfgStore, pm, statsStore, wd)
	srv.SetSecurityManagers(alerts, authMgr, vaultMgr)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.StartIdlePrebaker(ctx)
	go wd.StartLoop(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/coder/last-run", srv.handleCoderLastRun)
	mux.HandleFunc("/v1/coder/clear", srv.handleCoderClear)
	mux.Handle("/", srv.Routes())

	httpServer := &http.Server{
		Addr:              listenAddr,
		Handler:           authMgr.Middleware(mux),
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("[paged-proxy] v3.1 Universal Lego Block listening on http://127.0.0.1%s -> backend %s (window=%d, virtual=%d)",
			listenAddr, bootCfg.Backend, bootCfg.EffectiveAttentionWindowTokens(), bootCfg.EffectiveMaxVirtualTokens())
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		log.Fatalf("[paged-proxy] server error: %v", err)
	case sig := <-sigCh:
		log.Printf("[paged-proxy] received %v; shutting down gracefully...", sig)
		cancel()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		if err := httpServer.Shutdown(shutCtx); err != nil {
			log.Printf("[paged-proxy] graceful shutdown error: %v", err)
		}
		wd.StopManagedProcess()
	}
}