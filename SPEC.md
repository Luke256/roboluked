# SPEC.md - 自律型常駐アシスタント設計仕様書

## 1. プロジェクト概要・前提環境

Raspberry Pi 4 上で常駐し、日常の定点観測・情報収集・気配りを自律的に行う個人向けアシスタントを構築する。
定型処理は LLM を呼ばない軽量な Python スクリプトに任せ、必要なときだけ統一された `Agent`（LLM）が起動して会話・深掘り・スクリプト生成を行う2層構造を採用する。

### 動作環境
* **ハードウェア:** Raspberry Pi 4 (4GB RAM, ARM64) + USB SSD (512GB)
* **デプロイ基盤:** Arcane（Docker Compose 管理）上に **1コンテナ** としてデプロイ
* **利用形態:** シングルユーザー（個人用、`session_id = "global"` 固定）

---

## 2. 技術スタック・実装制約（厳守事項）

* **Core Engine:** Go（最新安定版）
* **SQLite ドライバ:** CGO 不要の純 Go 実装（`modernc.org/sqlite`）を使用すること（ARM64 クロスビルドを容易にするため）。
* **ジョブ実行環境:** Python + `uv`（PEP 723 インライン依存管理）。`UV_CACHE_DIR` を永続化する。
* **アーキテクチャ方針:** モジュラーモノリス / ヘキサゴナル構成（Core とフロントエンドをインターフェースで分離）。ただし過度な抽象化は避け、スクリプト実行は Core 内の共通処理 `RunScript` に集約する。
* **テスト:** 各マイルストーン完了時に `go test ./...` がすべて通る状態を維持する。

---

## 3. ディレクトリ構成（ランタイムデータ）

```text
./
├── data/
│   ├── config.yaml           # Core設定ファイル（シークレット以外の設定）
│   ├── core.db               # Core専用SQLite（会話ログ・記憶・承認・実行履歴・添付キャッシュ）
│   ├── job_secrets.env       # ジョブに貸し出してよい外部APIキー群（Core用とは分離）
│   └── attachments/          # 受信添付ファイルの短期キャッシュ（TTL・件数上限で自動掃除）
├── uv-cache/                 # uvのパッケージキャッシュ（SSD永続化）
├── jobs/
│   └── <job_id>/
│       ├── meta.json         # 本番メタデータ（トリガー・権限・状態等）
│       ├── meta.draft.json   # 変更案メタデータ（承認前）
│       ├── meta.json.prev    # 直前の本番メタデータ（簡易ロールバック用）
│       ├── script.py         # 本番スクリプト（PEP 723形式）
│       ├── script.draft.py   # 下書き・修正案（承認前）
│       ├── script.py.prev    # 直前の本番スクリプト
│       ├── data.db           # ジョブ専用SQLite（use_db: true のときのみ使用）
│       └── last_run.log      # 直近の実行ログ（stdout / stderr）
└── tools/
    └── <tool_id>/
        ├── meta.json         # 本番メタデータ（parameters JSON Schema・accepts_attachments・env_keys等）
        ├── meta.draft.json   # 変更案メタデータ（承認前）
        ├── meta.json.prev    # 直前の本番メタデータ（ロールバック用）
        ├── script.py         # 本番スクリプト（PEP 723形式）
        ├── script.draft.py   # 下書き・修正案（承認前）
        ├── script.py.prev    # 直前の本番スクリプト
        └── last_run.log      # 直近の実行ログ（stdout / stderr）
```

---

## 4. システムアーキテクチャ

```text
[Discord / Web UI / Webhook]
   │  ▲
   │  └── FrontendSink (通知・承認リクエスト配信 / Dispatcher経由)
   ▼
CoreAPI (Engine)
   ├── 定型コマンド (/jobs, /pause, /run, 承認操作等) ──▶ Coreが直接処理（LLM不使用）
   ├── 会話・自律深掘り ────────────────────────────────▶ 統一 Agent (LLM + ToolRegistry)
   └── トリガー発火 (schedule / once / event / next_run) ──▶ RunScript(ctx, job, input)
                                                               └── uv run script.py
```

