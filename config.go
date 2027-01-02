package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const HardcodedMinVaultTTLMinutes = 5
const (
	defaultCoderWorkerStyle   = "Use scan_file first to locate target lines, then read_lines for the exact ~80-150 lines around the target, then immediately apply replace_lines or patch_file.\nDo NOT waste turns re-reading the same lines or writing shell scripts to read files. Make concrete edits quickly."
	defaultCoderPlannerStyle = "Keep <think> under 150 words. Do NOT write HTML or code in the planner-output ONLY the JSON array of 6 to 10 focused subtasks (group 2-4 related files per subtask and keep instructions concise). Set mode=\"read\" with require_edit=false for audit/inspection tasks, and mode=\"edit\" with require_edit=true for code changes."
	defaultCoderRetryTemplate = "Previous attempt failed ({{error}}). Read ONLY the target line range ({{line_hint}}) with read_lines, then immediately apply the edit using replace_lines or patch_file."
)


type ModelProfile struct {
	ModelMatchRegex     string   `json:"model_match_regex"`
	ThinkingTags        []string `json:"thinking_tags"`
	ThinkingParamKey    string   `json:"thinking_param_key"`
	CharsPerToken       float64  `json:"chars_per_token"`
	SupportsNativeSlots bool     `json:"supports_native_slots"`
	FastPath            bool     `json:"fast_path"`
}

type RouteRule struct {
	Pattern         string `json:"pattern"`
	Backend         string `json:"backend"`
	Profile         string `json:"profile,omitempty"`
	APIKey          string `json:"api_key,omitempty"`
	FallbackBackend string `json:"fallback_backend,omitempty"`
}

type SecurityConfig struct {
	Remote2FAEnabled      bool   `json:"remote_2fa_enabled"`
	TOTPSecret            string `json:"totp_secret"`
	TOTPIssuer            string `json:"totp_issuer"`
	TOTPAccount           string `json:"totp_account"`
	VaultUnlockTTLMinutes int    `json:"vault_unlock_ttl_minutes"`
	VaultFile             string `json:"vault_file"`
}

type AlertsConfig struct {
	Enabled            bool   `json:"enabled"`
	Provider           string `json:"provider"`
	WebhookURL         string `json:"webhook_url"`
	Topic              string `json:"topic"`
	OnTaskComplete     bool   `json:"on_task_complete"`
	OnBlockedOrLoop    bool   `json:"on_blocked_or_loop"`
	OnWatchdogRestart  bool   `json:"on_watchdog_restart"`
	On2FAOrVaultAccess bool   `json:"on_2fa_or_vault_access"`
}

type AgentModeConfig struct {
	Enabled                 bool   `json:"enabled"`
	ExposePagedScanTool     bool   `json:"expose_paged_scan_tool"`
	SlidingWindowCharBudget int    `json:"sliding_window_char_budget"`
	ToolOutputMaxChars      int    `json:"tool_output_max_chars"`
	WorkspaceMapMaxChars    int    `json:"workspace_map_max_chars"`
	RoutineThinkBudget      int    `json:"routine_think_budget"`
	DebugThinkBudget        int    `json:"debug_think_budget"`
	NudgeOnLoop             bool   `json:"nudge_on_loop"`
	NudgeNgramSize          int    `json:"nudge_ngram_size"`
	NudgeRepeatThreshold    int    `json:"nudge_repeat_threshold"`
	VerifyCmd               string `json:"verify_cmd"`
	MaxSelfHealRetries      int    `json:"max_self_heal_retries"`
	CoderMaxSteps 			int    `json:"coder_max_steps"`
	CoderThinkCharLimit     int     `json:"coder_think_char_limit"`
	CoderStepsPerJob        int     `json:"coder_steps_per_job"`
	CoderMaxAttempts        int     `json:"coder_max_attempts"`
	CoderRepetitionPenalty  float64 `json:"coder_repetition_penalty"`
	CoderPresencePenalty    float64 `json:"coder_presence_penalty"`
	CoderLoopChars          int     `json:"coder_loop_chars"`
	CoderLoopRepeats        int     `json:"coder_loop_repeats"`
	CoderPlannerMaxTokens   int     `json:"coder_planner_max_tokens"`
	CoderEnablePlanner      bool    `json:"coder_enable_planner"`
	CoderEnableRunCmd       bool    `json:"coder_enable_run_cmd"`
	CoderWorkerStyle        string  `json:"coder_worker_style"`
	CoderPlannerStyle       string  `json:"coder_planner_style"`
	CoderRetryTemplate      string  `json:"coder_retry_template"`
}

type OracleConfig struct {
	Enabled          bool   `json:"enabled"`
	APIKeyEnv        string `json:"api_key_env"`
	Endpoint         string `json:"endpoint"`
	Model            string `json:"model"`
	DailyLimit       int    `json:"daily_limit"`
	MinLogicFailures int    `json:"min_logic_failures"`
	QuotaFile        string `json:"quota_file"`
	LessonsFile      string `json:"lessons_file"`
	MaxLessonsChars  int    `json:"max_lessons_chars"`
	DatasetFile      string `json:"dataset_file"`
}

