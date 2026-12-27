package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"roboluked/internal/db"
)

// ChannelContextMessage represents a recent short-term cached message observed in a
// channel (including third-party users and other bots such as Markov). It is kept in a
// bounded TTL cache separate from the long-term messages timeline.
type ChannelContextMessage struct {
	Source       string
	Channel      string
	AuthorName   string
	IsThirdParty bool
	IsBot        bool
	Content      string
	CreatedAt    time.Time
}

// TurnCallbacks allows a frontend (e.g. Discord, Web UI) to receive mid-turn
// feedback signals from Core while a chat turn or long-running command executes.
// Callbacks are optional; Core only invokes them once substantive work begins
// (not for immediate replies, react_message, or stay_silent turns).
type TurnCallbacks struct {
	OnWorking        func()
	OnInterimMessage func(text string)
}

type turnCallbacksKey struct{}

// TurnOrigin identifies which frontend and logical channel originated the current chat turn.
type TurnOrigin struct {
	Source  string // e.g. "discord", "traq"
	Channel string // logical channel name if known (e.g. "discord_main", "traq_times")
}

type turnOriginKey struct{}

// WithTurnOrigin annotates ctx with the originating frontend and logical channel.
func WithTurnOrigin(ctx context.Context, origin TurnOrigin) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	origin.Source = strings.TrimSpace(origin.Source)
	origin.Channel = strings.TrimSpace(origin.Channel)
	if origin.Source == "" && origin.Channel == "" {
		return ctx
	}
	return context.WithValue(ctx, turnOriginKey{}, origin)
}

// TurnOriginFromContext extracts TurnOrigin from ctx.
func TurnOriginFromContext(ctx context.Context) TurnOrigin {
	if ctx == nil {
		return TurnOrigin{}
	}
	if o, ok := ctx.Value(turnOriginKey{}).(TurnOrigin); ok {
		return o
	}
	return TurnOrigin{}
}

// WithTurnCallbacks annotates ctx with per-turn frontend callbacks.
func WithTurnCallbacks(ctx context.Context, cb TurnCallbacks) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if cb.OnWorking == nil && cb.OnInterimMessage == nil {
		return ctx
	}
	return context.WithValue(ctx, turnCallbacksKey{}, cb)
}

func turnCallbacksFromContext(ctx context.Context) TurnCallbacks {
	if ctx == nil {
		return TurnCallbacks{}
	}
	if cb, ok := ctx.Value(turnCallbacksKey{}).(TurnCallbacks); ok {
		return cb
	}
	return TurnCallbacks{}
}

func (c TurnCallbacks) notifyWorking() {
	if c.OnWorking != nil {
		c.OnWorking()
	}
}

func (c TurnCallbacks) sendInterim(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || c.OnInterimMessage == nil {
		return false
	}
	c.OnInterimMessage(text)
	return true
}

// IncomingMessage represents a chat message sent from a frontend (e.g., Discord, traQ, or Web UI).
type IncomingMessage struct {
	Source           string // "discord", "traq", "web", etc.
	Channel          string // optional logical channel name (e.g. "discord_main", "traq_times")
	Content          string
	Attachments      []IncomingAttachment
	Addressed        bool // true if explicitly mentioned or matched bot.names
	AlwaysRespond    bool // true in channels where unaddressed messages are still evaluated by Agent
	ChannelContext   []ChannelContextMessage
	OnWorking        func()            // optional: called when Core enters substantive/long work
	OnInterimMessage func(text string) // optional: called to deliver a mid-turn notice to the user
}

// IsCommand reports whether text looks like a leading slash command (e.g. "/jobs", "/help").
// Paths containing additional slashes in the first token (e.g. "/var/log/syslog") are not treated as commands.
func IsCommand(text string) bool {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false
	}
	cmd := fields[0]
	return len(cmd) > 1 && !strings.Contains(cmd[1:], "/")
}

// MatchesBotName reports whether content contains any configured bot name (case-insensitive).
func MatchesBotName(content string, names []string) bool {
	lower := strings.ToLower(content)
	for _, name := range names {
		n := strings.TrimSpace(name)
		if n == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(n)) {
			return true
		}
	}
	return false
}