### 主要コンポーネント
* **`Engine` (`CoreAPI`):** フロントエンドからの唯一の入口。コマンド処理・会話・承認・イベント発火（`EmitEvent`）の調整。
* **`Agent`:** チャット起動・ジョブ起動（`mode: "agent"`）で共通の単一実体。記憶参照、プロンプト構築、Tool Calling ループを担当。
* **`JobManager`:** ジョブのライフサイクル管理、ドラフト昇格、`approvals` の冪等性管理、連続失敗カウント。
* **`Scheduler`:** `schedule`（cron / `@every`）、`once`、`next_run` の発火管理と多重起動防止。
* **`RunScript`:** 環境変数隔離、タイムアウト・出力サイズ制限（最大1MB）、ドライラン用 `data.db` 一時コピー、`stdin`/`stdout` JSON 変換。
* **`Dispatcher`:** 複数 `FrontendSink` への配信、抽象チャンネル解決、おやすみ時間帯・クールダウン制御。

---

## 5. 設定ファイル仕様（`./data/config.yaml`）

Core 自身のシークレット（`DISCORD_BOT_TOKEN`, `LLM_API_KEY`, `WEBHOOK_TOKEN`）は環境変数から読み込む。

```yaml
timezone: "Asia/Tokyo"

paths:
  data_dir: "./data"
  jobs_dir: "./jobs"
  tools_dir: "./tools"
  uv_cache_dir: "./uv-cache"
  job_secrets_file: "./data/job_secrets.env"

llm:
  daily_call_limit: 100         # APIコスト暴走防止のサーキットブレーカー（全モデル合算）
  agent_max_steps_chat: 20      # チャット時の最大ツール実行ラウンド数（並列ツール呼び出しは1ラウンド）
  agent_max_steps_auto: 5       # 自律起動(mode: "agent")時の最大ツール実行ラウンド数
  models:                       # 名前付きモデルプロファイル
    fast:
      provider: "gemini"
      model: "gemini-3.5-flash-lite"
    strong:
      provider: "gemini"
      model: "gemini-3.8-flash"
  routes:                       # 用途別割り当て（省略した用途はすべて "fast"、escalate は省略時無効）
    chat: "fast"
    ambient_chat: "fast"
    auto_job: "fast"
    llm_wrap: "fast"
    search: "fast"              # web_search ツールの Google 検索用モデル
    escalate: "strong"          # 複雑な相談・コード生成時の動的ハンドオフ先

bot:
  names: ["相棒", "アシスタント"] # メンション以外に反応する呼び名
  history_limit: 30             # 現在のフロントエンドからプロンプトに含める直近メッセージ件数
  cross_frontend_history_limit: 10 # 他フロントエンドから参考枠として含める直近メッセージ件数
  history_max_age_hours: 24     # プロンプトに含めるメッセージの最大経過時間

channels:                       # 論理チャンネル定義（フロントエンド＋実チャンネルID＋Discord用受信設定）
  discord_main:
    description: "Discord メイン"
    frontend: discord
    channel_id: "123456789012345678"
    listen: true
    always_respond: false
  traq_times:
    description: "traQ 分報"
    frontend: traq
    channel_id: "00000000-0000-0000-0000-000000000000"
  approval:
    description: "承認リクエスト専用"
    frontend: discord
    channel_id: "123456789012345678"
    listen: false

dispatcher:
  quiet_hours:
    enabled: true
    start: "23:00"
    end: "07:00"
  casual_cooldown_minutes: 120  # casual通知間の最小間隔
  casual_daily_limit: 5         # casual通知の1日上限
  default_channel: "discord_main"
  approval_channel: "approval"
  system_log_channel: "discord_main"

discord:
  enabled: true
  allowed_user_ids: []

traq:
  enabled: false
  origin: "wss://q.trap.jp"
  allowed_user_ids: []
  llm_trigger_words: []
  markov:
    enabled: false
    messages_db_path: "./data/traq_messages.db"

webhook:
  enabled: true
  listen_addr: ":8080"
  event_debounce_seconds: 60    # 同一イベント連打防止

runner:
  default_timeout_seconds: 60
  max_output_bytes: 1048576     # stdout/stderr の読み取り上限 (1MB)
  min_next_run_seconds: 60      # next_run の最短間隔下限
  fallback_retry_minutes: 60    # 自己スケジュール型ジョブ異常終了時の再予約間隔
  max_event_depth: 3            # emit_events の連鎖ループ防止

attachments:
  max_file_size_bytes: 26214400 # 1ファイル上限 (25MB)
  max_per_message: 5            # 1メッセージあたりの最大添付数
  ttl_hours: 24                 # 短期キャッシュ保持時間
  max_cached_files: 20          # 短期キャッシュ最大保持件数
  read_max_chars: 8000          # read_attachment 1回あたりの最大読み取り文字数
```