type BM25RecallConfig struct {
	Enabled             bool    `json:"enabled"`
	MaxInjectedTokens   int     `json:"max_injected_tokens"`
	MinScore            float64 `json:"min_score"`
	AutoSwapOnHighMatch bool    `json:"auto_swap_on_high_match"`
}

type ThinkingPolicyConfig struct {
	Mode                        string  `json:"mode"`
	LowFillThreshold            float64 `json:"low_fill_threshold"`
	HighFillThinkingCap         int     `json:"high_fill_thinking_cap"`
	NormalThinkingBudget        int     `json:"normal_thinking_budget"`
	RotatePageOnComplexHighFill bool    `json:"rotate_page_on_complex_high_fill"`
}

type SchemaDietConfig struct {
	Enabled         bool     `json:"enabled"`
	MaxToolsPerTurn int      `json:"max_tools_per_turn"`
	AlwaysKeepTools []string `json:"always_keep_tools"`
}

type LoopBreakerConfig struct {
	Enabled               bool `json:"enabled"`
	MaxIdenticalToolCalls int  `json:"max_identical_tool_calls"`
	NgramRepeatThreshold  int  `json:"ngram_repeat_threshold"`
}

type V3Part2Config struct {
	PinnedPage0          bool                 `json:"pinned_page0"`
	HotRAMPages          int                  `json:"hot_ram_pages"`
	ColdDiskCompress     bool                 `json:"cold_disk_zstd"`
	PagesDir             string               `json:"pages_dir"`
	StatsFile            string               `json:"stats_file"`
	PassthroughMode      bool                 `json:"passthrough_mode"`
	ServerExe            string               `json:"server_exe"`
	ServerArgs           []string             `json:"server_args"`
	IdleVRAMSleepMinutes int                  `json:"idle_vram_sleep_minutes"`
	BM25CrossPageRecall  BM25RecallConfig     `json:"bm25_cross_page_recall"`
	ThinkingPolicy       ThinkingPolicyConfig `json:"thinking_policy"`
	SemanticSchemaDiet   SchemaDietConfig     `json:"semantic_schema_diet"`
	LoopBreaker          LoopBreakerConfig    `json:"loop_breaker"`
}

type ProxyConfig struct {
	Listen                string                  `json:"listen"`
	Backend               string                  `json:"backend"`
	Backends              []string                `json:"backends"`
	ActiveProfile         string                  `json:"active_profile"`
	VirtualPoolMultiplier int                     `json:"virtual_pool_multiplier"`
	ToolFormatBridge      string                  `json:"tool_format_bridge"`
	MaxCachedWorkspaces   int                     `json:"max_cached_workspaces"`
	WorkspacesDir         string                  `json:"workspaces_dir"`
	PageChars             int                     `json:"page_chars"`
	OverlapChars          int                     `json:"overlap_chars"`
	MaxHitPages           int                     `json:"max_hit_pages"`
	MaxPinnedChars        int                     `json:"max_pinned_chars"`
	MaxMergeChars         int                     `json:"max_merge_chars"`
	PageMaxTokens         int                     `json:"page_max_tokens"`
	MaxTokens             int                     `json:"max_tokens"`
	DisablePageThink      bool                    `json:"disable_page_thinking"`
	SACMode               bool                    `json:"sac_mode"`
	Temperature           float64                 `json:"temperature"`
	TimeoutSeconds        int                     `json:"timeout_seconds"`
	PagePromptPrefix      string                  `json:"page_prompt_prefix"`
	MergePromptPrefix     string                  `json:"merge_prompt_prefix"`
	MaxVirtualTokens      int                     `json:"max_virtual_tokens"`
	AttentionWindowTokens int                     `json:"attention_window_tokens"`
	AttentionSinksTokens  int                     `json:"attention_sinks_tokens"`
	MaxFullWriteLines     int                     `json:"max_full_write_lines"`
	IdlePrebakeSeconds    int                     `json:"idle_prebake_seconds"`
	SupportURL            string                  `json:"support_url"`
	DashboardFile         string                  `json:"dashboard_file"`
	Profiles              map[string]ModelProfile `json:"profiles"`
	Routes                []RouteRule             `json:"routes"`
	Security              SecurityConfig          `json:"security"`
	Alerts                AlertsConfig            `json:"alerts"`
	AgentMode             AgentModeConfig         `json:"agent_mode"`
	SimulacrumOracle      OracleConfig            `json:"simulacrum_oracle"`
	V3Part2               V3Part2Config           `json:"v3_part2"`
	TurtleNetGitHubRepo   string                  `json:"turtlenet_github_repo,omitempty"`
	TurtleNetGitHubToken  string                  `json:"turtlenet_github_token,omitempty"`
	TurtleNetPeers        []string                `json:"turtlenet_peers,omitempty"`
	TurtleNetToken        string                  `json:"turtlenet_token,omitempty"`
	AudioMode             string                  `json:"audio_mode"`
	AudioPiperBin         string                  `json:"audio_piper_bin"`
	AudioPiperModel       string                  `json:"audio_piper_model"`
	AudioWhisperBin       string                  `json:"audio_whisper_bin"`
	AudioWhisperModel     string                  `json:"audio_whisper_model"`
	AudioAPIBaseURL       string                  `json:"audio_api_base_url,omitempty"`
	AudioAPIKeySecret     string                  `json:"audio_api_key_secret,omitempty"`
	AudioAPIVoice         string                  `json:"audio_api_voice,omitempty"`
}

