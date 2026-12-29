package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

// Config holds non-secret Core configuration loaded from config.yaml.
type Config struct {
	Timezone    string                   `yaml:"timezone"`
	Paths       PathsConfig              `yaml:"paths"`
	LLM         LLMConfig                `yaml:"llm"`
	Bot         BotConfig                `yaml:"bot"`
	Channels    map[string]ChannelConfig `yaml:"channels"`
	Dispatcher  DispatcherConfig         `yaml:"dispatcher"`
	Discord     DiscordConfig            `yaml:"discord"`
	TraQ        TraQConfig               `yaml:"traq"`
	Webhook     WebhookConfig            `yaml:"webhook"`
	Dashboard   DashboardConfig          `yaml:"dashboard"`
	Runner      RunnerConfig             `yaml:"runner"`
	Attachments AttachmentsConfig        `yaml:"attachments"`
	AgentTrace  AgentTraceConfig         `yaml:"agent_trace"`
}

// ChannelTarget binds a logical channel to a concrete frontend adapter and channel ID.
type ChannelTarget struct {
	Frontend  string `yaml:"frontend"`
	ChannelID string `yaml:"channel_id"`
}

// ChannelConfig defines a logical notification/conversation channel in config.yaml.
// Either (Frontend, ChannelID) for a single target or Targets for multi-target fan-out may be used.
// Listen and AlwaysRespond control inbound message handling (primarily for Discord; traQ controls
// scope via joined channels). AlwaysRespond implies Listen.
type ChannelConfig struct {
	Description   string          `yaml:"description,omitempty"`
	Frontend      string          `yaml:"frontend,omitempty"`
	ChannelID     string          `yaml:"channel_id,omitempty"`
	Targets       []ChannelTarget `yaml:"targets,omitempty"`
	Listen        bool            `yaml:"listen,omitempty"`
	AlwaysRespond bool            `yaml:"always_respond,omitempty"`
}

// ResolvedTargets returns the normalized concrete targets for this logical channel.
func (c ChannelConfig) ResolvedTargets() []ChannelTarget {
	if len(c.Targets) > 0 {
		out := make([]ChannelTarget, 0, len(c.Targets))
		for _, t := range c.Targets {
			fe := strings.ToLower(strings.TrimSpace(t.Frontend))
			id := strings.TrimSpace(t.ChannelID)
			if fe != "" && id != "" {
				out = append(out, ChannelTarget{Frontend: fe, ChannelID: id})
			}
		}
		return out
	}
	fe := strings.ToLower(strings.TrimSpace(c.Frontend))
	id := strings.TrimSpace(c.ChannelID)
	if fe != "" && id != "" {
		return []ChannelTarget{{Frontend: fe, ChannelID: id}}
	}
	return nil
}

type PathsConfig struct {
	DataDir        string `yaml:"data_dir"`
	JobsDir        string `yaml:"jobs_dir"`
	ToolsDir       string `yaml:"tools_dir"`
	StoresDir      string `yaml:"stores_dir"`
	UVCacheDir     string `yaml:"uv_cache_dir"`
	JobSecretsFile string `yaml:"job_secrets_file"`
}

const DefaultLLMModelProfile = "fast"

type LLMModelConfig struct {
	Provider    string `yaml:"provider"`
	Model       string `yaml:"model"`
	ServiceTier string `yaml:"service_tier,omitempty"`
	Fallback    string `yaml:"fallback,omitempty"`
}

type LLMRoutesConfig struct {
	Chat        string `yaml:"chat"`
	AmbientChat string `yaml:"ambient_chat"`
	AutoJob     string `yaml:"auto_job"`
	LLMWrap     string `yaml:"llm_wrap"`
	Search      string `yaml:"search"`
	Escalate    string `yaml:"escalate"`
}

type LLMConfig struct {
	Models             map[string]LLMModelConfig `yaml:"models"`
	Routes             LLMRoutesConfig           `yaml:"routes"`
	AgentMaxStepsChat  int                       `yaml:"agent_max_steps_chat"`
	AgentMaxStepsAuto  int                       `yaml:"agent_max_steps_auto"`
	AutoJobRetryDelays []string                  `yaml:"auto_job_retry_delays"`
}