---

## 6. ジョブ仕様（`meta.json`）

### スキーマ例
```json
{
  "id": "weather_alert",
  "name": "朝の傘アラート",
  "description": "毎朝天気をチェックし、降水確率が高ければ通知する",
  "status": "active",
  "triggers": [
    { "type": "schedule", "expr": "0 7 * * *" },
    { "type": "event", "name": "home.left" }
  ],
  "args": {
    "city": "Tokyo",
    "threshold": 50
  },
  "use_db": false,
  "env_keys": ["WEATHER_API_KEY"],
  "allowed_channels": ["discord_main", "traq_times"],
  "timeout_seconds": 30,
  "max_consecutive_failures": 3,
  "state": {
    "consecutive_failures": 0,
    "next_run_at": null,
    "last_run_at": "2026-12-04T07:00:02+09:00"
  },
  "created_at": "2026-12-01T10:00:00+09:00",
  "updated_at": "2026-12-04T07:00:02+09:00"
}
```

### ステータス遷移
* `draft`: 下書き作成直後（未承認・実行されない）
* `active`: 稼働中
* `paused`: 一時停止
* `broken`: 連続失敗上限に到達し自動停止
* `archived`: 単発（`once`）完了後または廃止

### トリガー仕様（`triggers` 配列）
* **`schedule`**: `expr` に cron 式（`"0 7 * * *"`）またはインターバル（`"@every 30m"`）を指定。
* **`once`**: 登録時は `after`（例：`"30m"`）、`at`（ISO8601）、または `on_approve: true`（承認直後に即時実行）を受け付け、本番昇格時に必ず絶対時刻 `at` へ変換して記録する。`once` のみのジョブは実行成功後に自動削除される（実行履歴は `core.db` の `job_runs` / `messages` に残り、失敗時のみ原因確認・修正のためディレクトリを保持する）。
  * **再起動時の期限切れ `once`:** 予定時刻を過ぎていた場合、遅延1時間以内なら即実行、それ以上なら遅延通知のみ出して自動削除（起動時に既存の `archived` な `once` 専用ジョブも自動掃除）。
* **`attachment_ids`（任意）**: ジョブが参照を要求するキャッシュ済み添付ファイル ID 配列。`dry_run` では実ファイルを渡さず、承認後の本番実行時のみ `runTmpDir/attachments/` へ読み取り専用コピーを配置して `context.attachments` で渡す。
* **`event`**: `name`（例：`"home.arrived"`）を指定。Webhook または他ジョブの `emit_events` で発火。

### ドラフト昇格（承認時）
1. `approvals` テーブルで `status == 'pending'` を確認し、原子的（トランザクション）に `approved` へ更新（複数フロントからの二重承認を防止）。
2. 既存の `script.py` / `meta.json` があれば `*.prev` へ退避。
3. `script.draft.py` / `meta.draft.json` を本番ファイルへリネームし、スケジューラへ反映。