// HandleCommand processes built-in fixed commands directly in Core without invoking any LLM:
//   - /jobs
//   - /pause <id>
//   - /resume <id>
//   - /archive <id>
//   - /delete <id>
//   - /rollback <id>
//   - /run <id>
//   - /tools
//   - /tool <disable|enable|rollback|delete> <id>
//   - /stores
//   - /store delete <name>
//   - /reminders
//   - /reminder cancel <id>
func (e *Engine) HandleCommand(ctx context.Context, text string) (bool, string, error) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return false, "", nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false, "", nil
	}

	switch strings.ToLower(fields[0]) {
	case "/jobs":
		jobs, err := e.jobs.ListJobs()
		if err != nil {
			return true, "", err
		}
		if len(jobs) == 0 {
			return true, "登録されているジョブはありません。", nil
		}
		var b strings.Builder
		b.WriteString("登録ジョブ一覧:\n")
		for _, j := range jobs {
			fmt.Fprintf(&b, "- `%s` (%s) [%s]", j.ID, jobDisplayName(j), j.Status)
			if tr := FormatTriggersSummary(j.Triggers); tr != "" {
				fmt.Fprintf(&b, " triggers=%s", tr)
			}
			if st := FormatStoreAccessesSummary(j.Stores); st != "" {
				fmt.Fprintf(&b, " stores=[%s]", st)
			}
			if len(j.AllowedTools) > 0 {
				fmt.Fprintf(&b, " tools=[%s]", strings.Join(j.AllowedTools, ","))
			}
			if len(j.AllowedEvents) > 0 {
				fmt.Fprintf(&b, " events=[%s]", strings.Join(j.AllowedEvents, ","))
			}
			if len(j.AllowedChannels) > 0 {
				fmt.Fprintf(&b, " channels=[%s]", strings.Join(j.AllowedChannels, ","))
			}
			if j.ModelProfile != "" {
				fmt.Fprintf(&b, " model=%s", j.ModelProfile)
			}
			if j.State.ConsecutiveFailures > 0 {
				fmt.Fprintf(&b, " failures=%d", j.State.ConsecutiveFailures)
			}
			if j.State.NextRunAt != nil {
				fmt.Fprintf(&b, " next=%s", j.State.NextRunAt.In(e.loc).Format("01/02 15:04"))
			}
			b.WriteByte('\n')
		}
		return true, strings.TrimSpace(b.String()), nil

	case "/pause":
		if len(fields) < 2 {
			return true, "使い方: `/pause <job_id>`", nil
		}
		meta, err := e.PauseJob(fields[1])
		if err != nil {
			return true, fmt.Sprintf("ジョブ `%s` の一時停止に失敗しました: %v", fields[1], err), nil
		}
		return true, fmt.Sprintf("ジョブ `%s` (%s) を一時停止しました。", meta.ID, jobDisplayName(meta)), nil

	case "/resume":
		if len(fields) < 2 {
			return true, "使い方: `/resume <job_id>`", nil
		}
		meta, err := e.ResumeJob(fields[1])
		if err != nil {
			return true, fmt.Sprintf("ジョブ `%s` の再開に失敗しました: %v", fields[1], err), nil
		}
		return true, fmt.Sprintf("ジョブ `%s` (%s) を再開しました。", meta.ID, jobDisplayName(meta)), nil

	case "/archive":
		if len(fields) < 2 {
			return true, "使い方: `/archive <job_id>`", nil
		}
		meta, err := e.ArchiveJob(fields[1])
		if err != nil {
			return true, fmt.Sprintf("ジョブ `%s` のアーカイブに失敗しました: %v", fields[1], err), nil
		}
		return true, fmt.Sprintf("ジョブ `%s` (%s) をアーカイブしました。", meta.ID, jobDisplayName(meta)), nil

	case "/delete":
		if len(fields) < 2 {
			return true, "使い方: `/delete <job_id>`", nil
		}
		if err := e.DeleteJob(ctx, fields[1], "command:/delete"); err != nil {
			return true, fmt.Sprintf("ジョブ `%s` の削除に失敗しました: %v", fields[1], err), nil
		}
		return true, fmt.Sprintf("ジョブ `%s` を削除しました。", fields[1]), nil

	case "/rollback":
		if len(fields) < 2 {
			return true, "使い方: `/rollback <job_id>`", nil
		}
		meta, err := e.RollbackJob(fields[1])
		if err != nil {
			return true, fmt.Sprintf("ジョブ `%s` のロールバックに失敗しました: %v", fields[1], err), nil
		}
		return true, fmt.Sprintf("ジョブ `%s` (%s) を直前のバックアップへロールバックしました。", meta.ID, jobDisplayName(meta)), nil

	case "/run":
		if len(fields) < 2 {
			return true, "使い方: `/run <job_id>`", nil
		}
		turnCallbacksFromContext(ctx).notifyWorking()
		res, err := e.RunJobNow(ctx, fields[1])
		if err != nil {
			return true, fmt.Sprintf("ジョブ `%s` の実行に失敗しました (exit=%d): %v", fields[1], res.ExitCode, err), nil
		}
		note := ""
		if res.Output != nil && !res.Output.Notify {
			note = " [notify=false]"
		}
		msg := ""
		if res.Output != nil && res.Output.Message != "" {
			msg = " / " + res.Output.Message
		}
		return true, fmt.Sprintf("ジョブ `%s` を実行しました (%dms)%s%s", fields[1], res.Duration.Milliseconds(), note, msg), nil

	case "/tools":
		tools, err := e.customTools.ListTools()
		if err != nil {
			return true, "", err
		}
		if len(tools) == 0 {
			return true, "登録されているカスタムツールはありません。", nil
		}
		var b strings.Builder
		b.WriteString("登録カスタムツール一覧:\n")
		for _, t := range tools {
			fmt.Fprintf(&b, "- `%s` (%s) [%s]", t.ID, toolDisplayName(t), t.Status)
			if t.AcceptsAttachments {
				b.WriteString(" attachments=on")
			}
			if st := FormatStoreAccessesSummary(t.Stores); st != "" {
				fmt.Fprintf(&b, " stores=[%s]", st)
			}
			if len(t.EnvKeys) > 0 {
				fmt.Fprintf(&b, " env=[%s]", strings.Join(t.EnvKeys, ","))
			}
			if len(t.AllowedEvents) > 0 {
				fmt.Fprintf(&b, " events=[%s]", strings.Join(t.AllowedEvents, ","))
			}
			if desc := strings.TrimSpace(t.Description); desc != "" {
				fmt.Fprintf(&b, " — %s", truncateRunes(desc, 80))
			}
			b.WriteByte('\n')
		}
		return true, strings.TrimSpace(b.String()), nil

	case "/tool":
		if len(fields) < 3 {
			return true, "使い方: `/tool <disable|enable|rollback|delete> <tool_id>`", nil
		}
		subcmd := strings.ToLower(fields[1])
		toolID := fields[2]
		switch subcmd {
		case "disable":
			meta, err := e.DisableTool(toolID)
			if err != nil {
				return true, fmt.Sprintf("ツール `%s` の無効化に失敗しました: %v", toolID, err), nil
			}
			return true, fmt.Sprintf("ツール `%s` (%s) を無効化しました。", meta.ID, toolDisplayName(meta)), nil
		case "enable":
			meta, err := e.EnableTool(toolID)
			if err != nil {
				return true, fmt.Sprintf("ツール `%s` の有効化に失敗しました: %v", toolID, err), nil
			}
			return true, fmt.Sprintf("ツール `%s` (%s) を有効化しました。", meta.ID, toolDisplayName(meta)), nil
		case "rollback":
			meta, err := e.RollbackTool(toolID)
			if err != nil {
				return true, fmt.Sprintf("ツール `%s` のロールバックに失敗しました: %v", toolID, err), nil
			}
			return true, fmt.Sprintf("ツール `%s` (%s) を直前のバックアップへロールバックしました。", meta.ID, toolDisplayName(meta)), nil
		case "delete":
			if err := e.DeleteTool(ctx, toolID, "command:/tool delete"); err != nil {
				return true, fmt.Sprintf("ツール `%s` の削除に失敗しました: %v", toolID, err), nil
			}
			return true, fmt.Sprintf("ツール `%s` を削除しました。", toolID), nil
		default:
			return true, "使い方: `/tool <disable|enable|rollback|delete> <tool_id>`", nil
		}

	case "/stores":
		if e.stores == nil {
			return true, "データストア管理が有効ではありません。", nil
		}
		items, err := e.stores.ListStores(ctx)
		if err != nil {
			return true, "", err
		}
		if len(items) == 0 {
			return true, "登録されているデータストアはありません。", nil
		}
		var b strings.Builder
		b.WriteString("データストア一覧:\n")
		for _, s := range items {
			fmt.Fprintf(&b, "- `%s`", s.Name)
			if !s.Exists {
				b.WriteString(" [未初期化]")
			} else {
				fmt.Fprintf(&b, " (%d tables, %s)", s.TableCount, formatBytesSimple(s.SizeBytes))
			}
			if len(s.ReferencedBy) > 0 {
				refs := make([]string, 0, len(s.ReferencedBy))
				for _, r := range s.ReferencedBy {
					refs = append(refs, fmt.Sprintf("%s:%s(%s)", r.Kind, r.ID, r.Mode))
				}
				fmt.Fprintf(&b, " refs=[%s]", strings.Join(refs, ", "))
			}
			if desc := strings.TrimSpace(s.Description); desc != "" {
				fmt.Fprintf(&b, " — %s", truncateRunes(desc, 60))
			}
			b.WriteByte('\n')
		}
		return true, strings.TrimSpace(b.String()), nil

	case "/store":
		if len(fields) < 3 || strings.ToLower(fields[1]) != "delete" {
			return true, "使い方: `/store delete <name>`", nil
		}
		if e.stores == nil {
			return true, "データストア管理が有効ではありません。", nil
		}
		storeName := fields[2]
		if err := e.stores.DeleteStore(ctx, storeName, false); err != nil {
			return true, fmt.Sprintf("データストア `%s` の削除に失敗しました: %v", storeName, err), nil
		}
		return true, fmt.Sprintf("データストア `%s` を削除しました。", storeName), nil

	case "/reminders":
		items, err := e.ListPendingReminders(ctx)
		if err != nil {
			return true, "", err
		}
		if len(items) == 0 {
			return true, "予約されているリマインダーはありません。", nil
		}
		var b strings.Builder
		b.WriteString("予約中のリマインダー一覧:\n")
		for _, r := range items {
			fmt.Fprintf(&b, "- `#%d` [%s] %s (%s)\n",
				r.ID,
				r.RemindAt.In(e.loc).Format("01/02 15:04"),
				truncateRunes(r.Message, 80),
				r.Priority,
			)
		}
		return true, strings.TrimSpace(b.String()), nil

	case "/reminder":
		if len(fields) < 3 || strings.ToLower(fields[1]) != "cancel" {
			return true, "使い方: `/reminder cancel <id>`", nil
		}
		id, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || id <= 0 {
			return true, fmt.Sprintf("不正なリマインダー ID です: `%s`", fields[2]), nil
		}
		if err := e.CancelReminder(ctx, id); err != nil {
			return true, fmt.Sprintf("リマインダー `#%d` のキャンセルに失敗しました: %v", id, err), nil
		}
		return true, fmt.Sprintf("リマインダー `#%d` をキャンセルしました。", id), nil

	default:
		return false, "", nil
	}
}