// UnmarshalYAML loads LLMConfig. When "models" is explicitly specified in YAML,
// it replaces the default map rather than merging stale default entries.
func (l *LLMConfig) UnmarshalYAML(value *yaml.Node) error {
	type rawLLMConfig struct {
		Models             map[string]LLMModelConfig `yaml:"models"`
		Routes             *LLMRoutesConfig          `yaml:"routes"`
		AgentMaxStepsChat  *int                      `yaml:"agent_max_steps_chat"`
		AgentMaxStepsAuto  *int                      `yaml:"agent_max_steps_auto"`
		AutoJobRetryDelays *[]string                 `yaml:"auto_job_retry_delays"`
	}
	var raw rawLLMConfig
	if err := value.Decode(&raw); err != nil {
		return err
	}
	if raw.Models != nil {
		l.Models = raw.Models
	}
	if raw.Routes != nil {
		if strings.TrimSpace(raw.Routes.Chat) != "" {
			l.Routes.Chat = strings.TrimSpace(raw.Routes.Chat)
		}
		if strings.TrimSpace(raw.Routes.AmbientChat) != "" {
			l.Routes.AmbientChat = strings.TrimSpace(raw.Routes.AmbientChat)
		}
		if strings.TrimSpace(raw.Routes.AutoJob) != "" {
			l.Routes.AutoJob = strings.TrimSpace(raw.Routes.AutoJob)
		}
		if strings.TrimSpace(raw.Routes.LLMWrap) != "" {
			l.Routes.LLMWrap = strings.TrimSpace(raw.Routes.LLMWrap)
		}
		l.Routes.Search = strings.TrimSpace(raw.Routes.Search)
		l.Routes.Escalate = strings.TrimSpace(raw.Routes.Escalate)
	}
	if raw.AgentMaxStepsChat != nil {
		l.AgentMaxStepsChat = *raw.AgentMaxStepsChat
	}
	if raw.AgentMaxStepsAuto != nil {
		l.AgentMaxStepsAuto = *raw.AgentMaxStepsAuto
	}
	if raw.AutoJobRetryDelays != nil {
		out := make([]string, len(*raw.AutoJobRetryDelays))
		for i, s := range *raw.AutoJobRetryDelays {
			out[i] = strings.TrimSpace(s)
		}
		l.AutoJobRetryDelays = out
	}
	return nil
}

// ParsedAutoJobRetryDelays parses AutoJobRetryDelays into time.Duration values.
// Returns nil when AutoJobRetryDelays is nil (unset), or an empty non-nil slice when
// explicitly configured as empty (disabling delayed retries).
func (l LLMConfig) ParsedAutoJobRetryDelays() []time.Duration {
	if l.AutoJobRetryDelays == nil {
		return nil
	}
	out := make([]time.Duration, 0, len(l.AutoJobRetryDelays))
	for _, raw := range l.AutoJobRetryDelays {
		d, err := time.ParseDuration(strings.TrimSpace(raw))
		if err == nil && d > 0 {
			out = append(out, d)
		}
	}
	return out
}

// RouteProfile returns the configured model profile name for a given Agent mode.
// Standard modes ("chat", "ambient_chat", "auto_job", "llm_wrap", "search") default to "fast".
// "escalate" returns empty string when not configured (dynamic handoff disabled).
func (l LLMConfig) RouteProfile(mode string) string {
	var p string
	switch mode {
	case "chat":
		p = strings.TrimSpace(l.Routes.Chat)
	case "ambient_chat":
		p = strings.TrimSpace(l.Routes.AmbientChat)
	case "auto_job":
		p = strings.TrimSpace(l.Routes.AutoJob)
	case "llm_wrap":
		p = strings.TrimSpace(l.Routes.LLMWrap)
	case "search":
		p = strings.TrimSpace(l.Routes.Search)
	case "escalate":
		return strings.TrimSpace(l.Routes.Escalate)
	}
	if p == "" {
		return DefaultLLMModelProfile
	}
	return p
}

// ModelForRoute returns the resolved profile name and LLMModelConfig for mode.
func (l LLMConfig) ModelForRoute(mode string) (string, LLMModelConfig, bool) {
	profile := l.RouteProfile(mode)
	if profile == "" {
		return "", LLMModelConfig{}, false
	}
	mc, ok := l.Models[profile]
	return profile, mc, ok
}

type BotConfig struct {
	Names                     []string `yaml:"names"`
	HistoryLimit              int      `yaml:"history_limit"`
	CrossFrontendHistoryLimit int      `yaml:"cross_frontend_history_limit"`
	HistoryMaxAgeHours        int      `yaml:"history_max_age_hours"`
	ChatSessionTTLMinutes     int      `yaml:"chat_session_ttl_minutes"`
	ChatSessionMaxTurns       int      `yaml:"chat_session_max_turns"`
	AmbientDebounceMS         int      `yaml:"ambient_debounce_ms"`
}