---

## 7. ジョブ実行プロトコル（`RunScript`）

### 入力（Core → ジョブ）
* **環境変数（ホワイトリスト方式）:** 親プロセス（Core）の環境変数は一切継承しない。以下のみ渡す。
  * 最小実行環境: `PATH`, `TZ`, `UV_CACHE_DIR`, `HOME`（一時ディレクトリ等）
  * Core 自動注入: `JOB_ID`, `JOB_DB_PATH`（`use_db: true` の場合のみ）
  * 許可シークレット: `meta.json` の `env_keys` に列挙されたキーのみ `job_secrets.env` から抽出して注入
* **ドライラン時の DB 保護:** `dry_run: true` かつ `use_db: true` の場合、本番 `data.db` を一時ファイルへコピーし、そのパスを `JOB_DB_PATH` として渡す。実行後に一時ファイルを破棄する。
* **`stdin`（JSON）:**
  ```json
  {
    "args": { "city": "Tokyo", "threshold": 50 },
    "context": {
      "trigger": "schedule",
      "event_name": "",
      "event_payload": null,
      "dry_run": false
    }
  }
  ```

### 出力（ジョブ → Core）
* **正常終了（`exit 0`）:** `stdout` に以下の JSON のみを出力する（デバッグログは `stderr` へ）。
  ```json
  {
    "notify": true,
    "mode": "direct",
    "priority": "casual",
    "channel": "default",
    "message": "夕方から雨予報（70%）だよ。",
    "data": { "rain_prob": 70 },
    "memory_note": {
      "content": "12/4の東京は夕方から雨予報",
      "ttl_hours": 24
    },
    "next_run": { "after": "3h42m" },
    "emit_events": [
      { "name": "weather.rain_expected", "payload": { "prob": 70 } }
    ]
  }
  ```
  * `mode`:
    * `"direct"`: `message` をそのまま送信（LLM不使用）。送信と同時に `messages` テーブルへ `role='job_notification'` として記録。
    * `"llm_wrap"`: `data` を LLM に渡して相棒口調に整形して送信。
    * `"agent"`: 統一 `Agent` を自律起動（最大ステップ数制限あり、不要なら `silent` 終了可）。
  * `next_run`: 指定があれば `after` / `at` を絶対時刻へ変換して `meta.json` の `state.next_run_at` に永続化し、スケジューラへ予約（`min_next_run_seconds` 未満は切り上げ）。
* **異常終了（`exit != 0`）:** `stderr` を `last_run.log` と `job_runs` に記録し、`consecutive_failures` を加算。上限到達で `broken` にして `urgent` 通知。自己スケジュール型ジョブが `broken` 未満で落ちた場合は `fallback_retry_minutes` 後に再予約。

---

## 8. 統一 Agent・チャット・通知の振る舞い

### チャットの振り分け
1. **定型コマンド（`/jobs`, `/pause <id>`, `/resume <id>`, `/archive <id>`, `/delete <id>`, `/rollback <id>`, `/run <id>`, `/tools`, `/tool <disable|enable|rollback|delete> <id>`, `/reminders`, `/reminder cancel <id>`, 承認ボタン）:** Core が直接処理（LLM 障害時の緊急停止弁）。
2. **メンション または `bot.names` を含む発言:** `messages` に保存後、`Agent` を起動して応答。
3. **それ以外の通常発言:** LLM は呼ばず、`messages` テーブルに静かに記録してスルー。

