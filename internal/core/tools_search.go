package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"roboluked/internal/db"
	"roboluked/internal/llm"
)

const maxSearchMessageContentRunes = 1000

func toolSearchMessages(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	if eng == nil || eng.DB() == nil {
		return nil, errors.New("core db is not configured")
	}

	query := strings.TrimSpace(stringArg(args, "query"))
	source := strings.ToLower(strings.TrimSpace(stringArg(args, "source")))
	if source != "" {
		switch source {
		case "discord", "traq", "web", "job", "reminder":
		default:
			return nil, fmt.Errorf("invalid source %q (must be discord, traq, web, job, or reminder)", source)
		}
	}
	channel := strings.TrimSpace(stringArg(args, "channel"))
	role := strings.ToLower(strings.TrimSpace(stringArg(args, "role")))
	if role != "" {
		switch role {
		case "user", "assistant", "job_notification":
		default:
			return nil, fmt.Errorf("invalid role %q (must be user, assistant, or job_notification)", role)
		}
	}

	sinceRaw := strings.TrimSpace(stringArg(args, "since"))
	untilRaw := strings.TrimSpace(stringArg(args, "until"))
	beforeID := int64(intArg(args, "before_id"))
	afterID := int64(intArg(args, "after_id"))
	aroundID := int64(intArg(args, "around_id"))
	limit := intArg(args, "limit")
	if beforeID < 0 || afterID < 0 || aroundID < 0 {
		return nil, errors.New("message ID cursors must be non-negative")
	}
	if limit < 0 {
		return nil, errors.New("limit must be non-negative")
	}

	var (
		res db.MessageSearchResult
		err error
	)
	if aroundID > 0 {
		if query != "" || role != "" || sinceRaw != "" || untilRaw != "" || beforeID > 0 || afterID > 0 {
			return nil, errors.New("around_id cannot be combined with query, role, since, until, before_id, or after_id")
		}
		res, err = eng.DB().ListMessagesAround(ctx, db.DefaultSessionID, aroundID, source, channel, limit)
		if err != nil {
			return nil, err
		}
	} else {
		now := eng.now()
		sincePtr, err := ParseTimeBound(sinceRaw, now, eng.loc, false)
		if err != nil {
			return nil, fmt.Errorf("invalid since %q: %w", sinceRaw, err)
		}
		untilPtr, err := ParseTimeBound(untilRaw, now, eng.loc, true)
		if err != nil {
			return nil, fmt.Errorf("invalid until %q: %w", untilRaw, err)
		}
		if sincePtr != nil && untilPtr != nil && sincePtr.After(*untilPtr) {
			return nil, errors.New("since must not be after until")
		}
		res, err = eng.DB().SearchMessages(ctx, db.MessageSearchFilter{
			SessionID: db.DefaultSessionID,
			Query:     query,
			Source:    source,
			Channel:   channel,
			Role:      role,
			Since:     sincePtr,
			Until:     untilPtr,
			BeforeID:  beforeID,
			AfterID:   afterID,
			Limit:     limit,
		})
		if err != nil {
			return nil, err
		}
	}

	items := make([]map[string]any, 0, len(res.Messages))
	for _, m := range res.Messages {
		entry := map[string]any{
			"id":         m.ID,
			"created_at": m.CreatedAt.In(eng.loc).Format(time.RFC3339),
			"role":       m.Role,
			"source":     m.Source,
			"content":    truncateRunes(m.Content, maxSearchMessageContentRunes),
		}
		if m.Channel != "" {
			entry["channel"] = m.Channel
		}
		if m.JobID != nil && *m.JobID != "" {
			entry["job_id"] = *m.JobID
		}
		items = append(items, entry)
	}

	out := map[string]any{
		"messages": items,
		"count":    len(items),
		"has_more": res.HasMore,
	}
	if len(res.Messages) > 0 {
		out["oldest_id"] = res.Messages[0].ID
		out["newest_id"] = res.Messages[len(res.Messages)-1].ID
	}
	return redactToolOutput(eng, out), nil
}

// ParseTimeBound parses a time bound in RFC3339, local datetime/date,
// or relative past duration (e.g. "6h", "24h", "7d", "2w") and returns UTC time.
func ParseTimeBound(raw string, now time.Time, loc *time.Location, isUpper bool) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if loc == nil {
		loc = time.UTC
	}

	if d, ok := parseRelativePastDuration(s); ok {
		t := now.Add(-d).UTC()
		return &t, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		if isUpper {
			t = t.AddDate(0, 0, 1).Add(-time.Microsecond)
		}
		u := t.UTC()
		return &u, nil
	}
	return nil, errors.New("use RFC3339, YYYY-MM-DD [HH:MM], or relative duration such as 6h, 24h, 7d")
}

func parseRelativePastDuration(raw string) (time.Duration, bool) {
	s := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "-")))
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, true
		}
		return 0, false
	}
	if strings.HasSuffix(s, "w") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "w"))
		if err == nil && n > 0 {
			return time.Duration(n) * 7 * 24 * time.Hour, true
		}
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err == nil && d > 0 {
		return d, true
	}
	return 0, false
}

var redirectClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// resolveRedirectURL resolves a URL of vertexaisearch.cloud.google.com to its final destination URL.
func resolveRedirectURL(ctx context.Context, rawURL string) string {
	if !strings.Contains(rawURL, "vertexaisearch.cloud.google.com/grounding-api-redirect/") {
		return rawURL
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return rawURL
	}

	resp, err := redirectClient.Do(req)
	if err != nil {
		return rawURL
	}
	defer resp.Body.Close()

	if loc := resp.Header.Get("Location"); loc != "" {
		if parsed, err := resp.Request.URL.Parse(loc); err == nil {
			return parsed.String()
		}
		return loc
	}
	return rawURL
}

func bindWebSearchTool(reg *ToolRegistry, eng *Engine, boundAgent *Agent) {
	reg.Register(llm.ToolDef{
		Name:        "web_search",
		Description: "Search the web using Google Search grounding (via the search model route) and return a concise summary with source URLs. Can be called multiple times regardless of model escalation.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Search query or question to look up on the web"},
			},
			"required": []string{"query"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		agent := boundAgent
		if agent == nil && eng != nil {
			agent = eng.Agent()
		}
		if agent == nil {
			return nil, errors.New("agent is not configured for web_search")
		}
		query := stringArg(args, "query")
		res, err := agent.SearchWeb(ctx, query)
		if err != nil {
			return nil, err
		}
		sources := make([]map[string]any, 0, len(res.Sources))
		var wg sync.WaitGroup
		for i, s := range res.Sources {
			wg.Go(func(){
				sources[i] = map[string]any{
					"title": s.Title,
					"url":   resolveRedirectURL(ctx, s.URL),
				}
			})
		}
		wg.Wait()
		return redactToolOutput(eng, map[string]any{
			"query":   res.Query,
			"profile": res.Profile,
			"model":   res.Model,
			"answer":  res.Answer,
			"sources": sources,
		}), nil
	})
}