type DispatcherConfig struct {
	QuietHours            QuietHoursConfig `yaml:"quiet_hours"`
	CasualCooldownMinutes int              `yaml:"casual_cooldown_minutes"`
	CasualDailyLimit      int              `yaml:"casual_daily_limit"`
	DefaultChannel        string           `yaml:"default_channel"`
	ApprovalChannel       string           `yaml:"approval_channel"`
	SystemLogChannel      string           `yaml:"system_log_channel"`
	UrgentChannel         string           `yaml:"urgent_channel"`
}

type QuietHoursConfig struct {
	Enabled bool   `yaml:"enabled"`
	Start   string `yaml:"start"`
	End     string `yaml:"end"`
}

type DiscordConfig struct {
	Enabled        bool     `yaml:"enabled"`
	AllowedUserIDs []string `yaml:"allowed_user_ids"`
}

type TraQConfig struct {
	Enabled             bool             `yaml:"enabled"`
	Origin              string           `yaml:"origin"`
	AllowedUserIDs      []string         `yaml:"allowed_user_ids"`
	LLMTriggerWords     []string         `yaml:"llm_trigger_words"`
	AllowDirectMessages bool             `yaml:"allow_direct_messages"`
	StartupChannelID    string           `yaml:"startup_channel_id"`
	StartupMessage      string           `yaml:"startup_message"`
	ShutdownMessage     string           `yaml:"shutdown_message"`
	Markov              TraQMarkovConfig `yaml:"markov"`
}

type TraQMarkovConfig struct {
	Enabled              bool     `yaml:"enabled"`
	MessagesDBPath       string   `yaml:"messages_db_path"`
	UserDictPath         string   `yaml:"user_dict_path"`
	OwnerUserID          string   `yaml:"owner_user_id"`
	HealthCheckChannelID string   `yaml:"health_check_channel_id"`
	CallingTriggers      []string `yaml:"calling_triggers"`
	RandomReplyPercent   int      `yaml:"random_reply_percent"`
	MaxTokens            int      `yaml:"max_tokens"`
	MeowEnabled          bool     `yaml:"meow_enabled"`
}

type WebhookConfig struct {
	Enabled              bool   `yaml:"enabled"`
	ListenAddr           string `yaml:"listen_addr"`
	EventDebounceSeconds int    `yaml:"event_debounce_seconds"`
}

type DashboardConfig struct {
	Enabled    bool   `yaml:"enabled"`
	ListenAddr string `yaml:"listen_addr"`
	StaticDir  string `yaml:"static_dir"`
}

type RunnerConfig struct {
	DefaultTimeoutSeconds int    `yaml:"default_timeout_seconds"`
	MaxOutputBytes        int    `yaml:"max_output_bytes"`
	MinNextRunSeconds     int    `yaml:"min_next_run_seconds"`
	FallbackRetryMinutes  int    `yaml:"fallback_retry_minutes"`
	MaxEventDepth         int    `yaml:"max_event_depth"`
	MaxToolCallsPerJob    int    `yaml:"max_tool_calls_per_job"`
	SandboxUser           string `yaml:"sandbox_user"`
}

type AttachmentsConfig struct {
	Dir              string `yaml:"dir"`
	MaxFileSizeBytes int64  `yaml:"max_file_size_bytes"`
	MaxPerMessage    int    `yaml:"max_per_message"`
	TTLHours         int    `yaml:"ttl_hours"`
	MaxCachedFiles   int    `yaml:"max_cached_files"`
	ReadMaxChars     int    `yaml:"read_max_chars"`
}

type AgentTraceConfig struct {
	Enabled       bool `yaml:"enabled"`
	MaxRecords    int  `yaml:"max_records"`
	RetentionDays int  `yaml:"retention_days"`
	MaxFieldChars int  `yaml:"max_field_chars"`
}

// CoreSecrets holds secrets exclusively for the Core process.
// These are loaded from process environment variables and never passed to jobs.
type CoreSecrets struct {
	DiscordBotToken    string
	TraQBotAccessToken string
	LLMAPIKey          string
	WebhookToken       string
}