### Agent の応答アクション
```go
type Reply struct {
    Action   string // "reply", "react", "silent"
    Text     string // Action == "reply" のとき
    Reaction string // Action == "react" のとき（例: "👍"）
}
```
* 通常返信（`reply`）は JSON で包まず通常のプレーンテキストとして返す。
* リアクションのみ（`react`）および沈黙終了（`silent`）はそれぞれ終端ツール `react_message` / `stay_silent` を呼び出して表現する（`auto_job` では `stay_silent` のみ提供）。
* **ターン内フィードバック（`OnWorking` / `OnInterimMessage`、`notify_progress`）:** 即答・`react_message`・`stay_silent` ではフロントエンドへ余計な表示を出さず、実作業（通常ツール実行・`escalate_model`・`/run`）に入ったタイミングで Core から `OnWorking` を発火する（Discord アダプタは完了まで `ChannelTyping` を維持）。時間がかかりそうな処理では、非終端ツール `notify_progress`（対話モードのみ提供・他ツールや `escalate_model` と並列呼び出し可、1ステップ最大1通）を通じて `OnInterimMessage` で「これから何をするか」の一言を即座に届けられる（途中発話は `messages` テーブルには保存しない）。
* **マルチモデル・動的ハンドオフ（`escalate_model`）:** `llm.routes.escalate` が初期ルートと異なるプロファイルを指している場合、初期モデル（例: `fast`）には `escalate_model` ツールが付与される。ジョブ/カスタムツールの新規作成・修正や複雑な推論が必要な場面では初期モデルが1ターン1回限り上位モデルへ引き継ぐ（1ステップ目なら初期入力からクリーン再実行、ツール実行後なら結果要約を引き継いで続行。送信済みの `notify_progress` があれば引き継ぎ先プロンプトへ明示して重複発話を防ぐ）。
* **Implicit Context Caching 最適化:** `systemInstruction` は完全固定ルール → 半固定情報（登録済みジョブ・記憶）の順で構成し、`chat` と `ambient_chat` で共通化する。現在時刻・直近タイムライン・チャンネル直近ログ・常時反応フラグなどの毎ターン変動する文脈は `contents`（ユーザーメッセージ側）に配置する。上限到達時の最終まとめステップでも直前と同じ `Tools` 定義を維持してキャッシュヒットを保つ。

### Agent に提供する標準ツール（ToolRegistry）
* `list_jobs` / `read_job`: ジョブ一覧・コード・ログの参照
* `list_available_secrets`: `job_secrets.env` に登録されている**キー名のみ**を取得（値は非公開）
* `save_draft`: `script.draft.py` と `meta.draft.json` の保存
* `dry_run`: ドラフト（または本番）のテスト実行と結果取得
* `request_approval`: 人間へ承認リクエストを送信（`approvals` 登録＋フロント通知）
* `save_memory` / `delete_memory`: `memories` テーブルへの長期記憶（`preference` / `fact`）の読み書き
* `fetch_url`: 読み取り専用の Web ページ取得（ニュース深掘り用）
* `web_search`: Gemini の Google Search Grounding を独立サブ呼び出しで実行し、最新情報の要約と出典 URL を返す（`llm.routes.search` を使用、モデル移譲状態に関係なく複数回呼び出し可）
* `create_reminder` / `list_reminders` / `cancel_reminder`: コード実行を伴わない単発通知リマインダーの登録・確認・取消（承認不要、Core タイマーから直接配信）
* `list_attachments`: 短期キャッシュ中の有効な添付ファイル一覧（メタ情報のみ）を取得
* `read_attachment`: テキスト系添付ファイルの読み取り専用・部分取得（`offset` / `max_chars` 上限あり、バイナリは自動判定して拒否）
* `search_messages`: `core.db` の過去会話・通知履歴を検索／期間閲覧（`around_id` による前後文脈取得対応）
* `list_agent_traces` / `read_agent_trace`: 自身の `agent_traces`（ターン種別・エラー・ツール往復・所要時間・トークン数）を絞り込み閲覧し、ステップ詳細を確認（読み取り専用・自己診断／巡回点検用）
* `list_job_runs`: 全ジョブ横断（または指定ジョブ）の `job_runs` 実行履歴・失敗件数・通知実績サマリを取得（読み取り専用）
* `list_tools` / `read_tool` / `save_tool_draft` / `discard_tool_draft` / `dry_run_tool` / `request_tool_approval`: 再利用可能なカスタムツール（`tools/<tool_id>/`）の作成・更新・検証・承認依頼
* `tool_<tool_id>`（動的登録）: 承認済みかつ `status == "active"` のカスタムツールを LLM の Function Calling ツールとして直接公開。`stdin` JSON（`{"args": {...}, "context": {"dry_run": false, "attachments": [...]}}`）で入力を受け、`stdout` の任意 JSON オブジェクトをそのままツール結果として返す（`accepts_attachments: true` のツールのみ `attachment_ids` 受け渡し可）。

