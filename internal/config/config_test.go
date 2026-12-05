package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadConfigAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	yamlContent := `
timezone: "Asia/Tokyo"

paths:
  data_dir: "./custom-data"
  jobs_dir: "./custom-jobs"
  uv_cache_dir: "./custom-cache"
  job_secrets_file: "./custom-data/job_secrets.env"

llm:
  daily_call_limit: 50
  agent_max_steps_chat: 15
  agent_max_steps_auto: 3
  models:
    fast:
      provider: "gemini"
      model: "gemini-3.5-flash-lite"
    strong:
      provider: "gemini"
      model: "gemini-3.8-flash"
  routes:
    auto_job: "strong"
    escalate: "strong"

bot:
  names: ["相棒", "ルーク"]
  history_limit: 20
  history_max_age_hours: 12

dispatcher:
  quiet_hours:
    enabled: true
    start: "22:30"
    end: "06:30"
  casual_cooldown_minutes: 90
  casual_daily_limit: 4

discord:
  enabled: true
  allowed_user_ids: ["user-1", "user-2"]
  allowed_channel_ids: ["111111"]
  always_respond_channel_ids: ["333333"]
  notification_channels:
    default: "111111"
    urgent: "222222"

webhook:
  enabled: true
  listen_addr: ":9090"
  event_debounce_seconds: 30

runner:
  default_timeout_seconds: 45
  max_output_bytes: 524288
  min_next_run_seconds: 30
  fallback_retry_minutes: 15
  max_event_depth: 5
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Timezone != "Asia/Tokyo" {
		t.Errorf("Timezone = %q, want Asia/Tokyo", cfg.Timezone)
	}
	if cfg.Paths.DataDir != "./custom-data" {
		t.Errorf("Paths.DataDir = %q", cfg.Paths.DataDir)
	}
	if cfg.LLM.DailyCallLimit != 50 || cfg.LLM.AgentMaxStepsChat != 15 || cfg.LLM.AgentMaxStepsAuto != 3 {
		t.Errorf("LLM limits = %+v", cfg.LLM)
	}
	if cfg.LLM.Models["fast"].Provider != "gemini" || cfg.LLM.Models["fast"].Model != "gemini-3.5-flash-lite" {
		t.Errorf("LLM.Models[fast] = %+v", cfg.LLM.Models["fast"])
	}
	if cfg.LLM.Models["strong"].Model != "gemini-3.8-flash" {
		t.Errorf("LLM.Models[strong] = %+v", cfg.LLM.Models["strong"])
	}
	if cfg.LLM.RouteProfile("chat") != "fast" || cfg.LLM.RouteProfile("ambient_chat") != "fast" || cfg.LLM.RouteProfile("llm_wrap") != "fast" {
		t.Errorf("expected unspecified routes to default to fast, got %+v", cfg.LLM.Routes)
	}
	if cfg.LLM.RouteProfile("auto_job") != "strong" || cfg.LLM.RouteProfile("escalate") != "strong" {
		t.Errorf("expected auto_job and escalate routes to be strong, got %+v", cfg.LLM.Routes)
	}
	if !reflect.DeepEqual(cfg.Bot.Names, []string{"相棒", "ルーク"}) {
		t.Errorf("Bot.Names = %v", cfg.Bot.Names)
	}
	if cfg.Discord.NotificationChannels["urgent"] != "222222" {
		t.Errorf("Discord.NotificationChannels = %v", cfg.Discord.NotificationChannels)
	}
	if !reflect.DeepEqual(cfg.Discord.AllowedUserIDs, []string{"user-1", "user-2"}) {
		t.Errorf("Discord.AllowedUserIDs = %v", cfg.Discord.AllowedUserIDs)
	}
	if !reflect.DeepEqual(cfg.Discord.AllowedChannelIDs, []string{"111111"}) {
		t.Errorf("Discord.AllowedChannelIDs = %v", cfg.Discord.AllowedChannelIDs)
	}
	if !reflect.DeepEqual(cfg.Discord.AlwaysRespondChannelIDs, []string{"333333"}) {
		t.Errorf("Discord.AlwaysRespondChannelIDs = %v", cfg.Discord.AlwaysRespondChannelIDs)
	}
	if cfg.Runner.MaxOutputBytes != 524288 || cfg.Runner.MaxEventDepth != 5 {
		t.Errorf("Runner = %+v", cfg.Runner)
	}
}

func TestLoadConfigPartialUsesDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("timezone: \"UTC\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Timezone != "UTC" {
		t.Errorf("Timezone = %q, want UTC", cfg.Timezone)
	}
	if cfg.Runner.DefaultTimeoutSeconds != 60 {
		t.Errorf("DefaultTimeoutSeconds = %d, want 60", cfg.Runner.DefaultTimeoutSeconds)
	}
	if cfg.Runner.MaxOutputBytes != 1048576 {
		t.Errorf("MaxOutputBytes = %d, want 1048576", cfg.Runner.MaxOutputBytes)
	}
	if cfg.Attachments.MaxFileSizeBytes != 25<<20 || cfg.Attachments.TTLHours != 24 || cfg.Attachments.MaxCachedFiles != 20 || cfg.Attachments.ReadMaxChars != 8000 {
		t.Errorf("unexpected default Attachments = %+v", cfg.Attachments)
	}
	if got, want := cfg.AttachmentsDir(), filepath.Join(cfg.Paths.DataDir, "attachments"); got != want {
		t.Errorf("AttachmentsDir() = %q, want %q", got, want)
	}
}

func TestLoadConfigLegacyDiscordChannelsFallback(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "legacy.yaml")
	yamlContent := `