func (p *ProxyConfig) UnmarshalJSON(data []byte) error {
	type alias ProxyConfig
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err == nil {
		if rawTok, ok := probe["attention_window_tokens"]; ok {
			var s string
			if json.Unmarshal(rawTok, &s) == nil && strings.EqualFold(strings.TrimSpace(s), "auto") {
				probe["attention_window_tokens"] = json.RawMessage("0")
				if patched, mErr := json.Marshal(probe); mErr == nil {
					data = patched
				}
			}
		}
	}
	return json.Unmarshal(data, (*alias)(p))
}

func defaultModelProfiles() map[string]ModelProfile {
	return map[string]ModelProfile{
		"bonsai-27b-8gb": {
			ModelMatchRegex:     "(?i)bonsai",
			ThinkingTags:        []string{"<think>", "</think>"},
			ThinkingParamKey:    "chat_template_kwargs.thinking_budget",
			CharsPerToken:       3.2,
			SupportsNativeSlots: true,
			FastPath:            false,
		},
		"qwen3-coder": {
			ModelMatchRegex:     "(?i)qwen",
			ThinkingTags:        []string{"<think>", "</think>"},
			ThinkingParamKey:    "chat_template_kwargs.thinking_budget",
			CharsPerToken:       3.5,
			SupportsNativeSlots: true,
			FastPath:            false,
		},
		"deepseek-r1-distill": {
			ModelMatchRegex:     "(?i)deepseek|r1",
			ThinkingTags:        []string{"<think>", "</think>"},
			ThinkingParamKey:    "chat_template_kwargs.thinking_budget",
			CharsPerToken:       3.5,
			SupportsNativeSlots: true,
			FastPath:            false,
		},
		"gemma-llama-mistral": {
			ModelMatchRegex:     "(?i)gemma|llama|mistral|phi",
			ThinkingTags:        []string{},
			ThinkingParamKey:    "",
			CharsPerToken:       3.8,
			SupportsNativeSlots: true,
			FastPath:            false,
		},
		"fast-small-model": {
			ModelMatchRegex:     "(?i)fast|4b|7b|8b|mini",
			ThinkingTags:        []string{},
			ThinkingParamKey:    "",
			CharsPerToken:       3.8,
			SupportsNativeSlots: false,
			FastPath:            true,
		},
	}
}