### 添付ファイルの取り扱いと承認プレビュー
* **短期キャッシュ:** Discord 添付ファイルは受信時に即時ダウンロードして `data/attachments/` に保存し、会話履歴やプロンプトにはメタ情報（ID・ファイル名・サイズ・種別）のみ記録する（本文は自動展開しない）。
* **テキスト系:** `read_attachment` で必要な文字数だけ安全に読み取る。
* **バイナリ・特殊形式（SQLite / PDF / Excel 等）や大型ファイル集計:** Agent が `attachment_ids` と `triggers: [{"type":"once","on_approve":true}]` を指定した一度限りの解析ジョブを作成し、`request_approval` で人間の承認を求める。
* **承認カード（Discord）:** 変更概要・参照する添付ファイルに加え、実行されるスクリプト本文（2000文字制限内でコードブロック表示）を提示し、承認後にのみ実ファイルコピーを渡して実行・`mode: "agent"` で結果をフィードバック後、自動削除する（失敗時のみ修正用に残す）。

### 通知制御（`Dispatcher`）
* `priority: "urgent"` は常時即座に送信。
* `priority: "casual"` は `quiet_hours` 内、または `job_runs` 上の直近 `casual` 通知から `casual_cooldown_minutes` 未満、または当日上限超過の場合は破棄（ログのみ残す）。

---

## 9. データベース設計（`./data/core.db`）

接続時に必ず以下を実行する：
```sql
PRAGMA journal_mode = WAL;
PRAGMA busy_timeout = 5000;
PRAGMA foreign_keys = ON;
```

### テーブル定義
```sql
-- 1. 統合タイムライン（短期記憶：会話とジョブ通知を1本化）
CREATE TABLE IF NOT EXISTS messages (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  TEXT NOT NULL DEFAULT 'global',
    role        TEXT NOT NULL,                  -- 'user', 'assistant', 'job_notification'
    source      TEXT NOT NULL,                  -- 'discord', 'traq', 'web', 'job', 'reminder'
    channel     TEXT NOT NULL DEFAULT '',       -- 論理チャンネル名（任意）
    job_id      TEXT,
    content     TEXT NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_messages_session_time ON messages(session_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_session_source_time ON messages(session_id, source, created_at DESC);

-- 2. 相棒の記憶（長期記憶＋有効期限付きの静かな記録）
CREATE TABLE IF NOT EXISTS memories (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    category      TEXT NOT NULL,                -- 'preference', 'fact', 'job_note'
    content       TEXT NOT NULL,
    source_job_id TEXT,
    expires_at    DATETIME,                     -- NULLなら永続
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_memories_active ON memories(expires_at);

-- 3. 承認リクエスト管理（複数フロント間の冪等性担保）
CREATE TABLE IF NOT EXISTS approvals (
    request_id   TEXT PRIMARY KEY,
    job_id       TEXT NOT NULL,
    status       TEXT NOT NULL,                 -- 'pending', 'approved', 'rejected', 'revised'
    summary      TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    resolved_by  TEXT,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resolved_at  DATETIME
);

-- 4. ジョブ実行履歴（運用監視＋クールダウン判定）
CREATE TABLE IF NOT EXISTS job_runs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id        TEXT NOT NULL,
    trigger_type  TEXT NOT NULL,                -- 'schedule', 'once', 'event', 'manual', 'next_run'
    exit_code     INTEGER NOT NULL,
    notified      BOOLEAN NOT NULL DEFAULT 0,
    priority      TEXT,                         -- 'urgent', 'casual'
    duration_ms   INTEGER NOT NULL,
    error_summary TEXT,
    ran_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_job_runs_job_time ON job_runs(job_id, ran_at DESC);
CREATE INDEX IF NOT EXISTS idx_job_runs_notified ON job_runs(notified, priority, ran_at DESC);

-- 5. 添付ファイル短期キャッシュ（TTL・件数上限で自動掃除）
CREATE TABLE IF NOT EXISTS attachments (
    id           TEXT PRIMARY KEY,
    source       TEXT NOT NULL,
    filename     TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL,
    sha256       TEXT NOT NULL,
    local_path   TEXT NOT NULL,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at   DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_attachments_expires ON attachments(expires_at);
CREATE INDEX IF NOT EXISTS idx_attachments_created ON attachments(created_at DESC);
```