discord:
  enabled: true
  channels:
    default: "legacy-111"
    urgent: "legacy-222"
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Discord.NotificationChannels["default"] != "legacy-111" || cfg.Discord.NotificationChannels["urgent"] != "legacy-222" {
		t.Fatalf("legacy channels fallback failed: %+v", cfg.Discord.NotificationChannels)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bad.yaml")

	cases := []struct {
		name string
		yaml string
	}{
		{name: "bad timezone", yaml: `timezone: "Not/A_Zone"`},
		{name: "bad quiet hours", yaml: "dispatcher:\n  quiet_hours:\n    enabled: true\n    start: \"25:99\"\n    end: \"07:00\"\n"},
		{name: "non-positive timeout", yaml: "runner:\n  default_timeout_seconds: 0\n"},
		{name: "non-positive attachment max size", yaml: "attachments:\n  max_file_size_bytes: 0\n"},
		{name: "non-positive attachment ttl", yaml: "attachments:\n  ttl_hours: 0\n"},
		{name: "missing fast default profile", yaml: "llm:\n  models:\n    strong:\n      provider: \"gemini\"\n      model: \"gemini-3.8-flash\"\n"},
		{name: "unknown route profile", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n  routes:\n    auto_job: \"missing\"\n"},
		{name: "unknown escalate profile", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n  routes:\n    escalate: \"missing\"\n"},
		{name: "empty model name", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"\"\n"},
		{name: "non-positive chat max steps", yaml: "llm:\n  agent_max_steps_chat: 0\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(cfgPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := Load(cfgPath); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadCoreSecrets(t *testing.T) {
	t.Setenv("DISCORD_BOT_TOKEN", "disc-token")
	t.Setenv("LLM_API_KEY", "llm-key")
	t.Setenv("WEBHOOK_TOKEN", "wh-token")

	s := LoadCoreSecrets()
	if s.DiscordBotToken != "disc-token" || s.LLMAPIKey != "llm-key" || s.WebhookToken != "wh-token" {
		t.Fatalf("unexpected CoreSecrets: %+v", s)
	}
}

func TestLoadJobSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job_secrets.env")
	content := `
# Comment line
WEATHER_API_KEY=abc123
export QUOTED_DOUBLE="hello\nworld"
QUOTED_SINGLE='raw\nvalue'
INLINE_COMMENT=secret_val # trailing comment
EMPTY_VAL=
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := LoadJobSecrets(path)
	if err != nil {
		t.Fatalf("LoadJobSecrets error: %v", err)
	}

	want := map[string]string{
		"WEATHER_API_KEY": "abc123",
		"QUOTED_DOUBLE":   "hello\nworld",
		"QUOTED_SINGLE":   `raw\nvalue`,
		"INLINE_COMMENT":  "secret_val",
		"EMPTY_VAL":       "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	keys, err := ListJobSecretKeys(path)
	if err != nil {
		t.Fatalf("ListJobSecretKeys error: %v", err)
	}
	wantKeys := []string{"EMPTY_VAL", "INLINE_COMMENT", "QUOTED_DOUBLE", "QUOTED_SINGLE", "WEATHER_API_KEY"}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("keys = %v, want %v", keys, wantKeys)
	}

	missingKeys, err := ListJobSecretKeys(filepath.Join(dir, "missing.env"))
	if err != nil {
		t.Fatalf("ListJobSecretKeys(missing) error: %v", err)
	}
	if len(missingKeys) != 0 {
		t.Fatalf("expected empty keys for missing file, got %v", missingKeys)
	}
}