func defaultConfig() ProxyConfig {
	return ProxyConfig{
		Listen:                ":8080",
		Backend:               "auto",
		Backends:              []string{},
		ActiveProfile:         "bonsai-27b-8gb",
		VirtualPoolMultiplier: 16,
		ToolFormatBridge:      "auto",
		MaxCachedWorkspaces:   4,
		WorkspacesDir:         "workspaces",
		PageChars:             18000,
		OverlapChars:          1500,
		MaxHitPages:           4,
		MaxPinnedChars:        3000,
		MaxMergeChars:         16500,
		PageMaxTokens:         1536,
		MaxTokens:             -1,
		DisablePageThink:      true,
		SACMode:              true,
		Temperature:           0.0,
		TimeoutSeconds:        600,
		PagePromptPrefix: "Keep thinking brief. Output ONLY exact verbatim lines, functions, or facts from this page that answer the Question below.\n" +
			"If this page contains nothing relevant to the Question, reply with exactly: NONE",
		MergePromptPrefix:     "Verbatim extracts found across the document (reproduce exact code/text faithfully without omitting lines):",
		MaxVirtualTokens:      262144,
		AttentionWindowTokens: 16384,
		AttentionSinksTokens:  2048,
		MaxFullWriteLines:     150,
		IdlePrebakeSeconds:    15,
		SupportURL:            "https://resouler.github.io",
		DashboardFile:         "",
		Profiles:              defaultModelProfiles(),
		Routes:                []RouteRule{},
		Security: SecurityConfig{
			Remote2FAEnabled:      false,
			TOTPSecret:            "",
			TOTPIssuer:            "PagedProxy",
			TOTPAccount:           "TurtleProxy:HomeRig",
			VaultUnlockTTLMinutes: 60,
			VaultFile:             "vault.enc",
		},
		Alerts: AlertsConfig{
			Enabled:            false,
			Provider:           "ntfy",
			WebhookURL:         "https://ntfy.sh",
			Topic:              "paged-proxy-turtle",
			OnTaskComplete:     true,
			OnBlockedOrLoop:    true,
			OnWatchdogRestart:  true,
			On2FAOrVaultAccess: true,
		},
		AgentMode: AgentModeConfig{
			Enabled:                 true,
			ExposePagedScanTool:     true,
			SlidingWindowCharBudget: 16500,
			ToolOutputMaxChars:      4500,
			WorkspaceMapMaxChars:    1200,
			RoutineThinkBudget:      1536,
			DebugThinkBudget:        4096,
			NudgeOnLoop:             true,
			NudgeNgramSize:          8,
			NudgeRepeatThreshold:    3,
			VerifyCmd:               "",
			MaxSelfHealRetries:      2,
			CoderMaxSteps: 60,
			CoderThinkCharLimit:     8500,
			CoderStepsPerJob:        10,
			CoderMaxAttempts:        2,
			CoderRepetitionPenalty:  1.12,
			CoderPresencePenalty:    0.4,
			CoderLoopChars:          120,
			CoderLoopRepeats:        4,
			CoderPlannerMaxTokens:   2048,
			CoderEnablePlanner:      true,
			CoderEnableRunCmd:       false,
			CoderWorkerStyle:        defaultCoderWorkerStyle,
			CoderPlannerStyle:       defaultCoderPlannerStyle,
			CoderRetryTemplate:      defaultCoderRetryTemplate,

		},
		SimulacrumOracle: OracleConfig{
			Enabled:          false,
			APIKeyEnv:        "GEMINI_API_KEY",
			Endpoint:         "https://googleapis.com",
			Model:            "gemini-4-hydrogen",
			DailyLimit:       20,
			MinLogicFailures: 2,
			QuotaFile:        "simulacrum_quota.json",
			LessonsFile:      "LESSONS.md",
			MaxLessonsChars:  2400,
			DatasetFile:      "rsi_dataset.jsonl",
		},
		V3Part2: V3Part2Config{
			PinnedPage0:          true,
			HotRAMPages:          2,
			ColdDiskCompress:     true,
			PagesDir:             "pages",
			StatsFile:            "stats.json",
			PassthroughMode:      false,
			IdleVRAMSleepMinutes: 15,
			BM25CrossPageRecall: BM25RecallConfig{
				Enabled:           true,
				MaxInjectedTokens: 300,
				MinScore:          2.5,
			},
			ThinkingPolicy: ThinkingPolicyConfig{
				Mode:                        "rule_based",
				LowFillThreshold:            0.75,
				HighFillThinkingCap:         256,
				NormalThinkingBudget:        2048,
				RotatePageOnComplexHighFill: true,
			},
			SemanticSchemaDiet: SchemaDietConfig{
				Enabled:         true,
				MaxToolsPerTurn: 6,
				AlwaysKeepTools: []string{"read_file", "write_to_file", "replace_in_file", "execute_command", "paged_scan_file"},
			},
			LoopBreaker: LoopBreakerConfig{
				Enabled:               true,
				MaxIdenticalToolCalls: 2,
				NgramRepeatThreshold:  3,
			},
		},
		AudioMode:         "offline",
		AudioPiperBin:     "audio_bin/piper/piper.exe",
		AudioPiperModel:   "audio_bin/piper/en_US-lessac-medium.onnx",
		AudioWhisperBin:   "audio_bin/whisper/whisper-cli.exe",
		AudioWhisperModel: "audio_bin/whisper/ggml-base.en.bin",
	}
}