// Default returns a Config populated with SPEC.md defaults.
func Default() *Config {
	return &Config{
		Timezone: "Asia/Tokyo",
		Paths: PathsConfig{
			DataDir:        "./data",
			JobsDir:        "./jobs",
			UVCacheDir:     "./uv-cache",
			JobSecretsFile: "./data/job_secrets.env",
		},
		LLM: LLMConfig{
			Models: map[string]LLMModelConfig{
				DefaultLLMModelProfile: {
					Provider: "gemini",
					Model:    "gemini-2.5-flash",
				},
			},
			Routes: LLMRoutesConfig{
				Chat:        DefaultLLMModelProfile,
				AmbientChat: DefaultLLMModelProfile,
				AutoJob:     DefaultLLMModelProfile,
				LLMWrap:     DefaultLLMModelProfile,
			},
			AgentMaxStepsChat:  20,
			AgentMaxStepsAuto:  5,
			AutoJobRetryDelays: []string{"5m", "15m", "30m"},
		},
		Bot: BotConfig{
			Names:                     []string{"相棒", "アシスタント"},
			HistoryLimit:              30,
			CrossFrontendHistoryLimit: 10,
			HistoryMaxAgeHours:        24,
			ChatSessionTTLMinutes:     5,
			ChatSessionMaxTurns:       10,
		},
		Channels: map[string]ChannelConfig{},
		Dispatcher: DispatcherConfig{
			QuietHours: QuietHoursConfig{
				Enabled: true,
				Start:   "23:00",
				End:     "07:00",
			},
			CasualCooldownMinutes: 120,
			CasualDailyLimit:      5,
		},
		Discord: DiscordConfig{
			Enabled: false,
		},
		TraQ: TraQConfig{
			Enabled:             false,
			Origin:              "wss://q.trap.jp",
			AllowDirectMessages: true,
			StartupMessage:      ":okita-nya:",
			ShutdownMessage:     ":zzz:",
			Markov: TraQMarkovConfig{
				Enabled:            false,
				MessagesDBPath:     "./data/traq_messages.db",
				UserDictPath:       "./data/stamps.txt",
				CallingTriggers:    []string{"ろぼるーく", "@BOT_roboluke"},
				RandomReplyPercent: 10,
				MaxTokens:          50,
				MeowEnabled:        true,
			},
		},
		Webhook: WebhookConfig{
			Enabled:              false,
			ListenAddr:           ":8080",
			EventDebounceSeconds: 60,
		},
		Dashboard: DashboardConfig{
			Enabled:    false,
			ListenAddr: ":8081",
			StaticDir:  "./web/dist",
		},
		Runner: RunnerConfig{
			DefaultTimeoutSeconds: 60,
			MaxOutputBytes:        1048576, // 1MB
			MinNextRunSeconds:     60,
			FallbackRetryMinutes:  60,
			MaxEventDepth:         3,
			MaxToolCallsPerJob:    16,
			SandboxUser:           "runner",
		},
		Attachments: AttachmentsConfig{
			MaxFileSizeBytes: 25 << 20, // 25MB
			MaxPerMessage:    5,
			TTLHours:         24,
			MaxCachedFiles:   20,
			ReadMaxChars:     8000,
		},
		AgentTrace: AgentTraceConfig{
			Enabled:       true,
			MaxRecords:    500,
			RetentionDays: 30,
			MaxFieldChars: 16000,
		},
	}
}

// Load reads YAML configuration from path, overlaying values onto defaults.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	cfg := Default()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if cfg.Channels == nil {
		cfg.Channels = map[string]ChannelConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}

// LoadCoreSecrets reads Core-only secrets from environment variables.
func LoadCoreSecrets() CoreSecrets {
	return CoreSecrets{
		DiscordBotToken:    os.Getenv("DISCORD_BOT_TOKEN"),
		TraQBotAccessToken: os.Getenv("TRAQ_BOT_ACCESS_TOKEN"),
		LLMAPIKey:          os.Getenv("LLM_API_KEY"),
		WebhookToken:       os.Getenv("WEBHOOK_TOKEN"),
	}
}

