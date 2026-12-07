package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"roboluked/internal/config"
)

func TestCoreSecretsRedactionAcrossSurfaces(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	if err := os.WriteFile(cfg.Paths.JobSecretsFile, []byte("JOB_KEY=job-secret-val\n"), 0o600); err != nil {
		t.Fatalf("write job_secrets.env: %v", err)
	}

	secrets := config.CoreSecrets{
		DiscordBotToken:    "discord-super-token-1234",
		TraQBotAccessToken: "traq-token-5678",
		LLMAPIKey:          "AIzaSy-core-gemini-key",
		WebhookToken:       "wh12", // short non-empty token must also be redacted
	}
	eng, _ := newTestEngine(t, cfg, WithCoreSecrets(secrets))

	// 1. RedactString covers both job_secrets.env and all CoreSecrets.
	raw := "d=discord-super-token-1234 t=traq-token-5678 l=AIzaSy-core-gemini-key w=wh12 j=job-secret-val"
	got := eng.RedactString(raw)
	want := "d=[REDACTED] t=[REDACTED] l=[REDACTED] w=[REDACTED] j=[REDACTED]"
	if got != want {
		t.Fatalf("RedactString = %q, want %q", got, want)
	}

	// 2. RedactAny and redactToolOutput redact nested structures.
	nested := map[string]any{
		"stdout": "key=AIzaSy-core-gemini-key",
		"items":  []any{"tok=discord-super-token-1234", "wh=wh12"},
	}
	redactedMap := redactToolOutput(eng, nested)
	if redactedMap["stdout"] != "key=[REDACTED]" {
		t.Fatalf("redactToolOutput stdout = %v", redactedMap["stdout"])
	}
	items := redactedMap["items"].([]any)
	if items[0] != "tok=[REDACTED]" || items[1] != "wh=[REDACTED]" {
		t.Fatalf("redactToolOutput items = %v", items)
	}

	// 3. Approval script preview & InspectJobFiles redact CoreSecrets.
	script := "print('AIzaSy-core-gemini-key and job-secret-val')\n"
	meta := JobMeta{ID: "leak_check", Name: "leak_check", Status: JobStatusDraft}
	if err := eng.Jobs().SaveDraft("leak_check", &meta, &script); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	ap, err := eng.Jobs().CreateApprovalRequest(ctx, "leak_check", "test", "{}")
	if err != nil {
		t.Fatalf("CreateApprovalRequest: %v", err)
	}
	cs := ExtractDraftChangeSummary(ap.PayloadJSON)
	if cs == nil {
		t.Fatal("expected change summary")
	}
	if strings.Contains(cs.ScriptPreview, "AIzaSy-core-gemini-key") || strings.Contains(cs.ScriptPreview, "job-secret-val") {
		t.Fatalf("approval preview leaked secret: %q", cs.ScriptPreview)
	}

	// InspectJobFiles also redacts last_run.log.
	jobDir, _ := eng.Jobs().JobDir("leak_check")
	if err := os.WriteFile(filepath.Join(jobDir, "meta.json"), []byte(`{"id":"leak_check","status":"active"}`), 0o600); err != nil {
		t.Fatalf("write meta.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "last_run.log"), []byte("err: traq-token-5678"), 0o600); err != nil {
		t.Fatalf("write last_run.log: %v", err)
	}
	snap, err := eng.InspectJobFiles("leak_check")
	if err != nil {
		t.Fatalf("InspectJobFiles: %v", err)
	}
	if strings.Contains(snap.LastRunLog, "traq-token-5678") {
		t.Fatalf("InspectJobFiles leaked traq token: %q", snap.LastRunLog)
	}
}

func TestRedactPrefersLongerSecretAndIgnoresWhitespaceOnly(t *testing.T) {
	secrets := collectSecretValuesForRedaction("", []string{"   ", "tok", "tok_longer_secret"})
	got := redactStringWithSecrets("val=tok_longer_secret and tok", secrets)
	want := "val=[REDACTED] and [REDACTED]"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