func normalizeConfig(cfg ProxyConfig) ProxyConfig {
	def := defaultConfig()
	if strings.TrimSpace(cfg.Listen) == "" {
		cfg.Listen = def.Listen
	}
	if strings.TrimSpace(cfg.Backend) == "" {
		cfg.Backend = def.Backend
	}
	if !strings.EqualFold(cfg.Backend, "auto") {
		cfg.Backend = strings.TrimRight(cfg.Backend, "/")
	} else {
		cfg.Backend = "auto"
	}
	if strings.TrimSpace(cfg.ActiveProfile) == "" {
		cfg.ActiveProfile = def.ActiveProfile
	}
	if cfg.VirtualPoolMultiplier <= 0 {
		cfg.VirtualPoolMultiplier = def.VirtualPoolMultiplier
	}
	switch strings.ToLower(strings.TrimSpace(cfg.ToolFormatBridge)) {
	case "auto", "native_json", "xml_to_json", "json_to_xml":
		cfg.ToolFormatBridge = strings.ToLower(strings.TrimSpace(cfg.ToolFormatBridge))
	default:
		cfg.ToolFormatBridge = def.ToolFormatBridge
	}
	if cfg.MaxCachedWorkspaces <= 0 {
		cfg.MaxCachedWorkspaces = def.MaxCachedWorkspaces
	}
	cfg.WorkspacesDir = strings.TrimSpace(cfg.WorkspacesDir)
	if cfg.WorkspacesDir == "" {
		cfg.WorkspacesDir = def.WorkspacesDir
	}
	if len(cfg.Profiles) == 0 {
		cfg.Profiles = defaultModelProfiles()
	} else {
		for name, prof := range def.Profiles {
			if _, ok := cfg.Profiles[name]; !ok {
				cfg.Profiles[name] = prof
			}
		}
		for name, prof := range cfg.Profiles {
			if prof.CharsPerToken <= 0 {
				prof.CharsPerToken = 3.2
			}
			cfg.Profiles[name] = prof
		}
	}
	for i := range cfg.Routes {
		cfg.Routes[i].Backend = strings.TrimRight(strings.TrimSpace(cfg.Routes[i].Backend), "/")
		cfg.Routes[i].FallbackBackend = strings.TrimRight(strings.TrimSpace(cfg.Routes[i].FallbackBackend), "/")
	}

	if strings.TrimSpace(cfg.Security.TOTPIssuer) == "" {
		cfg.Security.TOTPIssuer = def.Security.TOTPIssuer
	}
	if strings.TrimSpace(cfg.Security.TOTPAccount) == "" {
		cfg.Security.TOTPAccount = def.Security.TOTPAccount
	}
	if strings.TrimSpace(cfg.Security.VaultFile) == "" {
		cfg.Security.VaultFile = def.Security.VaultFile
	}
	// Hardcoded >= 5-minute minimum floor that can never be set to 0.
	if cfg.Security.VaultUnlockTTLMinutes < HardcodedMinVaultTTLMinutes {
		cfg.Security.VaultUnlockTTLMinutes = HardcodedMinVaultTTLMinutes
	}

	if strings.TrimSpace(cfg.Alerts.Provider) == "" {
		cfg.Alerts.Provider = def.Alerts.Provider
	}
	cfg.Alerts.Provider = strings.ToLower(strings.TrimSpace(cfg.Alerts.Provider))
	if strings.TrimSpace(cfg.Alerts.WebhookURL) == "" {
		cfg.Alerts.WebhookURL = def.Alerts.WebhookURL
	}
	if strings.TrimSpace(cfg.Alerts.Topic) == "" {
		cfg.Alerts.Topic = def.Alerts.Topic
	}

	if cfg.PageChars <= 0 {
		cfg.PageChars = def.PageChars
	}
	if cfg.OverlapChars < 0 {
		cfg.OverlapChars = 0
	}
	if cfg.OverlapChars >= cfg.PageChars {
		cfg.OverlapChars = cfg.PageChars / 10
	}
	if cfg.MaxHitPages < 0 {
		cfg.MaxHitPages = def.MaxHitPages
	}
	if cfg.MaxPinnedChars <= 0 {
		cfg.MaxPinnedChars = def.MaxPinnedChars
	}
	if cfg.MaxMergeChars <= 0 {
		cfg.MaxMergeChars = def.MaxMergeChars
	}
	if cfg.PageMaxTokens == 0 {
		cfg.PageMaxTokens = def.PageMaxTokens
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = def.MaxTokens
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = def.TimeoutSeconds
	}
	if strings.TrimSpace(cfg.PagePromptPrefix) == "" {
		cfg.PagePromptPrefix = def.PagePromptPrefix
	}
	if strings.TrimSpace(cfg.MergePromptPrefix) == "" {
		cfg.MergePromptPrefix = def.MergePromptPrefix
	}
	if cfg.AttentionWindowTokens < 0 {
		cfg.AttentionWindowTokens = def.AttentionWindowTokens
	}
	if cfg.MaxVirtualTokens <= 0 {
		if cfg.AttentionWindowTokens > 0 {
			cfg.MaxVirtualTokens = cfg.AttentionWindowTokens * cfg.VirtualPoolMultiplier
		} else {
			cfg.MaxVirtualTokens = def.MaxVirtualTokens
		}
	}
	if cfg.AttentionSinksTokens <= 0 {
		cfg.AttentionSinksTokens = def.AttentionSinksTokens
	}
	if cfg.MaxFullWriteLines <= 0 {
		cfg.MaxFullWriteLines = def.MaxFullWriteLines
	}
	if cfg.IdlePrebakeSeconds <= 0 {
		cfg.IdlePrebakeSeconds = def.IdlePrebakeSeconds
	}
	if strings.TrimSpace(cfg.SupportURL) == "" {
		cfg.SupportURL = def.SupportURL
	}
	if cfg.AgentMode.SlidingWindowCharBudget <= 0 {
		cfg.AgentMode.SlidingWindowCharBudget = def.AgentMode.SlidingWindowCharBudget
	}
	if cfg.AgentMode.ToolOutputMaxChars <= 0 {
		cfg.AgentMode.ToolOutputMaxChars = def.AgentMode.ToolOutputMaxChars
	}
	if cfg.AgentMode.WorkspaceMapMaxChars <= 0 {
		cfg.AgentMode.WorkspaceMapMaxChars = def.AgentMode.WorkspaceMapMaxChars
	}
	if cfg.AgentMode.RoutineThinkBudget <= 0 {
		cfg.AgentMode.RoutineThinkBudget = def.AgentMode.RoutineThinkBudget
	}
	if cfg.AgentMode.DebugThinkBudget <= 0 {
		cfg.AgentMode.DebugThinkBudget = def.AgentMode.DebugThinkBudget
	}
	if cfg.AgentMode.NudgeNgramSize <= 1 {
		cfg.AgentMode.NudgeNgramSize = def.AgentMode.NudgeNgramSize
	}
	if cfg.AgentMode.NudgeRepeatThreshold <= 1 {
		cfg.AgentMode.NudgeRepeatThreshold = def.AgentMode.NudgeRepeatThreshold
	}
	if cfg.AgentMode.CoderMaxSteps < 0 {
		cfg.AgentMode.CoderMaxSteps = 0
	}
		if cfg.AgentMode.CoderThinkCharLimit < 0 {
		cfg.AgentMode.CoderThinkCharLimit = def.AgentMode.CoderThinkCharLimit
	}
	if cfg.AgentMode.CoderStepsPerJob <= 0 {
		cfg.AgentMode.CoderStepsPerJob = def.AgentMode.CoderStepsPerJob
	}
	if cfg.AgentMode.CoderMaxAttempts <= 0 {
		cfg.AgentMode.CoderMaxAttempts = def.AgentMode.CoderMaxAttempts
	}
	if cfg.AgentMode.CoderRepetitionPenalty <= 0 {
		cfg.AgentMode.CoderRepetitionPenalty = def.AgentMode.CoderRepetitionPenalty
	}
	if cfg.AgentMode.CoderPresencePenalty < 0 {
		cfg.AgentMode.CoderPresencePenalty = def.AgentMode.CoderPresencePenalty
	}
	if cfg.AgentMode.CoderLoopChars < 0 {
		cfg.AgentMode.CoderLoopChars = def.AgentMode.CoderLoopChars
	}
	if cfg.AgentMode.CoderLoopRepeats <= 1 {
		cfg.AgentMode.CoderLoopRepeats = def.AgentMode.CoderLoopRepeats
	}
	if cfg.AgentMode.CoderPlannerMaxTokens <= 0 {
		cfg.AgentMode.CoderPlannerMaxTokens = def.AgentMode.CoderPlannerMaxTokens
	}
	if strings.TrimSpace(cfg.AgentMode.CoderWorkerStyle) == "" {
		cfg.AgentMode.CoderWorkerStyle = def.AgentMode.CoderWorkerStyle
	}
	if strings.TrimSpace(cfg.AgentMode.CoderPlannerStyle) == "" {
		cfg.AgentMode.CoderPlannerStyle = def.AgentMode.CoderPlannerStyle
	}
	if strings.TrimSpace(cfg.AgentMode.CoderRetryTemplate) == "" {
		cfg.AgentMode.CoderRetryTemplate = def.AgentMode.CoderRetryTemplate
	}
	if cfg.V3Part2.HotRAMPages <= 0 {
		cfg.V3Part2.HotRAMPages = def.V3Part2.HotRAMPages
	}
	if strings.TrimSpace(cfg.V3Part2.PagesDir) == "" {
		cfg.V3Part2.PagesDir = def.V3Part2.PagesDir
	}
	if strings.TrimSpace(cfg.V3Part2.StatsFile) == "" {
		cfg.V3Part2.StatsFile = def.V3Part2.StatsFile
	}
	if cfg.V3Part2.BM25CrossPageRecall.MaxInjectedTokens <= 0 {
		cfg.V3Part2.BM25CrossPageRecall.MaxInjectedTokens = def.V3Part2.BM25CrossPageRecall.MaxInjectedTokens
	}
	if cfg.V3Part2.ThinkingPolicy.LowFillThreshold <= 0 || cfg.V3Part2.ThinkingPolicy.LowFillThreshold >= 1 {
		cfg.V3Part2.ThinkingPolicy.LowFillThreshold = def.V3Part2.ThinkingPolicy.LowFillThreshold
	}
	if cfg.V3Part2.ThinkingPolicy.HighFillThinkingCap <= 0 {
		cfg.V3Part2.ThinkingPolicy.HighFillThinkingCap = def.V3Part2.ThinkingPolicy.HighFillThinkingCap
	}
	if cfg.V3Part2.ThinkingPolicy.NormalThinkingBudget <= 0 {
		cfg.V3Part2.ThinkingPolicy.NormalThinkingBudget = def.V3Part2.ThinkingPolicy.NormalThinkingBudget
	}
	if cfg.V3Part2.SemanticSchemaDiet.MaxToolsPerTurn <= 0 {
		cfg.V3Part2.SemanticSchemaDiet.MaxToolsPerTurn = def.V3Part2.SemanticSchemaDiet.MaxToolsPerTurn
	}
	if cfg.V3Part2.LoopBreaker.MaxIdenticalToolCalls <= 0 {
		cfg.V3Part2.LoopBreaker.MaxIdenticalToolCalls = def.V3Part2.LoopBreaker.MaxIdenticalToolCalls
	}
	if cfg.V3Part2.LoopBreaker.NgramRepeatThreshold <= 1 {
		cfg.V3Part2.LoopBreaker.NgramRepeatThreshold = def.V3Part2.LoopBreaker.NgramRepeatThreshold
	}
	if cfg.SimulacrumOracle.DailyLimit <= 0 {
		cfg.SimulacrumOracle.DailyLimit = def.SimulacrumOracle.DailyLimit
	}
	if cfg.SimulacrumOracle.MinLogicFailures <= 0 {
		cfg.SimulacrumOracle.MinLogicFailures = def.SimulacrumOracle.MinLogicFailures
	}
	if strings.TrimSpace(cfg.SimulacrumOracle.QuotaFile) == "" {
		cfg.SimulacrumOracle.QuotaFile = def.SimulacrumOracle.QuotaFile
	}
	if strings.TrimSpace(cfg.SimulacrumOracle.LessonsFile) == "" {
		cfg.SimulacrumOracle.LessonsFile = def.SimulacrumOracle.LessonsFile
	}
	if cfg.SimulacrumOracle.MaxLessonsChars <= 0 {
		cfg.SimulacrumOracle.MaxLessonsChars = def.SimulacrumOracle.MaxLessonsChars
	}
	cfg.TurtleNetGitHubRepo = strings.Trim(strings.TrimSpace(cfg.TurtleNetGitHubRepo), "/")
	cfg.TurtleNetGitHubRepo = strings.TrimSuffix(cfg.TurtleNetGitHubRepo, ".git")
	if len(cfg.TurtleNetPeers) > 0 {
		for i := range cfg.TurtleNetPeers {
			cfg.TurtleNetPeers[i] = strings.TrimRight(strings.TrimSpace(cfg.TurtleNetPeers[i]), "/")
		}
	}
	cfg.TurtleNetToken = strings.TrimSpace(cfg.TurtleNetToken)
	switch strings.ToLower(strings.TrimSpace(cfg.AudioMode)) {
	case "offline", "api":
		cfg.AudioMode = strings.ToLower(strings.TrimSpace(cfg.AudioMode))
	default:
		cfg.AudioMode = def.AudioMode
	}
	if strings.TrimSpace(cfg.AudioPiperBin) == "" {
		cfg.AudioPiperBin = def.AudioPiperBin
	}
	if strings.TrimSpace(cfg.AudioPiperModel) == "" {
		cfg.AudioPiperModel = def.AudioPiperModel
	}
	if strings.TrimSpace(cfg.AudioWhisperBin) == "" {
		cfg.AudioWhisperBin = def.AudioWhisperBin
	}
	if strings.TrimSpace(cfg.AudioWhisperModel) == "" {
		cfg.AudioWhisperModel = def.AudioWhisperModel
	}
	cfg.AudioAPIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.AudioAPIBaseURL), "/")
	cfg.AudioAPIKeySecret = strings.TrimSpace(cfg.AudioAPIKeySecret)
	cfg.AudioAPIVoice = strings.TrimSpace(cfg.AudioAPIVoice)
	return cfg
}