// Validate checks that configuration values are well-formed.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Timezone) == "" {
		return errors.New("timezone must not be empty")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", c.Timezone, err)
	}
	if strings.TrimSpace(c.Paths.DataDir) == "" {
		return errors.New("paths.data_dir must not be empty")
	}
	if strings.TrimSpace(c.Paths.JobsDir) == "" {
		return errors.New("paths.jobs_dir must not be empty")
	}
	if strings.TrimSpace(c.Paths.UVCacheDir) == "" {
		return errors.New("paths.uv_cache_dir must not be empty")
	}
	if c.Runner.DefaultTimeoutSeconds <= 0 {
		return errors.New("runner.default_timeout_seconds must be positive")
	}
	if c.Runner.MaxOutputBytes <= 0 {
		return errors.New("runner.max_output_bytes must be positive")
	}
	if c.Runner.MinNextRunSeconds <= 0 {
		return errors.New("runner.min_next_run_seconds must be positive")
	}
	if c.Runner.FallbackRetryMinutes <= 0 {
		return errors.New("runner.fallback_retry_minutes must be positive")
	}
	if c.Runner.MaxEventDepth <= 0 {
		return errors.New("runner.max_event_depth must be positive")
	}
	if c.Runner.MaxToolCallsPerJob <= 0 {
		return errors.New("runner.max_tool_calls_per_job must be positive")
	}
	if c.Dispatcher.QuietHours.Enabled {
		if _, err := time.Parse("15:04", c.Dispatcher.QuietHours.Start); err != nil {
			return fmt.Errorf("invalid dispatcher.quiet_hours.start %q: %w", c.Dispatcher.QuietHours.Start, err)
		}
		if _, err := time.Parse("15:04", c.Dispatcher.QuietHours.End); err != nil {
			return fmt.Errorf("invalid dispatcher.quiet_hours.end %q: %w", c.Dispatcher.QuietHours.End, err)
		}
	}
	if c.Dispatcher.CasualCooldownMinutes < 0 {
		return errors.New("dispatcher.casual_cooldown_minutes must be non-negative")
	}
	if c.Dispatcher.CasualDailyLimit < 0 {
		return errors.New("dispatcher.casual_daily_limit must be non-negative")
	}
	if len(c.LLM.Models) == 0 {
		return errors.New("llm.models must define at least one model profile")
	}
	for name, mc := range c.LLM.Models {
		if strings.TrimSpace(name) == "" {
			return errors.New("llm.models profile name must not be empty")
		}
		if strings.TrimSpace(mc.Provider) == "" {
			return fmt.Errorf("llm.models.%s.provider must not be empty", name)
		}
		if strings.TrimSpace(mc.Model) == "" {
			return fmt.Errorf("llm.models.%s.model must not be empty", name)
		}
		switch strings.ToLower(strings.TrimSpace(mc.ServiceTier)) {
		case "", "standard", "flex", "priority":
		default:
			return fmt.Errorf("llm.models.%s.service_tier must be one of standard, flex, priority (got %q)", name, mc.ServiceTier)
		}
		if fb := strings.TrimSpace(mc.Fallback); fb != "" {
			if _, ok := c.LLM.Models[fb]; !ok {
				return fmt.Errorf("llm.models.%s.fallback references unknown model profile %q", name, fb)
			}
			visited := map[string]bool{name: true}
			cur := fb
			for cur != "" {
				if visited[cur] {
					return fmt.Errorf("llm.models.%s.fallback contains cycle at %q", name, cur)
				}
				visited[cur] = true
				cur = strings.TrimSpace(c.LLM.Models[cur].Fallback)
			}
		}
	}
	for _, route := range []string{"chat", "ambient_chat", "auto_job", "llm_wrap", "search"} {
		profile := c.LLM.RouteProfile(route)
		if _, ok := c.LLM.Models[profile]; !ok {
			return fmt.Errorf("llm.routes.%s references unknown model profile %q", route, profile)
		}
	}
	if esc := c.LLM.RouteProfile("escalate"); esc != "" {
		if _, ok := c.LLM.Models[esc]; !ok {
			return fmt.Errorf("llm.routes.escalate references unknown model profile %q", esc)
		}
	}
	if c.LLM.AgentMaxStepsChat <= 0 {
		return errors.New("llm.agent_max_steps_chat must be positive")
	}
	if c.LLM.AgentMaxStepsAuto <= 0 {
		return errors.New("llm.agent_max_steps_auto must be positive")
	}
	for i, raw := range c.LLM.AutoJobRetryDelays {
		s := strings.TrimSpace(raw)
		if s == "" {
			return fmt.Errorf("llm.auto_job_retry_delays[%d] must not be empty", i)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("llm.auto_job_retry_delays[%d] invalid duration %q: %w", i, raw, err)
		}
		if d <= 0 {
			return fmt.Errorf("llm.auto_job_retry_delays[%d] must be positive (got %q)", i, raw)
		}
	}
	if c.Bot.HistoryLimit <= 0 {
		return errors.New("bot.history_limit must be positive")
	}
	if c.Bot.CrossFrontendHistoryLimit < 0 {
		return errors.New("bot.cross_frontend_history_limit must be non-negative")
	}
	if c.Bot.HistoryMaxAgeHours <= 0 {
		return errors.New("bot.history_max_age_hours must be positive")
	}
	if c.Bot.ChatSessionTTLMinutes < 0 {
		return errors.New("bot.chat_session_ttl_minutes must be non-negative")
	}
	if c.Bot.ChatSessionMaxTurns <= 0 {
		return errors.New("bot.chat_session_max_turns must be positive")
	}
	if c.Bot.AmbientDebounceMS < 0 {
		return errors.New("bot.ambient_debounce_ms must be non-negative")
	}
	for name, ch := range c.Channels {
		if strings.TrimSpace(name) == "" {
			return errors.New("channels key must not be empty")
		}
		if len(ch.Targets) > 0 && (strings.TrimSpace(ch.Frontend) != "" || strings.TrimSpace(ch.ChannelID) != "") {
			return fmt.Errorf("channels.%s cannot set both targets and frontend/channel_id", name)
		}
		if len(ch.Targets) > 0 {
			for i, t := range ch.Targets {
				if strings.TrimSpace(t.Frontend) == "" || strings.TrimSpace(t.ChannelID) == "" {
					return fmt.Errorf("channels.%s.targets[%d] requires both frontend and channel_id", name, i)
				}
			}
		} else {
			if strings.TrimSpace(ch.Frontend) == "" || strings.TrimSpace(ch.ChannelID) == "" {
				return fmt.Errorf("channels.%s requires frontend and channel_id (or targets)", name)
			}
		}
	}
	if len(c.Channels) > 0 {
		allCh := c.AllLogicalChannels()
		for field, ref := range map[string]string{
			"dispatcher.default_channel":    strings.TrimSpace(c.Dispatcher.DefaultChannel),
			"dispatcher.approval_channel":   strings.TrimSpace(c.Dispatcher.ApprovalChannel),
			"dispatcher.system_log_channel": strings.TrimSpace(c.Dispatcher.SystemLogChannel),
			"dispatcher.urgent_channel":     strings.TrimSpace(c.Dispatcher.UrgentChannel),
		} {
			if ref != "" {
				if _, ok := allCh[ref]; !ok {
					return fmt.Errorf("%s references unknown logical channel %q", field, ref)
				}
			}
		}
	}
	if c.TraQ.Enabled && strings.TrimSpace(c.TraQ.Origin) == "" {
		return errors.New("traq.origin must not be empty when traq is enabled")
	}
	if c.TraQ.Markov.RandomReplyPercent < 0 || c.TraQ.Markov.RandomReplyPercent > 100 {
		return errors.New("traq.markov.random_reply_percent must be between 0 and 100")
	}
	if c.TraQ.Markov.MaxTokens < 0 {
		return errors.New("traq.markov.max_tokens must be non-negative")
	}
	if c.Attachments.MaxFileSizeBytes <= 0 {
		return errors.New("attachments.max_file_size_bytes must be positive")
	}
	if c.Attachments.MaxPerMessage <= 0 {
		return errors.New("attachments.max_per_message must be positive")
	}
	if c.Attachments.TTLHours <= 0 {
		return errors.New("attachments.ttl_hours must be positive")
	}
	if c.Attachments.MaxCachedFiles <= 0 {
		return errors.New("attachments.max_cached_files must be positive")
	}
	if c.Attachments.ReadMaxChars <= 0 {
		return errors.New("attachments.read_max_chars must be positive")
	}
	if c.AgentTrace.MaxRecords < 0 {
		return errors.New("agent_trace.max_records must be non-negative")
	}
	if c.AgentTrace.RetentionDays < 0 {
		return errors.New("agent_trace.retention_days must be non-negative")
	}
	if c.AgentTrace.MaxFieldChars <= 0 {
		return errors.New("agent_trace.max_field_chars must be positive")
	}
	if c.Dashboard.Enabled {
		if strings.TrimSpace(c.Dashboard.ListenAddr) == "" {
			return errors.New("dashboard.listen_addr must not be empty when dashboard is enabled")
		}
		if c.Webhook.Enabled && strings.TrimSpace(c.Webhook.ListenAddr) == strings.TrimSpace(c.Dashboard.ListenAddr) {
			return fmt.Errorf("dashboard.listen_addr (%s) must not collide with webhook.listen_addr", c.Dashboard.ListenAddr)
		}
	}
	return nil
}

