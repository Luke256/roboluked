package core

import (
	"encoding/json"
	"sort"
	"strings"

	"roboluked/internal/config"
)

const redactedPlaceholder = "[REDACTED]"

// redactToolOutput replaces any secret values from job_secrets.env found anywhere
// in a tool output map (including nested structs such as ScriptOutput or JobRun)
// with "[REDACTED]" before returning data to the LLM.
func redactToolOutput(eng *Engine, out map[string]any) map[string]any {
	if eng == nil || out == nil {
		return out
	}
	secretVals := loadSecretValuesForRedaction(eng.Config().Paths.JobSecretsFile)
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

func loadSecretValuesForRedaction(path string) []string {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	secrets, err := config.LoadJobSecrets(path)
	if err != nil || len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets))
	vals := make([]string, 0, len(secrets))
	for _, v := range secrets {
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		vals = append(vals, v)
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

func redactValue(v any, secrets []string) any {
	switch tv := v.(type) {
	case string:
		s := tv
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				s = strings.ReplaceAll(s, sec, redactedPlaceholder)
			}
		}
		return s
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