func (c ProxyConfig) EffectiveAttentionWindowTokens() int {
	if c.AttentionWindowTokens > 0 {
		return c.AttentionWindowTokens
	}
	return 16384
}

func (c ProxyConfig) EffectiveMaxVirtualTokens() int {
	mult := c.VirtualPoolMultiplier
	if mult <= 0 {
		mult = 16
	}
	if c.AttentionWindowTokens > 0 {
		scaled := c.AttentionWindowTokens * mult
		if c.MaxVirtualTokens <= 0 || c.MaxVirtualTokens == 262144 && c.AttentionWindowTokens != 16384 {
			return scaled
		}
		return c.MaxVirtualTokens
	}
	if c.MaxVirtualTokens > 0 {
		return c.MaxVirtualTokens
	}
	return 16384 * mult
}

func (c ProxyConfig) ActiveBackends() []string {
	var out []string
	seen := make(map[string]bool)
	for _, b := range c.Backends {
		b = strings.TrimRight(strings.TrimSpace(b), "/")
		if b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	if len(out) == 0 && c.Backend != "" && c.Backend != "auto" {
		out = append(out, strings.TrimRight(c.Backend, "/"))
	}
	return out
}

func resolveDefaultConfigPath() string {
	if _, err := os.Stat("paged_proxy.json"); err == nil {
		return "paged_proxy.json"
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "paged_proxy.json")
	}
	return "paged_proxy.json"
}

