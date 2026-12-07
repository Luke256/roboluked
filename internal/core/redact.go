package core

import (
	"encoding/json"
	"sort"
	"strings"

	"roboluked/internal/config"
)

const redactedPlaceholder = "[REDACTED]"

// redactToolOutput replaces any secret values (from job_secrets.env and injected Core secrets)
// found anywhere in a tool output map (including nested structs such as ScriptOutput or JobRun)
// with "[REDACTED]" before returning data to the LLM.
func redactToolOutput(eng *Engine, out map[string]any) map[string]any {
	if eng == nil || out == nil {
		return out
	}
	secretVals := eng.redactionSecrets()
	if len(secretVals) == 0 {
		return out
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return out
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return out
	}
	redacted, ok := redactValue(generic, secretVals).(map[string]any)
	if !ok {
		return out
	}
	return redacted
}

func extractCoreSecretValues(secrets config.CoreSecrets) []string {
	candidates := []string{
		secrets.DiscordBotToken,
		secrets.TraQBotAccessToken,
		secrets.LLMAPIKey,
		secrets.WebhookToken,
	}
	out := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		if v := strings.TrimSpace(raw); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func collectSecretValuesForRedaction(jobSecretsPath string, extra []string) []string {
	seen := make(map[string]struct{}, len(extra))
	var vals []string
	add := func(v string) {
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		vals = append(vals, v)
	}

	if strings.TrimSpace(jobSecretsPath) != "" {
		if secrets, err := config.LoadJobSecrets(jobSecretsPath); err == nil {
			for _, v := range secrets {
				add(v)
			}
		}
	}
	for _, v := range extra {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			add(trimmed)
		}
	}

	// Replace longer secrets first so shorter substrings do not partially mask longer ones.
	sort.Slice(vals, func(i, j int) bool {
		if len(vals[i]) != len(vals[j]) {
			return len(vals[i]) > len(vals[j])
		}
		return vals[i] < vals[j]
	})
	return vals
}

func redactStringWithSecrets(s string, secrets []string) string {
	if s == "" || len(secrets) == 0 {
		return s
	}
	out := s
	for _, sec := range secrets {
		if strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, redactedPlaceholder)
		}
	}
	return out
}

func redactValue(v any, secrets []string) any {
	switch tv := v.(type) {
	case string:
		return redactStringWithSecrets(tv, secrets)
	case []any:
		for i, item := range tv {
			tv[i] = redactValue(item, secrets)
		}
		return tv
	case map[string]any:
		for k, val := range tv {
			tv[k] = redactValue(val, secrets)
		}
		return tv
	default:
		return v
	}
}