// CoreDBPath returns the path to core.db inside data_dir.
func (c *Config) CoreDBPath() string {
	return filepath.Join(c.Paths.DataDir, "core.db")
}

// AttachmentsDir returns the configured attachment cache directory,
// defaulting to <data_dir>/attachments.
func (c *Config) AttachmentsDir() string {
	if strings.TrimSpace(c.Attachments.Dir) != "" {
		return c.Attachments.Dir
	}
	return filepath.Join(c.Paths.DataDir, "attachments")
}

// ToolsDir returns the configured custom tools directory,
// defaulting to a "tools" sibling of jobs_dir (e.g. "./tools").
func (c *Config) ToolsDir() string {
	if strings.TrimSpace(c.Paths.ToolsDir) != "" {
		return c.Paths.ToolsDir
	}
	if strings.TrimSpace(c.Paths.JobsDir) != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(c.Paths.JobsDir)), "tools")
	}
	return "./tools"
}

// StoresDir returns the configured named SQLite stores directory,
// defaulting to a "stores" sibling of jobs_dir (e.g. "./stores").
func (c *Config) StoresDir() string {
	if strings.TrimSpace(c.Paths.StoresDir) != "" {
		return c.Paths.StoresDir
	}
	if strings.TrimSpace(c.Paths.JobsDir) != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(c.Paths.JobsDir)), "stores")
	}
	return "./stores"
}