type ConfigStore struct {
	mu              sync.RWMutex
	path            string
	cfg             ProxyConfig
	lastMod         time.Time
	backendOverride string
}

func NewConfigStore(customPath string) *ConfigStore {
	p := customPath
	if strings.TrimSpace(p) == "" {
		p = resolveDefaultConfigPath()
	}
	cs := &ConfigStore{path: p, cfg: defaultConfig()}
	cs.reloadLocked(true)
	return cs
}

func (cs *ConfigStore) Path() string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.path
}

func (cs *ConfigStore) SetBackendOverride(b string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.backendOverride = strings.TrimRight(strings.TrimSpace(b), "/")
	if cs.backendOverride != "" {
		cs.cfg.Backend = cs.backendOverride
	}
}

func (cs *ConfigStore) Get() ProxyConfig {
	if info, err := os.Stat(cs.path); err == nil {
		cs.mu.RLock()
		unchanged := !info.ModTime().After(cs.lastMod)
		cs.mu.RUnlock()
		if !unchanged {
			cs.mu.Lock()
			cs.reloadLocked(false)
			cs.mu.Unlock()
		}
	}
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cfg
}

func (cs *ConfigStore) Save(newCfg ProxyConfig) error {
	norm := normalizeConfig(newCfg)
	if err := os.MkdirAll(norm.WorkspacesDir, 0755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(cs.path)
	tmp, err := os.CreateTemp(dir, ".paged_proxy_*.tmp")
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
	if err := os.Rename(tmpPath, cs.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.backendOverride != "" {
		norm.Backend = cs.backendOverride
	}
	cs.cfg = norm
	if info, sErr := os.Stat(cs.path); sErr == nil {
		cs.lastMod = info.ModTime()
	}
	return nil
}

func (cs *ConfigStore) reloadLocked(createIfMissing bool) {
	data, err := os.ReadFile(cs.path)
	if err != nil {
		if os.IsNotExist(err) && createIfMissing {
			if raw, mErr := json.MarshalIndent(cs.cfg, "", "  "); mErr == nil {
				_ = os.WriteFile(cs.path, raw, 0644)
				log.Printf("[paged-proxy] Created default config at %s", cs.path)
			}
		}
		return
	}
	loaded := defaultConfig()
	if uErr := json.Unmarshal(data, &loaded); uErr != nil {
		log.Printf("[paged-proxy] Warning: failed to parse %s (%v); keeping previous config", cs.path, uErr)
		return
	}
	loaded = normalizeConfig(loaded)
	if cs.backendOverride != "" {
		loaded.Backend = cs.backendOverride
	}
	cs.cfg = loaded
	if info, sErr := os.Stat(cs.path); sErr == nil {
		cs.lastMod = info.ModTime()
	}
}

type LifetimeStats struct {
	TokensServed       uint64  `json:"tokens_served"`
	PrefillSecSaved    float64 `json:"prefill_sec_saved"`
	TotalGenTokens     uint64  `json:"total_gen_tokens"`
	TotalGenSeconds    float64 `json:"total_gen_seconds"`
	AvgTokPerSec       float64 `json:"avg_tok_per_sec"`
	PageRotations      uint64  `json:"page_rotations"`
	SchemaTokensPruned uint64  `json:"schema_tokens_pruned"`
	BM25Recalls        uint64  `json:"bm25_recalls"`
	LoopBreaks         uint64  `json:"loop_breaks"`
}

type StatsStore struct {
	mu    sync.Mutex
	path  string
	stats LifetimeStats
}

func NewStatsStore(path string) *StatsStore {
	if strings.TrimSpace(path) == "" {
		path = "stats.json"
	}
	ss := &StatsStore{path: path}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &ss.stats)
	}
	return ss
}

func (ss *StatsStore) Record(tokens uint64, prefillSavedSec float64, genToks uint64, genSec float64, prunedSchema uint64, recalled bool, rotated bool, loopBroke bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.stats.TokensServed += tokens
	ss.stats.PrefillSecSaved += prefillSavedSec
	ss.stats.TotalGenTokens += genToks
	ss.stats.TotalGenSeconds += genSec
	if ss.stats.TotalGenSeconds > 0 {
		ss.stats.AvgTokPerSec = float64(ss.stats.TotalGenTokens) / ss.stats.TotalGenSeconds
	}
	ss.stats.SchemaTokensPruned += prunedSchema
	if recalled {
		ss.stats.BM25Recalls++
	}
	if rotated {
		ss.stats.PageRotations++
	}
	if loopBroke {
		ss.stats.LoopBreaks++
	}
	if raw, err := json.MarshalIndent(ss.stats, "", "  "); err == nil {
		_ = os.WriteFile(ss.path, raw, 0644)
	}
}

func (ss *StatsStore) Get() LifetimeStats {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.stats
}