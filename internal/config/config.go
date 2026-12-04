package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

// Config holds non-secret Core configuration loaded from config.yaml.
type Config struct {
	Timezone    string            `yaml:"timezone"`
	Paths       PathsConfig       `yaml:"paths"`
	LLM         LLMConfig         `yaml:"llm"`
	Bot         BotConfig         `yaml:"bot"`
	Dispatcher  DispatcherConfig  `yaml:"dispatcher"`
	Discord     DiscordConfig     `yaml:"discord"`
	Webhook     WebhookConfig     `yaml:"webhook"`
	Runner      RunnerConfig      `yaml:"runner"`
	Attachments AttachmentsConfig `yaml:"attachments"`
	AgentTrace  AgentTraceConfig  `yaml:"agent_trace"`
}

type PathsConfig struct {
	DataDir        string `yaml:"data_dir"`
	JobsDir        string `yaml:"jobs_dir"`
	ToolsDir       string `yaml:"tools_dir"`
	UVCacheDir     string `yaml:"uv_cache_dir"`
	JobSecretsFile string `yaml:"job_secrets_file"`
}

type LLMConfig struct {
	Provider          string `yaml:"provider"`
	Model             string `yaml:"model"`
	DailyCallLimit    int    `yaml:"daily_call_limit"`
	AgentMaxStepsAuto int    `yaml:"agent_max_steps_auto"`
}

type BotConfig struct {
	Names              []string `yaml:"names"`
	HistoryLimit       int      `yaml:"history_limit"`
	HistoryMaxAgeHours int      `yaml:"history_max_age_hours"`
}

type DispatcherConfig struct {
	QuietHours            QuietHoursConfig `yaml:"quiet_hours"`
	CasualCooldownMinutes int              `yaml:"casual_cooldown_minutes"`
	CasualDailyLimit      int              `yaml:"casual_daily_limit"`
}

type QuietHoursConfig struct {
	Enabled bool   `yaml:"enabled"`
	Start   string `yaml:"start"`
	End     string `yaml:"end"`
}

type DiscordConfig struct {
	Enabled                 bool              `yaml:"enabled"`
	NotificationChannels    map[string]string `yaml:"notification_channels"`
	AllowedUserIDs          []string          `yaml:"allowed_user_ids"`
	AllowedChannelIDs       []string          `yaml:"allowed_channel_ids"`
	AlwaysRespondChannelIDs []string          `yaml:"always_respond_channel_ids"`
}

// UnmarshalYAML loads DiscordConfig, falling back to the legacy "channels" key
// when "notification_channels" is not specified.
func (d *DiscordConfig) UnmarshalYAML(value *yaml.Node) error {
	type rawDiscordConfig struct {
		Enabled                 bool              `yaml:"enabled"`
		NotificationChannels    map[string]string `yaml:"notification_channels"`
		LegacyChannels          map[string]string `yaml:"channels"`
		AllowedUserIDs          []string          `yaml:"allowed_user_ids"`
		AllowedChannelIDs       []string          `yaml:"allowed_channel_ids"`
		AlwaysRespondChannelIDs []string          `yaml:"always_respond_channel_ids"`
	}
	var raw rawDiscordConfig
	if err := value.Decode(&raw); err != nil {
		return err
	}
	d.Enabled = raw.Enabled
	d.AllowedUserIDs = raw.AllowedUserIDs
	d.AllowedChannelIDs = raw.AllowedChannelIDs
	d.AlwaysRespondChannelIDs = raw.AlwaysRespondChannelIDs
	if len(raw.NotificationChannels) > 0 {
		d.NotificationChannels = raw.NotificationChannels
	} else if len(raw.LegacyChannels) > 0 {
		d.NotificationChannels = raw.LegacyChannels
	} else {
		d.NotificationChannels = map[string]string{}
	}
	return nil
}

type WebhookConfig struct {
	Enabled              bool   `yaml:"enabled"`
	ListenAddr           string `yaml:"listen_addr"`
	EventDebounceSeconds int    `yaml:"event_debounce_seconds"`
}

type RunnerConfig struct {
	DefaultTimeoutSeconds int `yaml:"default_timeout_seconds"`
	MaxOutputBytes        int `yaml:"max_output_bytes"`
	MinNextRunSeconds     int `yaml:"min_next_run_seconds"`
	FallbackRetryMinutes  int `yaml:"fallback_retry_minutes"`
	MaxEventDepth         int `yaml:"max_event_depth"`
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
	DiscordBotToken string
	LLMAPIKey       string
	WebhookToken    string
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
			Provider:          "gemini",
			Model:             "gemini-2.5-flash",
			DailyCallLimit:    100,
			AgentMaxStepsAuto: 5,
		},
		Bot: BotConfig{
			Names:              []string{"相棒", "アシスタント"},
			HistoryLimit:       30,
			HistoryMaxAgeHours: 24,
		},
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
			Enabled:              false,
			NotificationChannels: map[string]string{},
		},
		Webhook: WebhookConfig{
			Enabled:              false,
			ListenAddr:           ":8080",
			EventDebounceSeconds: 60,
		},
		Runner: RunnerConfig{
			DefaultTimeoutSeconds: 60,
			MaxOutputBytes:        1048576, // 1MB
			MinNextRunSeconds:     60,
			FallbackRetryMinutes:  60,
			MaxEventDepth:         3,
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
	if cfg.Discord.NotificationChannels == nil {
		cfg.Discord.NotificationChannels = map[string]string{}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}

// LoadCoreSecrets reads Core-only secrets from environment variables.
func LoadCoreSecrets() CoreSecrets {
	return CoreSecrets{
		DiscordBotToken: os.Getenv("DISCORD_BOT_TOKEN"),
		LLMAPIKey:       os.Getenv("LLM_API_KEY"),
		WebhookToken:    os.Getenv("WEBHOOK_TOKEN"),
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
	if c.LLM.DailyCallLimit < 0 {
		return errors.New("llm.daily_call_limit must be non-negative")
	}
	if c.LLM.AgentMaxStepsAuto <= 0 {
		return errors.New("llm.agent_max_steps_auto must be positive")
	}
	if c.Bot.HistoryLimit <= 0 {
		return errors.New("bot.history_limit must be positive")
	}
	if c.Bot.HistoryMaxAgeHours <= 0 {
		return errors.New("bot.history_max_age_hours must be positive")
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

// EnsureDirs creates runtime directories (data_dir, jobs_dir, tools_dir, uv_cache_dir, attachments_dir) if missing.
func (c *Config) EnsureDirs() error {
	for _, dir := range []string{c.Paths.DataDir, c.Paths.JobsDir, c.ToolsDir(), c.Paths.UVCacheDir, c.AttachmentsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create dir %q: %w", dir, err)
		}
	}
	return nil
}