// RecordUserMessage silently persists a user message from a frontend into the messages
// timeline without invoking commands or LLM. Used by frontends (e.g. traQ) that gate LLM
// calls on frontend-specific trigger words while still memorizing owner messages.
func (e *Engine) RecordUserMessage(ctx context.Context, source, channel, content string) (int64, error) {
	if e.db == nil {
		return 0, nil
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return 0, nil
	}
	source = strings.TrimSpace(source)
	if source == "" {
		source = "discord"
	}
	return e.db.InsertMessage(ctx, db.Message{
		SessionID: db.DefaultSessionID,
		Role:      "user",
		Source:    source,
		Channel:   strings.TrimSpace(channel),
		Content:   content,
		CreatedAt: e.now().UTC(),
	})
}

// HandleIncomingMessage implements the chat routing rules from SPEC.md Section 8:
//  1. Fixed commands (/jobs, /pause, /resume, /archive, /delete, /rollback, /run) are executed directly by Core (no LLM).
//  2. Other slash commands (/...) are never routed to the Agent and return silent.
//  3. All non-command user messages are saved to the messages table.
//  4. Messages that do not mention the bot, match bot.names, or come from an AlwaysRespond channel return silent without calling LLM.
//  5. Addressed or AlwaysRespond messages invoke the unified Agent and persist assistant replies to messages.
func (e *Engine) HandleIncomingMessage(ctx context.Context, msg IncomingMessage) (Reply, error) {
	if msg.OnWorking != nil || msg.OnInterimMessage != nil {
		ctx = WithTurnCallbacks(ctx, TurnCallbacks{
			OnWorking:        msg.OnWorking,
			OnInterimMessage: msg.OnInterimMessage,
		})
	}
	source := strings.TrimSpace(msg.Source)
	if source == "" {
		source = "discord"
	}
	logicalChannel := strings.TrimSpace(msg.Channel)
	ctx = WithTurnOrigin(ctx, TurnOrigin{Source: source, Channel: logicalChannel})

	if handled, cmdReply, err := e.HandleCommand(ctx, msg.Content); handled {
		if err != nil {
			return Reply{}, err
		}
		return Reply{Action: ReplyActionReply, Text: cmdReply}, nil
	}
	if IsCommand(msg.Content) {
		return Reply{Action: ReplyActionSilent}, nil
	}

	userText := strings.TrimSpace(msg.Content)
	attSummary := FormatIncomingAttachments(msg.Attachments)
	fullContent := userText
	if attSummary != "" {
		if fullContent == "" {
			fullContent = attSummary
		} else {
			fullContent = fullContent + "\n\n" + attSummary
		}
	}
	if fullContent == "" {
		return Reply{Action: ReplyActionSilent}, nil
	}

	var savedID int64
	if e.db != nil {
		id, err := e.db.InsertMessage(ctx, db.Message{
			SessionID: db.DefaultSessionID,
			Role:      "user",
			Source:    source,
			Channel:   logicalChannel,
			Content:   fullContent,
			CreatedAt: e.now().UTC(),
		})
		if err != nil {
			return Reply{}, fmt.Errorf("record user message: %w", err)
		}
		savedID = id
	}

	addressed := msg.Addressed || MatchesBotName(userText, e.cfg.Bot.Names)
	if !addressed && !msg.AlwaysRespond {
		return Reply{Action: ReplyActionSilent}, nil
	}

	agent := e.Agent()
	if agent == nil {
		return Reply{}, errors.New("agent is not configured")
	}

	var (
		reply Reply
		err   error
	)
	if addressed {
		reply, err = agent.RunChat(ctx, fullContent, savedID, msg.ChannelContext...)
	} else {
		reply, err = agent.RunAmbientChat(ctx, fullContent, savedID, msg.ChannelContext...)
	}
	if err != nil {
		return Reply{}, err
	}

	if reply.Action == ReplyActionReply && strings.TrimSpace(reply.Text) != "" && e.db != nil {
		if _, err := e.db.InsertMessage(ctx, db.Message{
			SessionID: db.DefaultSessionID,
			Role:      "assistant",
			Source:    source,
			Channel:   logicalChannel,
			Content:   reply.Text,
			CreatedAt: e.now().UTC().Add(time.Microsecond),
		}); err != nil {
			return reply, fmt.Errorf("record assistant message: %w", err)
		}
	}
	return reply, nil
}

func formatBytesSimple(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