// EnsureDirs creates runtime directories (data_dir, jobs_dir, tools_dir, stores_dir, uv_cache_dir, attachments_dir) if missing.
func (c *Config) EnsureDirs() error {
	for _, dir := range []string{c.Paths.DataDir, c.Paths.JobsDir, c.ToolsDir(), c.StoresDir(), c.Paths.UVCacheDir, c.AttachmentsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create dir %q: %w", dir, err)
		}
	}
	return nil
}

// HasConfiguredChannels reports whether top-level logical channels are defined.
func (c *Config) HasConfiguredChannels() bool {
	return c != nil && len(c.Channels) > 0
}

// AllLogicalChannels returns a copy of all configured top-level logical channels.
func (c *Config) AllLogicalChannels() map[string]ChannelConfig {
	out := make(map[string]ChannelConfig)
	if c == nil {
		return out
	}
	for name, ch := range c.Channels {
		n := strings.TrimSpace(name)
		if n == "" {
			continue
		}
		out[n] = ch
	}
	return out
}

// DefaultNotificationChannel returns the logical channel name used when no channel is specified.
func (c *Config) DefaultNotificationChannel() string {
	if c != nil && strings.TrimSpace(c.Dispatcher.DefaultChannel) != "" {
		return strings.TrimSpace(c.Dispatcher.DefaultChannel)
	}
	return "default"
}

// ApprovalNotificationChannel returns the logical channel name for approval requests.
func (c *Config) ApprovalNotificationChannel() string {
	if c != nil && strings.TrimSpace(c.Dispatcher.ApprovalChannel) != "" {
		return strings.TrimSpace(c.Dispatcher.ApprovalChannel)
	}
	if c != nil {
		if _, ok := c.Channels["approval"]; ok {
			return "approval"
		}
	}
	return c.DefaultNotificationChannel()
}

// SystemLogNotificationChannel returns the logical channel name for system/operational notices.
func (c *Config) SystemLogNotificationChannel() string {
	if c != nil && strings.TrimSpace(c.Dispatcher.SystemLogChannel) != "" {
		return strings.TrimSpace(c.Dispatcher.SystemLogChannel)
	}
	return c.DefaultNotificationChannel()
}

// UrgentNotificationChannel returns the logical channel name for urgent notifications when unspecified.
func (c *Config) UrgentNotificationChannel() string {
	if c != nil && strings.TrimSpace(c.Dispatcher.UrgentChannel) != "" {
		return strings.TrimSpace(c.Dispatcher.UrgentChannel)
	}
	if c != nil {
		all := c.AllLogicalChannels()
		if _, ok := all["urgent"]; ok {
			return "urgent"
		}
	}
	return c.DefaultNotificationChannel()
}