---

## 10. 実装マイルストーン（段階的開発計画）

各ステップの完了条件を満たし、`go test ./...` がすべてパスしてから次のステップへ進むこと。

### Step 1: 基盤・DB・`RunScript`
* **実装内容:**
  * Go モジュール初期化、ディレクトリ構成の構築、`config.yaml` ローダー。
  * `core.db` の初期化・マイグレーション・リポジトリ層（`messages`, `memories`, `approvals`, `job_runs`）。
  * `RunScript`（環境変数ホワイトリスト隔離、タイムアウト、1MB出力上限、`stdin`/`stdout` JSON パース、ドライラン時の `data.db` 一時コピー）。
* **完了条件:** ダミーの Python スクリプト（PEP 723 + `sqlite3` 使用）を用いた `RunScript` の単体テスト（正常・異常・タイムアウト・ドライラン保護・環境変数隔離）がすべてパスすること。

### Step 2: `JobManager`・`Scheduler`・`Dispatcher`・Webhook
* **実装内容:**
  * `meta.json` の読み書き、ドラフト昇格（`*.prev` 退避）、`approvals` の原子的更新。
  * `Scheduler`（`schedule` / `once` / `next_run` の永続化と再起動復元、期限切れ `once` 処理、多重起動防止）。
  * `Engine.EmitEvent`（デバウンス、`max_event_depth` 制限）と Webhook HTTP サーバー（`/events/:name`）。
  * `Dispatcher`（`FrontendSink` インターフェース、おやすみ時間・クールダウン・日次上限判定）。
* **完了条件:** モック `FrontendSink` を使った結合テストで、定期実行・単発実行・イベント連鎖・承認昇格・クールダウン制御が動作すること。

### Step 3: 統一 `Agent`・Discord アダプター（Phase 1 MVP 完成）
* **実装内容:**
  * LLM クライアント（Tool Calling 対応、日次上限サーキットブレーカー）と統一 `Agent`（チャット起動・`mode: "agent"` 自律起動、`reply`/`react`/`silent` 応答、標準ツール群）。
  * Discord アダプター（定型コマンド `/jobs`, `/pause`, `/resume`, `/run`、メンション/名前判定、無反応ログのサイレント記録、承認ボタン UI）。
* **完了条件:** モック LLM による Agent ツール実行テストが通り、実機の Discord Bot トークンと LLM API キーを設定すれば会話・ジョブ生成・ドライラン・承認・通知が一通り動作すること。

### Step 4: コンテナ化（Pi 4 / Arcane 向け）
* **実装内容:**
  * マルチステージビルドの `Dockerfile`（Go バイナリビルド + 軽量 Debian/Ubuntu ベースに `uv` 同居、ARM64 対応）。
  * Arcane 用 `compose.yaml`（`./data`, `./jobs`, `./uv-cache` のボリュームマウント、環境変数定義）と `config.yaml.example`。
* **完了条件:** コンテナビルドが通り、コンテナ内から `uv run` でサンプルジョブが正常実行できること。
