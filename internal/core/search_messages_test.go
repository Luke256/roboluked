package core

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"roboluked/internal/db"
)

func TestSearchMessagesTool(t *testing.T) {
	ctx := context.Background()
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, jst)
	clk := newFakeClock(now)
	eng, _ := newTestEngine(t, nil, WithClock(clk.Now))

	// Write a secret value to verify tool output redaction.
	if err := os.WriteFile(eng.Config().Paths.JobSecretsFile, []byte("TEST_TOKEN=super-secret-xyz\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}

	seed := []db.Message{
		{Role: "user", Source: "discord", Channel: "discord_main", Content: "先週の話題: カメラが欲しい", CreatedAt: now.Add(-5 * 24 * time.Hour).UTC()},
		{Role: "user", Source: "traq", Channel: "traq_playground", Content: "週末にRustでBot改良したい", CreatedAt: now.Add(-18 * time.Hour).UTC()},
		{Role: "user", Source: "discord", Channel: "discord_listen", Content: "メモ: 明日15時に歯医者", CreatedAt: now.Add(-4 * time.Hour).UTC()},
		{Role: "assistant", Source: "discord", Channel: "discord_main", Content: "トークン super-secret-xyz は隠されるべき", CreatedAt: now.Add(-2 * time.Hour).UTC()},
		{Role: "user", Source: "traq", Channel: "", Content: "昼ごはんラーメン食べたい", CreatedAt: now.Add(-1 * time.Hour).UTC()},
	}
	ids := make([]int64, len(seed))
	for i, m := range seed {
		id, err := eng.DB().InsertMessage(ctx, m)
		if err != nil {
			t.Fatalf("InsertMessage[%d]: %v", i, err)
		}
		ids[i] = id
	}

	reg := NewStandardToolRegistry(eng, nil, 0)

	// 1. Browse without query using relative 'since' and role filter.
	out, err := reg.Execute(ctx, "search_messages", map[string]any{
		"role":  "user",
		"since": "6h",
	})
	if err != nil {
		t.Fatalf("search_messages(since=6h): %v", err)
	}
	if got := intFromAny(t, out["count"]); got != 2 {
		t.Fatalf("count = %d, want 2 (out=%+v)", got, out)
	}
	msgs := messageMapsFromAny(t, out["messages"])
	if int64(intFromAny(t, msgs[0]["id"])) != ids[2] || int64(intFromAny(t, msgs[1]["id"])) != ids[4] {
		t.Fatalf("unexpected msgs: %+v", msgs)
	}

	// 2. Date-only since/until inclusive range (2026-12-05 in JST -> seed[1] at 2026-12-05 18:00 JST).
	out, err = reg.Execute(ctx, "search_messages", map[string]any{
		"since": "2026-12-05",
		"until": "2026-12-05",
	})
	if err != nil {
		t.Fatalf("search_messages(date range): %v", err)
	}
	if got := intFromAny(t, out["count"]); got != 1 {
		t.Fatalf("date range count = %d, want 1 (out=%+v)", got, out)
	}
	msgs = messageMapsFromAny(t, out["messages"])
	if !strings.Contains(msgs[0]["content"].(string), "Rust") {
		t.Fatalf("unexpected date range msg: %+v", msgs[0])
	}

	// 3. Relative day duration ('7d') + keyword query.
	out, err = reg.Execute(ctx, "search_messages", map[string]any{
		"query": "カメラ",
		"since": "7d",
	})
	if err != nil {
		t.Fatalf("search_messages(7d query): %v", err)
	}
	if got := intFromAny(t, out["count"]); got != 1 {
		t.Fatalf("7d query count = %d, want 1", got)
	}

	// 4. Secret redaction check.
	out, err = reg.Execute(ctx, "search_messages", map[string]any{
		"role": "assistant",
	})
	if err != nil {
		t.Fatalf("search_messages(assistant): %v", err)
	}
	msgs = messageMapsFromAny(t, out["messages"])
	if len(msgs) != 1 || strings.Contains(msgs[0]["content"].(string), "super-secret-xyz") || !strings.Contains(msgs[0]["content"].(string), redactedPlaceholder) {
		t.Fatalf("expected secret to be redacted, got: %+v", msgs)
	}

	// 5. around_id returns anchor + neighbors.
	out, err = reg.Execute(ctx, "search_messages", map[string]any{
		"around_id": ids[2],
		"limit":     3,
	})
	if err != nil {
		t.Fatalf("search_messages(around_id): %v", err)
	}
	msgs = messageMapsFromAny(t, out["messages"])
	if len(msgs) != 3 || int64(intFromAny(t, msgs[0]["id"])) != ids[1] || int64(intFromAny(t, msgs[1]["id"])) != ids[2] || int64(intFromAny(t, msgs[2]["id"])) != ids[3] {
		t.Fatalf("unexpected around_id msgs: %+v", msgs)
	}

	// 6. Validation errors.
	if _, err := reg.Execute(ctx, "search_messages", map[string]any{"source": "slack"}); err == nil {
		t.Fatal("expected error for invalid source")
	}
	if _, err := reg.Execute(ctx, "search_messages", map[string]any{"role": "system"}); err == nil {
		t.Fatal("expected error for invalid role")
	}
	if _, err := reg.Execute(ctx, "search_messages", map[string]any{"since": "2026-12-06", "until": "2026-12-05"}); err == nil {
		t.Fatal("expected error when since > until")
	}
	if _, err := reg.Execute(ctx, "search_messages", map[string]any{"around_id": ids[2], "query": "test"}); err == nil {
		t.Fatal("expected error when around_id is combined with query")
	}
}

func intFromAny(t *testing.T, v any) int {
	t.Helper()
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		t.Fatalf("expected numeric value, got %T (%v)", v, v)
		return 0
	}
}

func messageMapsFromAny(t *testing.T, v any) []map[string]any {
	t.Helper()
	switch list := v.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("expected map[string]any element, got %T", item)
			}
			out = append(out, m)
		}
		return out
	default:
		t.Fatalf("expected message slice, got %T", v)
		return nil
	}
}