// ResolveChannelTargets resolves a logical channel name to concrete frontend targets when
// top-level `channels` are configured. Built-in aliases "default" and "urgent" fall back to
// dispatcher.default_channel / dispatcher.urgent_channel when not defined directly as keys.
func (c *Config) ResolveChannelTargets(logicalChannel, priority string) ([]ChannelTarget, bool) {
	if c == nil || len(c.Channels) == 0 {
		return nil, false
	}
	all := c.AllLogicalChannels()
	name := strings.TrimSpace(logicalChannel)
	if name == "" {
		if strings.EqualFold(strings.TrimSpace(priority), "urgent") {
			name = c.UrgentNotificationChannel()
		} else {
			name = c.DefaultNotificationChannel()
		}
	}
	if ch, ok := all[name]; ok {
		if targets := ch.ResolvedTargets(); len(targets) > 0 {
			return targets, true
		}
	}
	// Built-in aliases for legacy jobs / reminders emitting "default" or "urgent".
	switch strings.ToLower(name) {
	case "default":
		if alias := c.DefaultNotificationChannel(); alias != name {
			if ch, ok := all[alias]; ok {
				if targets := ch.ResolvedTargets(); len(targets) > 0 {
					return targets, true
				}
			}
		}
	case "urgent":
		if alias := c.UrgentNotificationChannel(); alias != name {
			if ch, ok := all[alias]; ok {
				if targets := ch.ResolvedTargets(); len(targets) > 0 {
					return targets, true
				}
			}
		}
	}
	return nil, false
}

// LookupLogicalChannel reverse-maps a (frontend, channelID) pair to its configured logical channel name.
func (c *Config) LookupLogicalChannel(frontend, channelID string) string {
	if c == nil {
		return ""
	}
	fe := strings.ToLower(strings.TrimSpace(frontend))
	cid := strings.TrimSpace(channelID)
	if fe == "" || cid == "" {
		return ""
	}
	if len(c.Channels) > 0 {
		names := make([]string, 0, len(c.Channels))
		for name := range c.Channels {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			for _, t := range c.Channels[name].ResolvedTargets() {
				if t.Frontend == fe && t.ChannelID == cid {
					return name
				}
			}
		}
	}
	return ""
}

// IsFrontendTargetChannel reports whether (frontend, channelID) is configured as any notification target.
func (c *Config) IsFrontendTargetChannel(frontend, channelID string) bool {
	return c.LookupLogicalChannel(frontend, channelID) != ""
}

// HasAnyFrontendChannel reports whether top-level `channels` defines at least one target for frontend.
func (c *Config) HasAnyFrontendChannel(frontend string) bool {
	if c == nil || len(c.Channels) == 0 {
		return false
	}
	fe := strings.ToLower(strings.TrimSpace(frontend))
	for _, ch := range c.Channels {
		for _, t := range ch.ResolvedTargets() {
			if t.Frontend == fe {
				return true
			}
		}
	}
	return false
}

// IsFrontendListenChannel reports whether top-level `channels` marks (frontend, channelID)
// with listen: true or always_respond: true.
func (c *Config) IsFrontendListenChannel(frontend, channelID string) bool {
	if c == nil || len(c.Channels) == 0 {
		return false
	}
	fe := strings.ToLower(strings.TrimSpace(frontend))
	cid := strings.TrimSpace(channelID)
	if fe == "" || cid == "" {
		return false
	}
	for _, ch := range c.Channels {
		if !ch.Listen && !ch.AlwaysRespond {
			continue
		}
		for _, t := range ch.ResolvedTargets() {
			if t.Frontend == fe && t.ChannelID == cid {
				return true
			}
		}
	}
	return false
}

// IsFrontendAlwaysRespondChannel reports whether top-level `channels` marks (frontend, channelID)
// with always_respond: true.
func (c *Config) IsFrontendAlwaysRespondChannel(frontend, channelID string) bool {
	if c == nil || len(c.Channels) == 0 {
		return false
	}
	fe := strings.ToLower(strings.TrimSpace(frontend))
	cid := strings.TrimSpace(channelID)
	if fe == "" || cid == "" {
		return false
	}
	for _, ch := range c.Channels {
		if !ch.AlwaysRespond {
			continue
		}
		for _, t := range ch.ResolvedTargets() {
			if t.Frontend == fe && t.ChannelID == cid {
				return true
			}
		}
	}
	return false
}
