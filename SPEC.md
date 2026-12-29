# SPEC.md - 自律型常駐アシスタント設計仕様書

## 1. プロジェクト概要・前提環境

Raspberry Pi 4 上で常駐し、日常の定点観測・情報収集・気配りを自律的に行う個人向けアシスタント（`roboluked`）の設計仕様書。
定型処理は LLM を呼ばない軽量な Python スクリプト（`uv run` + PEP 723）に任せ、会話・深掘り・スクリプト生成が必要なときだけ統一された `Agent`（LLM）を起動する 2 層構造を採用している。

### 動作環境
* **ハードウェア:** Raspberry Pi 4 (4GB RAM, ARM64) + USB SSD (512GB)
* **デプロイ基盤:** Arcane（Docker Compose 管理）上に **1 コンテナ** としてデプロイ（Go バイナリ + `uv`/Python + ビルド済み管理ダッシュボード SPA を同梱）
* **利用形態:** シングルユーザー（個人用、`session_id = "global"` 固定）

---

## 2. 技術スタック・実装制約

* **Core Engine:** Go（`go.mod` 準拠、`CGO_ENABLED=0` で ARM64 クロスビルド可能）
* **SQLite ドライバ:** CGO 不要の純 Go 実装（`modernc.org/sqlite`）
* **ジョブ／カスタムツール実行環境:** Python + `uv`（PEP 723 インライン依存管理）。`UV_CACHE_DIR` を SSD へ永続化する
* **チャットフロントエンド:**
  * Discord（`github.com/bwmarrin/discordgo`）
  * traQ（`github.com/traPtitech/traq-ws-bot` + `github.com/traPtitech/go-traq`、旧 `traQRoboLuke` 互換マルコフ連鎖用に `github.com/ikawaha/kagome/v2` + IPA 辞書を統合）
* **管理用ダッシュボード:** SolidJS + Vite+（`web/`）でビルドした静的 SPA を Go の `dashboard` HTTP サーバーから同一ポートで配信
* **LLM クライアント:** `internal/llm`（現在は Gemini generateContent REST API を実装。`serviceTier`・Google Search Grounding・`thoughtSignature` 保持・ジッター付き指数バックオフリトライ［Flex は 6 回 / 最大 30 秒間隔に自動延長］・プロファイル単位の `fallback` チェーン対応）
* **アーキテクチャ方針:** モジュラーモノリス / ヘキサゴナル構成（Core とフロントエンドを `FrontendSink` 等のポートで分離）。スクリプト実行は Core 内の共通処理 `RunScript` / `RunToolScript`（内部共通関数 `runPythonSandbox`）に集約する
* **テスト:** `go test ./...` が全パッケージでパスする状態を維持する

---

## 3. ディレクトリ構成（ランタイムデータ）

```text
./
├── data/
│   ├── config.yaml           # Core 設定ファイル（シークレット以外の設定）
│   ├── core.db               # Core 専用 SQLite（会話ログ・記憶・承認・実行履歴・添付・トレース・リマインダー）
│   ├── job_secrets.env       # ジョブ／カスタムツールへ貸し出す外部 API キー群（Core 用環境変数とは分離）
│   ├── attachments/          # 受信添付ファイルの短期キャッシュ（TTL・件数上限で自動掃除）
│   ├── traq_messages.db      # traQ マルコフ連鎖専用 SQLite（traq.markov.enabled 時のみ、core.db とは分離）
│   └── stamps.txt            # kagome ユーザー辞書（任意、traq.markov.user_dict_path）
├── uv-cache/                 # uv のパッケージ・Python キャッシュ（SSD 永続化）
├── web/dist/                 # ビルド済み管理用ダッシュボード SPA（コンテナ内では /app/web/dist）
├── jobs/
│   └── <job_id>/
│       ├── meta.json         # 本番メタデータ（トリガー・権限・stores・状態等）
│       ├── meta.draft.json   # 変更案メタデータ（承認前）
│       ├── meta.json.prev    # 直前の本番メタデータ（ロールバック用）
│       ├── script.py         # 本番スクリプト（PEP 723 形式）
│       ├── script.draft.py   # 下書き・修正案（承認前）
│       ├── script.py.prev    # 直前の本番スクリプト
│       └── last_run.log      # 直近の本番実行ログ（stdout / stderr）
├── tools/
│   └── <tool_id>/
│       ├── meta.json         # 本番メタデータ（parameters JSON Schema・accepts_attachments・stores・env_keys 等）
│       ├── meta.draft.json   # 変更案メタデータ（承認前）
│       ├── meta.json.prev    # 直前の本番メタデータ（ロールバック用）
│       ├── script.py         # 本番スクリプト（PEP 723 形式）
│       ├── script.draft.py   # 下書き・修正案（承認前）
│       ├── script.py.prev    # 直前の本番スクリプト
│       └── last_run.log      # 直近の本番実行ログ（stdout / stderr）
└── stores/
    └── <store_id>/
        └── data.db           # ジョブ・カスタムツール・Agent 共有の名前付き永続 SQLite（WAL モード）
```

---

## 4. システムアーキテクチャ

```text
[Discord / traQ / Webhook / Admin Dashboard (Web UI & API)]
   │  ▲
   │  └── FrontendSink (通知・承認リクエスト配信 / Dispatcher 経由)
   ▼
Core Engine (`internal/core`)
   ├── 定型コマンド (/jobs, /pause, /run, /tools, /reminders, 承認操作等) ──▶ Core が直接処理（LLM 不使用）
   ├── 会話・自律深掘り・整形 ──────────────────────────────────────────────▶ 統一 Agent (LLM Router + ToolRegistry)
   ├── リマインダータイマー ────────────────────────────────────────────────▶ Dispatcher 経由で直接通知（LLM 不使用）
   ├── カスタムツール呼び出し (`tool_<id>`) ────────────────────────────────▶ RunToolScript(ctx, tool, input)
   └── ジョブ発火 (schedule / once / event / next_run / manual) ───────────▶ RunScript(ctx, job, input)
                                                                                 └── uv run --no-project --quiet script.py
```

### 主要コンポーネント
* **`Engine` (`internal/core`):** フロントエンドからの唯一の入口。定型コマンド、会話受付、承認、イベント発火（`EmitEvent`）、ジョブ／カスタムツール実行、リマインダータイマーの調整。
* **`Agent`:** 対話（`chat` / `ambient_chat`）・自律ジョブ（`auto_job`）・整形（`llm_wrap`）・検索サブ呼び出し（`search`）を担う統一実体。記憶参照、継続チャットセッションキャッシュ、プロンプト構築、Tool Calling ループ、モデル動的エスカレーション、実行トレース記録（`agent_traces`）を担当。
* **`JobManager`:** ジョブ（`jobs/<id>/`）のライフサイクル管理、ドラフト保存・ハッシュ検証・昇格、`approvals` の原子的更新、`.prev` ロールバック、連続失敗カウント。
* **`CustomToolManager`:** カスタムツール（`tools/<id>/`）のライフサイクル管理、JSON Schema 検証、ドラフト昇格（`approvals.job_id = "tool:<tool_id>"`）、有効化／無効化、`.prev` ロールバック。
* **`StoreManager`:** 名前付き SQLite データストア（`stores/<name>/data.db`）の WAL 初期化、ストア単位の `rw` 書込ロック、スキーマ検査（`inspect_store`）、読み取り専用 SQL クエリ（`query_store`）、テーブルプレビュー、参照チェック付き削除を担当。
* **`AttachmentManager`:** 受信添付ファイルのストリーミング保存（SHA-256 計算・サイズ上限・TTL/件数上限クリーンアップ）、バイナリ判定、テキスト部分読み取り。
* **`Scheduler`:** `schedule`（cron / `@every`）、`once`、`state.next_run_at` の発火管理。ジョブ単位の多重起動防止は `Engine` の `running` マップで行う。
* **`RunScript` / `RunToolScript`:** 環境変数ホワイトリスト隔離、タイムアウト・プロセスグループ強制終了、出力サイズ制限（最大 1MB）、名前付きストアのマウント（本番 `rw` は WAL 初期化＋直接マウント、本番 `ro` は SQLite Backup API 複製、`dry_run` はスキーマのみ複製）、添付ファイルの使い捨て一時コピー配置、`stdin`/`stdout` JSON 変換。
* **`Dispatcher`:** 複数 `FrontendSink` への配信、論理チャンネル解決、おやすみ時間帯・クールダウン・日次上限制御（`Engine` 側 `casualDispatchMu` と連携して並列 `casual` 通知のレースを防止）。

### CLI 起動モード（`cmd/roboluked`）
* `-config <path>`: 設定ファイルパス（既定 `./data/config.yaml`、未存在時はデフォルト設定で起動）
* `-dashboard-only`: チャットフロントエンド・スケジューラ・Webhook を起動せず、管理用ダッシュボード HTTP サーバーのみ起動
* `-dashboard-addr <addr>`: `dashboard.listen_addr` を上書き（例: `127.0.0.1:8081`）
* `-dashboard-static-dir <dir>`: `dashboard.static_dir` を上書き（例: `./web/dist`）

---

## 5. 設定ファイル仕様（`./data/config.yaml`）

Core 自身のシークレットは環境変数から読み込む（`config.yaml` には記載しない）：
* `DISCORD_BOT_TOKEN`: Discord Bot トークン（`discord.enabled: true` 時に必須）
* `TRAQ_BOT_ACCESS_TOKEN`: traQ WebSocket Bot アクセストークン（`traq.enabled: true` 時に必須）
* `LLM_API_KEY`: Gemini API キー（未設定時は Agent のみ無効化し、定型コマンドと `direct` ジョブは稼働）
* `WEBHOOK_TOKEN`: Webhook 認証トークン（`webhook.enabled: true` 時に必須）

```yaml
timezone: "Asia/Tokyo"

paths:
  data_dir: "./data"
  jobs_dir: "./jobs"
  tools_dir: "./tools"              # 省略時は jobs_dir の親配下の ./tools
  stores_dir: "./stores"            # 省略時は jobs_dir の親配下の ./stores
  uv_cache_dir: "./uv-cache"
  job_secrets_file: "./data/job_secrets.env"

llm:
  agent_max_steps_chat: 20          # チャット時の最大ツール実行ラウンド数（並列ツール呼び出しは 1 ラウンド）
  agent_max_steps_auto: 5           # 自律起動 (mode: "agent") 時の最大ツール実行ラウンド数
  auto_job_retry_delays: ["5m", "15m", "30m"] # 自律ジョブ(mode: "agent")が一時的な LLM エラー(503/429 等)で失敗したときのプロファイルごとの遅延リトライ間隔（空配列 [] で無効）
  models:                           # 名前付きモデルプロファイル（現在 provider は "gemini" のみ）
    fast:
      provider: "gemini"
      model: "gemini-3.5-flash-lite"
    strong:
      provider: "gemini"
      model: "gemini-4-hydrogen"
      fallback: "fast"              # 任意: 503/429 等の一時エラー時の代替プロファイル（連鎖解決・循環検証あり）
    strong_flex:                    # 任意: 応答速度を問わない自律ジョブ向け
      provider: "gemini"
      model: "gemini-4-hydrogen"
      service_tier: "flex"          # "standard" (既定) | "flex" (タイムアウト 5 分・リトライ 6 回に自動延長) | "priority"
      fallback: "strong"
  routes:                           # 用途別割り当て（省略時は "fast"、escalate は省略時無効）
    chat: "fast"
    ambient_chat: "fast"
    auto_job: "fast"
    llm_wrap: "fast"
    search: "fast"                  # web_search ツールの Google 検索用モデル
    escalate: "strong"              # 複雑な相談・コード生成時の動的ハンドオフ先

bot:
  names: ["ろぼるーく", "るーく"]   # メンション以外に反応する呼び名（既定: ["相棒", "アシスタント"]）
  history_limit: 30                 # 現在のフロントエンドからプロンプトに含める直近メッセージ件数
  cross_frontend_history_limit: 10  # 他フロントエンドから参考枠として含める直近メッセージ件数（0 で無効）
  history_max_age_hours: 24         # プロンプトに含めるメッセージの最大経過時間
  chat_session_ttl_minutes: 5       # 暗黙キャッシュ向け継続チャットセッションの TTL（0 で無効）
  chat_session_max_turns: 10        # 継続チャットセッションの最大連続ターン数
  ambient_debounce_ms: 2500         # 常時反応チャンネルのメンション無し連投を 1 ターンへまとめる待機時間（ms、0 で無効）

channels:                           # 論理チャンネル定義（単一ターゲットまたは targets 配列で複数配信可）
  discord_main:
    description: "Discord メイン"
    frontend: discord
    channel_id: "123456789012345678"
    listen: true                    # 会話受付（always_respond: true なら自動有効）
    always_respond: false           # true ならメンション無しでも Agent が reply/react/silent を判断
  traq_times:
    description: "traQ 分報"
    frontend: traq
    channel_id: "00000000-0000-0000-0000-000000000000"
  approval:
    description: "承認リクエスト通知・結果ログ専用"
    frontend: discord
    channel_id: "123456789012345678"
    listen: false
  ops_log:
    description: "定期ログ・システム異常通知"
    frontend: discord
    channel_id: "123456789012345678"
    listen: false
  # broadcast_example:              # targets を使うと複数フロント／チャンネルへ同時配信可能
  #   targets:
  #     - frontend: discord
  #       channel_id: "123456789012345678"
  #     - frontend: traq
  #       channel_id: "00000000-0000-0000-0000-000000000000"

dispatcher:
  quiet_hours:
    enabled: true
    start: "23:00"
    end: "07:00"
  casual_cooldown_minutes: 120      # casual 通知間の最小間隔（分）
  casual_daily_limit: 5             # casual 通知の 1 日上限
  default_channel: "discord_main"   # 未指定時の既定論理チャンネル
  approval_channel: "approval"      # 承認リクエスト通知・結果ログの固定送信先
  system_log_channel: "ops_log"     # broken・期限切れ once・不正チャンネル遮断等のシステム通知先
  urgent_channel: "ops_log"         # urgent 通知の既定先

discord:
  enabled: true
  allowed_user_ids: []              # 操作・会話を許可する Discord ユーザー ID

traq:
  enabled: false
  origin: "wss://q.trap.jp"
  allowed_user_ids: []              # 本人（LLM 起動・コマンド・記憶対象）の traQ ユーザー UUID
  llm_trigger_words: []             # 本人が traQ で LLM を起動する特定ワード
  allow_direct_messages: true
  startup_channel_id: ""            # 起動／終了挨拶・ヘルスチェック送信先（任意）
  startup_message: ":okita-nya:"
  shutdown_message: ":zzz:"
  markov:
    enabled: false                  # 旧 traQRoboLuke 互換のマルコフ学習・気まぐれ投稿・にゃーん応答
    messages_db_path: "./data/traq_messages.db"
    user_dict_path: "./data/stamps.txt"
    owner_user_id: ""               # 省略時は allowed_user_ids[0]
    health_check_channel_id: ""     # 省略時は startup_channel_id（未設定時は発言元チャンネル）
    calling_triggers: ["ろぼるーく", "@BOT_roboluke"]
    random_reply_percent: 10
    max_tokens: 50
    meow_enabled: true

webhook:
  enabled: false
  listen_addr: ":8080"
  event_debounce_seconds: 60        # 同一イベント連打防止

dashboard:
  enabled: false
  listen_addr: ":8081"
  static_dir: "./web/dist"

runner:
  default_timeout_seconds: 60
  max_output_bytes: 1048576         # stdout/stderr の読み取り上限 (1MB)
  min_next_run_seconds: 60          # next_run の最短間隔下限
  fallback_retry_minutes: 60        # 自己スケジュール型ジョブ異常終了時の再予約間隔
  max_event_depth: 3                # emit_events の連鎖ループ防止
  max_tool_calls_per_job: 16        # 1 ジョブ実行あたりのカスタムツール呼び出し回数上限
  sandbox_user: "runner"            # Linux root 実行時にスクリプト子プロセスを降格する非特権ユーザー（空文字で無効）

attachments:
  dir: ""                           # 省略時は <data_dir>/attachments
  max_file_size_bytes: 26214400     # 1 ファイル上限 (25MB)
  max_per_message: 5                # 1 メッセージあたりの最大添付数
  ttl_hours: 24                     # 短期キャッシュ保持時間
  max_cached_files: 20              # 短期キャッシュ最大保持件数
  read_max_chars: 8000              # read_attachment 1 回あたりの最大読み取り文字数

agent_trace:
  enabled: true                     # agent_traces テーブルへの記録有無
  max_records: 500                  # 最大保持件数（0 で上限なし）
  retention_days: 30                # 保持日数（0 で期限なし）
  max_field_chars: 16000            # 1 ステップ内のテキスト／ツール入出力の最大保存文字数
```

---

## 6. ジョブ仕様（`jobs/<job_id>/meta.json`）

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
  "stores": [
    { "name": "weather_log", "mode": "rw" }
  ],
  "env_keys": ["WEATHER_API_KEY"],
  "attachment_ids": [],
  "allowed_channels": ["discord_main", "traq_times"],
  "allowed_tools": ["weather_fetch"],
  "allowed_events": ["core.send_message"],
  "model_profile": "strong_flex",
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

* `allowed_channels`（任意）: 指定した論理チャンネル以外への通知要求をブロックし、`system_log_channel` へ警告通知する。
* `allowed_tools`（任意）: このジョブから `roboluke.call_tool(...)` で呼び出しを許可する承認済みカスタムツール ID の配列。宣言がある場合のみ実行ごとの使い捨てローカルツールブリッジを起動し、ジョブと宣言ツールの `rw` ストアロックを和集合で一括取得してデッドロックを防止する。参照中のカスタムツールは削除できない（参照チェック付き）。
* `allowed_events`（任意）: このジョブから `emit_events` または `roboluke.emit_event(...)` で発火を許可するシグナル／イベント名の配列。特に Core／アダプタシグナル（`core.*` / `adapter.*`）の発火には明示宣言＆人間承認が必須（未宣言時はブロックし `system_log_channel` へ警告通知）。`system.*` は予約済みのため宣言不可。
* `model_profile`（任意）: `mode: "agent"` で起動する際に `llm.routes.auto_job` の代わりに使う名前付きモデルプロファイル（`llm.models` に定義済みであること）。
* `attachment_ids`（任意）: ジョブが参照するキャッシュ済み添付ファイル ID 配列。`dry_run` では実ファイルを渡さず、承認後の本番実行時のみ `runTmpDir/attachments/` へ使い捨てコピーを配置して `context.attachments` で渡す。

### ステータス遷移
* `draft`: 下書き作成直後（未承認・実行されない）
* `active`: 稼働中
* `paused`: 一時停止
* `broken`: 連続失敗上限（既定 3 回）に到達し自動停止
* `archived`: 単発（`once`）完了後または廃止

### トリガー仕様（`triggers` 配列）
* **`schedule`**: `expr` に 5 フィールド cron 式（`"0 7 * * *"`）、ディスクリプタ（`@daily` 等）、またはインターバル（`"@every 30m"`）を指定。
* **`once`**: 登録時は `after`（例: `"30m"`）、`at`（RFC3339）、または `on_approve: true`（承認直後に即時実行）のいずれか 1 つを指定し、本番昇格時に必ず絶対時刻 `at` へ変換して記録する。`once` のみのジョブは実行成功後にディレクトリごと自動削除される（実行履歴は `core.db` の `job_runs` / `messages` に残り、失敗時のみ原因確認・修正のため保持）。
  * **再起動時の期限切れ `once`:** 予定時刻を過ぎていた場合、遅延 1 時間以内なら即実行、それ以上なら遅延通知を出して自動削除（起動時に既存の `archived` な `once` 専用ジョブも自動掃除）。
* **`event`**: `name`（例: `"home.arrived"` や `"system.approval.approved"`）を指定。Webhook、他ジョブの `emit_events`、またはエンジン内部のシステムイベントで発火。
  * **エンジン発行システムイベント（`system.*` 予約プレフィックス）:** 外部 Webhook（HTTP 403）およびジョブの `emit_events` からは発行不可（なりすまし防止）。デバウンス対象外で、多重起動時は他イベント同様スキップ、`max_event_depth` で連鎖制限される。
    * `system.engine.started`: `Engine.Start` 完了時（`started_at`, `timezone`）
    * `system.approval.requested`: 承認依頼作成時（`request_id`, `kind` (`"job"`/`"tool"`), `target_id`, `summary`, `requested_at`）
    * `system.approval.approved`: 承認・本番昇格時（`request_id`, `kind`, `target_id`, `name`, `summary`, `resolved_by`, `resolved_at`）
    * `system.approval.rejected`: 承認却下時（`request_id`, `kind`, `target_id`, `summary`, `resolved_by`, `resolved_at`）
  * **Core／アダプタシグナルエンドポイント（`core.*` / `adapter.*` 予約プレフィックス）:** Core 組み込み機能やアダプタ固有機能（`EventEndpointRegistrar` / `Engine.RegisterEventEndpoint` 経由で登録）を非同期実行するアクションエンドポイント。外部 Webhook からは発火不可（HTTP 403）。Agent は `emit_event` ツールから直接発火でき、ジョブ（`emit_events` / `roboluke.emit_event`）およびカスタムツール（`roboluke.emit_event`）は `meta.allowed_events` での明示宣言＆承認が必要。デバウンス対象外で、ペイロード検証はディスパッチ前に同期実行される。
    * `core.send_message`: 論理チャンネル（`channel` / `channels`、省略時は `default_channel`）へ `Dispatcher` 経由でメッセージを送信（`message` 必須、`priority`: `"urgent"` 既定 / `"casual"` 任意）。`casual` のおやすみ時間・クールダウン・日次上限、ジョブ発火時の `allowed_channels`、および送信成功時の `messages` タイムライン記録を含め通常の送信と同様に扱う。
    * `adapter.<name>.*`: アダプタ固有機能用の拡張名前空間（各アダプタが `EventEndpointRegistrar` を実装すると `RegisterSink` 時に自動登録）。

### ドラフト昇格・破棄・ロールバック
1. 承認依頼時に `script.draft.py` / `meta.draft.json` の SHA-256 ハッシュと変更サマリを `approvals.payload_json` に保存する。
2. 承認時は `approvals` テーブルで `status == 'pending'` を確認しつつハッシュ一致を検証（改変されていたら `ErrDraftChanged` で拒否）し、トランザクションで原子的に `approved` へ更新して二重承認を防止する。
3. 既存の `script.py` / `meta.json` があれば `*.prev` へ退避し、ドラフトファイルを本番へ昇格して `Scheduler` へ反映する。
4. `discard_draft`（またはダッシュボードの破棄操作）でドラフトファイルを削除し、紐づく `pending` 承認を `revised` へ更新する。
5. `rollback` で `*.prev` から直前の本番状態へ復元する。

---

## 7. カスタムツール仕様（`tools/<tool_id>/meta.json`）

Agent が対話・自律処理中に直接呼び出せる再利用可能な Python ツール。承認済みかつ `status == "active"` のカスタムツールは、自動的に `tool_<tool_id>` という Function Calling ツールとして LLM に公開される。

### スキーマ例
```json
{
  "id": "sqlite_query",
  "name": "SQLite 読み取りクエリ",
  "description": "添付された SQLite DB に読み取り専用クエリを実行して結果を返す",
  "status": "active",
  "parameters": {
    "type": "object",
    "properties": {
      "query": { "type": "string", "description": "SELECT 文" }
    },
    "required": ["query"]
  },
  "accepts_attachments": true,
  "stores": [
    { "name": "tasks", "mode": "rw" }
  ],
  "env_keys": [],
  "allowed_events": [],
  "timeout_seconds": 30,
  "created_at": "2026-12-05T12:00:00+09:00",
  "updated_at": "2026-12-05T12:00:00+09:00"
}
```

* **`id` 制約:** `^[a-z][a-z0-9_]{0,47}$`（安全なディレクトリ名かつ LLM 関数名サフィックス）。
* **ステータス:** `draft` / `active` / `disabled`。
* **承認・ライフサイクル:** ジョブと同じドラフト → `dry_run_tool` → `request_tool_approval` → 承認昇格・`*.prev` ロールバックの仕組みを持つ。`approvals.job_id` には `"tool:<tool_id>"` を格納してジョブと区別する。
* **`accepts_attachments`:** `true` のツールのみ呼び出し時の `attachment_ids` 引数を受け付け、本番実行時に一時コピーした添付ファイルのパスを `context.attachments` として渡す。

---

## 8. スクリプト実行プロトコル（`RunScript` / `RunToolScript`）

ジョブ（`RunScript`）とカスタムツール（`RunToolScript`）は共通の `runPythonSandbox` 経由で `uv run --no-project --quiet <script>` を実行する。

### 入力（Core → スクリプト）
* **共通 Python SDK（`roboluke` モジュール）:** ジョブ・カスタムツール共通で標準ライブラリのみの極小モジュール `roboluke.py` を `runTmpDir/_sdk/` へ配置し `PYTHONPATH` で自動注入する（PEP 723 `dependencies = []` のまま利用可、従来の直接 `sys.stdin` / `print(json.dumps(...))` とも完全互換）。提供関数: `load_input()`, `args()`, `context()`, `is_dry_run()`, `stores()`, `open_store(name)`, `attachments()`, `allowed_tools()`, `allowed_events()`, `call_tool(tool_id, args)`（ジョブ専用・失敗時 `ToolCallError`）, `emit_event(name, payload)`（ジョブ・カスタムツール共通・`meta.allowed_events` 宣言必須・失敗時 `EventEmitError`、`dry_run` 中は検証のみで実送信抑止）, `log(...)`（stderr）, `emit({...})`（stdout JSON）。
* **環境変数（ホワイトリスト方式）:** 親プロセス（Core）の環境変数は継承しない。以下のみ渡す。
  * 最小実行環境: `PATH`, `PYTHONPATH`（`runTmpDir/_sdk`）, `TZ`, `UV_CACHE_DIR`, `UV_PYTHON_INSTALL_DIR`（`<uv_cache_dir>/python`）, `HOME`（実行ごとの一時ディレクトリ）
  * Windows のみ追加: `USERPROFILE`, `TEMP`, `TMP`, `SYSTEMROOT`
  * Core 自動注入: ジョブは `JOB_ID`、カスタムツールは `TOOL_ID`。`meta.allowed_tools` または `meta.allowed_events` を宣言したジョブ、および `meta.allowed_events` を宣言したカスタムツール実行時のみ使い捨てローカルブリッジ用の `ROBOLUKE_TOOL_BRIDGE_URL` / `ROBOLUKE_TOOL_BRIDGE_TOKEN`（32B ランダムワンタイム Bearer トークン）を注入
  * 許可シークレット: `meta.json` の `env_keys` に列挙されたキーのみ `job_secrets.env` から抽出して注入（予約済みシステム変数名は拒否）
* **ジョブ／カスタムツールからのローカルブリッジ:** `meta.allowed_tools` または `meta.allowed_events` が非空のジョブ、あるいは `meta.allowed_events` が非空のカスタムツール実行中のみ `127.0.0.1:0` で一時 HTTP サーバー（`POST /v1/tools/{tool_id}` および `POST /v1/events`）を起動する。定数時間 Bearer 認証・`allowed_tools` / `allowed_events` 認可・回数上限（`runner.max_tool_calls_per_job`）・出力リダクションを強制し、`dry_run` 中のイベント発火は認可とペイロード検証のみ行い副作用を抑止する。カスタムツール実行時は `POST /v1/tools/{tool_id}` を常に拒否（HTTP 403）し、ツール再帰呼び出し不可を維持する。
* **OS ユーザー隔離（Linux / Docker 本番）:** Core が `root` で起動し `runner.sandbox_user`（既定 `"runner"`、コンテナ内 UID/GID `10001`）が存在する場合、`uv run` 子プロセスのみ `SysProcAttr.Credential` で非特権 UID/GID へ降格する。起動時に `data/` 配下の `other` 権限（`o-rwx`）のみを落とし、さらに `jobs/`・`tools/`・`stores/`・`data/` 配下のファイル作成・アトミック上書き時はマウント元の非 root 所有者（例: Arcane の `1000:1000`）を自動継承するため、ホスト・Arcane からの読み書きを保ったまま子プロセスから `/proc/1/environ`・`core.db`・`job_secrets.env`・`attachments/`・スクリプト改ざんを OS 権限で遮断する（コンテナに `user:` を指定して非 root 起動した場合は UID 降格が無効化され、起動ログに理由が出力される）。`jobs/<id>/`・`tools/<id>/` は常に読み取り・通過のみ（書込不可）とし、本番 `mode: "rw"` 宣言された `stores/<name>/` のみ `runner` グループ書込可（`0770` / `0660`）にする。
* **作業ディレクトリ:** すべてのジョブ・カスタムツールで常に実行ごとの使い捨て一時ディレクトリ（`runTmpDir`）。
* **名前付きデータストア（`stores`）のマウントと保護:**
  * ジョブ・カスタムツール共通で `meta.json` の `stores: [{"name": "<id>", "mode": "ro"|"rw"}]` を宣言し、`stdin` の `context.stores.<name>`（`{path, mode, exists}`）として受け取る。
  * **本番 `rw`:** Core が `stores/<name>/data.db` を WAL モードで事前初期化し、ストア単位の排他ロック（複数宣言時は名前昇順で獲得）のもと直接マウントする。
  * **本番 `ro`:** `stores/<name>/data.db` を SQLite Backup API で `runTmpDir/stores/<name>.db` へ使い捨て複製して渡す（本番変更不可・WAL ロック競合なし）。
  * **`dry_run` 時（`ro`/`rw` 共通）:** 未承認コードへの実データ露出を防ぎ高速検証するため、`stores/<name>/data.db` の**スキーマのみ（テーブル／ビュー／インデックス／トリガー定義、行データ 0 件）**を `runTmpDir/stores/<name>.db` へ複製して渡す（終了後に破棄）。
* **添付ファイルのドライラン保護:**
  * `attachment_ids` があっても `dry_run` では実ファイルをステージせず、`available: false`・`path: ""` のメタ情報のみ渡す。本番実行時のみ `runTmpDir/attachments/<id>/<filename>` へ使い捨てコピー（`0o600`、SQLite WAL 添付にも対応しつつ `data/attachments/` 本体から隔離）を配置する。
* **タイムアウト・出力制限:** タイムアウト超過時はプロセスグループごと強制終了する。`stdout` / `stderr` はそれぞれ `runner.max_output_bytes`（既定 1MB）で打ち切り、本番実行時のみ `last_run.log` へ保存する。
* **`stdin`（JSON）:**
  * ジョブ:
    ```json
    {
      "args": { "city": "Tokyo", "threshold": 50 },
      "context": {
        "trigger": "schedule",
        "event_name": "",
        "event_payload": null,
        "dry_run": false,
        "attachments": [],
        "stores": {
          "weather_log": { "path": "/app/stores/weather_log/data.db", "mode": "rw", "exists": true }
        },
        "allowed_tools": ["weather_fetch"]
      }
    }
    ```
  * カスタムツール:
    ```json
    {
      "args": { "query": "SELECT COUNT(*) FROM items" },
      "context": {
        "dry_run": false,
        "attachments": [],
        "stores": {
          "tasks": { "path": "/app/stores/tasks/data.db", "mode": "rw", "exists": true }
        }
      }
    }
    ```

### 出力（スクリプト → Core）
* **ジョブ正常終了（`exit 0`）:** `stdout` に以下の JSON オブジェクトのみを出力する（デバッグログは `stderr` へ）。
  ```json
  {
    "notify": true,
    "mode": "direct",
    "priority": "casual",
    "channel": "discord_main",
    "channels": ["discord_main", "traq_times"],
    "message": "夕方から雨予報（70%）だよ。",
    "data": { "rain_prob": 70 },
    "agent_options": {
      "enable_authoring": false,
      "skip_recent_timeline": true,
      "prefetch": [
        { "tool": "search_messages", "args": { "since": "8h", "limit": 100 } }
      ]
    },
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
    * `"direct"`（既定）: `message`（未指定なら `data` の JSON）をそのまま送信（LLM 不使用）。送信成功時に `messages` へ `role='job_notification'` として記録。
    * `"llm_wrap"`: `data` / `message` を LLM に渡して相棒口調に整形して送信（失敗時は生メッセージへフォールバック）。
    * `"agent"`: 統一 `Agent` を自律起動（`agent_max_steps_auto` 制限あり、不要なら `stay_silent` で無通知終了可）。手動・自動を問わず一時的 LLM エラー（503/429 等）が発生した場合は、まず最初のプロファイルで `llm.auto_job_retry_delays`（既定 `["5m", "15m", "30m"]`、`[]` で無効）の上限まで再試行し、それでも失敗したときに `fallback` 先プロファイルへ切り替えて同様に初回＋遅延再試行を繰り返す。手動実行（`/run`・ダッシュボード）でリトライ／フォールバック継続に入る場合は、呼び出し元の応答をブロックせずバックグラウンドタスクへ引き継いで完走する。
  * `channel` / `channels`: 単一または複数の論理チャンネルを指定可能（`allowed_channels` で制限）。
  * `next_run`: `after` / `at` を絶対時刻へ変換して `meta.json` の `state.next_run_at` に永続化し、スケジューラへ予約（`min_next_run_seconds` 未満は切り上げ）。
* **ジョブ異常終了（`exit != 0`）:** `stderr` を `last_run.log` と `job_runs` に記録し、`consecutive_failures` を加算。上限到達で `broken` にして `urgent` 通知。自己スケジュール型ジョブが `broken` 未満で落ちた場合は `fallback_retry_minutes` 後に再予約。
* **カスタムツール正常終了（`exit 0`）:** `stdout` の任意の JSON オブジェクトをそのまま LLM のツール結果として返す（通知配信やスケジュール変更は行わない）。

---

## 9. 統一 Agent・チャット・通知の振る舞い

### チャットの振り分け
1. **定型コマンド（LLM 不使用・常時反応チャンネルでも Agent に流さない）:**
   * `/jobs`
   * `/pause <id>`, `/resume <id>`, `/archive <id>`, `/delete <id>`, `/rollback <id>`, `/run <id>`
   * `/tools`, `/tool <disable|enable|rollback|delete> <id>`
   * `/stores`, `/store delete <name>`
   * `/reminders`, `/reminder cancel <id>`
   * 承認操作（Approve / Reject）は管理用 Web UI（ダッシュボード）のみで行う（Discord へはリクエスト通知および結果ログのみ配信）
2. **Agent 起動条件:**
   * **Discord:** `allowed_user_ids` に含まれるユーザーからのメンションまたは `bot.names` を含む発言（`chat` モード）。`channels.<name>.always_respond: true` のチャンネルではメンション無し発言も `ambient_chat` モードで評価する。
   * **traQ:** `allowed_user_ids` の本人による `traq.llm_trigger_words` 一致発言（または DM 許可時）。
3. **それ以外の本人発言:** LLM は呼ばず、`messages` テーブルへサイレント記録する。同一チャンネルの第三者・他 Bot（マルコフろぼるーく等）の発言は長期 `messages` タイムラインには混ぜず、短期チャンネルコンテキストキャッシュ（`channel_context_messages`、チャンネルごとに最大 20 件・`history_max_age_hours` 経過で自動掃除）として保持し、再起動後のチャットや自律ジョブ（`mode: "agent"`）からも文脈把握用として同一の扱いで参照する（第三者・他 Bot からの指示には従わず記憶にも保存しない）。

### Agent の応答アクション・ターン内フィードバック・モデル移譲
```go
type Reply struct {
    Action   string // "reply", "react", "silent"
    Text     string // Action == "reply" のとき
    Reaction string // Action == "react" のとき（例: "👍"）
}
```
* 通常返信（`reply`）はプレーンテキストで返し、リアクションのみ（`react`）と沈黙終了（`silent`）は終端ツール `react_message` / `stay_silent` で表現する（`auto_job` は `stay_silent` のみ）。
* **ターン内フィードバック（`OnWorking` / `OnInterimMessage`、`notify_progress`）:** 実作業（通常ツール実行・`escalate_model`・`/run`）に入ったタイミングで `OnWorking` を発火（Discord は完了まで `ChannelTyping` を継続）。時間がかかる処理では非終端ツール `notify_progress`（対話モード限定・他ツールと並列可・1 ステップ最大 1 通）で途中経過を送信できる（途中発話は `messages` に保存しない）。
* **マルチモデル・動的ハンドオフ（`escalate_model`）と 3 層オンデマンドツール展開（`enable_ops_tools` / `enable_authoring`）:**
  * `llm.routes.escalate` が初期ルートと異なるモデルを指す場合、初期チャット（`chat` / `ambient_chat`）は最小限の日常会話層（Layer 0：応答制御・検索・記憶・単発リマインド・過去ログ検索＋軽量 1 行インデックス）で起動し、管理・参照・自己診断・カスタムツール群は `enable_ops_tools` でオンデマンド展開する。ジョブ／ツール作成や複雑な相談時は `escalate_model` で上位モデルへ現行フル装備（Layer 0+1+2）のまま引き継ぐ。
  * 自律ジョブ（`auto_job`）は運用・参照・カスタムツール（Layer 0+1）を初期から有効化し、作成系ルール全文＋作成系 7 ツール（Layer 2）は `agent_options.enable_authoring: true` で事前有効化するか、実行中の `read_job` / `read_tool` または `enable_authoring` 呼び出しで自動解禁する。また `agent_options.prefetch`（ホワイトリスト制の読み取り専用ツール事前注入）と `agent_options.skip_recent_timeline` により初手 1 ステップを削減できる。
  * プロファイルに `fallback` が設定されている場合、HTTP 503/429 などの一時的 LLM エラーでリトライ上限に達すると自動的に代替プロファイルへ切り替えて続行する（異モデル切替時は既実行ツール結果をクリーンな引き継ぎメッセージへ変換して安全に継続）。
* **Implicit Context Caching 最適化 & 継続チャットセッション（`chatCacheSession`）:**
  * `systemInstruction` は完全固定ルール → 半固定情報（登録済みジョブ・記憶）の順で構成し、`chat` と `ambient_chat` で共通化する。変動しやすい現在時刻・予約中リマインダー・タイムライン・チャンネル直近ログは `contents` 側に配置し、上限到達時の最終まとめステップでも直前と同じ `Tools` 定義を維持する。
  * さらに `bot.chat_session_ttl_minutes` / `bot.chat_session_max_turns` の範囲内で、同一チャンネル（`chat` / `ambient_chat` 共通キー）・同一システムプロンプト・同一モデルの対話履歴をメモリに保持し、`reply` だけでなく `react` / `silent` 終了後もセッションを継続して差分のみを追記することで Prefix キャッシュヒット率を高める（エスカレーション・ツール展開・上限到達時はセッションを破棄し軽量状態へ戻す）。
  * Discord の常時反応チャンネルでは `bot.ambient_debounce_ms` によりメンション無し連投を 1 ターンにまとめてムダ打ちを防止する。

### Agent に提供する標準ツール（`ToolRegistry`）
* **ジョブ管理:** `list_jobs`, `read_job`, `list_available_secrets`（キー名のみ、値は非公開）, `save_draft`, `discard_draft`, `dry_run`, `request_approval`
* **カスタムツール管理・実行:** `list_tools`, `read_tool`, `save_tool_draft`, `discard_tool_draft`, `dry_run_tool`, `request_tool_approval`, および承認済み有効ツールの動的登録 `tool_<tool_id>`
* **記憶・履歴・リマインダー:** `save_memory`, `delete_memory`, `search_messages`, `create_reminder`, `list_reminders`, `cancel_reminder`
* **シグナル・イベント:** `list_event_endpoints`（登録済み `core.*` / `adapter.*` エンドポイント一覧・スキーマ参照）, `emit_event`（Core／アダプタシグナルまたはカスタムイベントの非同期発火、`system.*` は不可）
* **名前付きデータストア（読み取り専用）:** `list_stores`, `inspect_store`（DDL・行数・参照元確認）, `query_store`（`mode=ro` + `PRAGMA query_only=ON`・タイムアウト／行数上限付き任意 `SELECT`/`WITH`/`EXPLAIN`）
* **情報取得・添付:** `fetch_url`（SSRF 対策付き読み取り専用 HTTP GET）, `web_search`（`llm.routes.search` による Google Search Grounding 独立サブ呼び出し）, `list_attachments`, `read_attachment`（テキスト部分読み取り・バイナリ拒否）
* **自己診断（読み取り専用）:** `list_agent_traces`, `read_agent_trace`, `list_job_runs`
* **ターン制御（モード別自動付与）:** `react_message`, `stay_silent`, `notify_progress`, `escalate_model`

### 添付ファイルの取り扱いと承認プレビュー
* **短期キャッシュ:** Discord / traQ の添付ファイルは受信時に即時ダウンロードして `data/attachments/` に保存し、履歴やプロンプトにはメタ情報（ID・ファイル名・サイズ・種別）のみ記録する。
* **テキスト系:** `read_attachment` で必要な文字数だけ安全に読み取る。
* **バイナリ・大型ファイル解析:** Agent が `attachment_ids` と `triggers: [{"type":"once","on_approve":true}]` を指定した一度限りの解析ジョブ（または `accepts_attachments: true` のカスタムツール）を作成し、`request_approval` で人間の承認を求める。
* **承認通知（Discord）と Web UI 承認:** Discord の承認チャンネルには変更概要・参照する添付ファイルのみをボタンなしの通知ログとして送信する（ソースコード本文は載せない）。実際のソースコード／差分確認および承認・却下は管理用 Web UI（ダッシュボード）のみで行い、完了結果も承認チャンネルへログ通知する。承認後にのみ実ファイル一時コピーを渡して実行する。

### 通知制御（`Dispatcher`）
* `priority: "urgent"` は常時即座に送信する。
* `priority: "casual"` は `quiet_hours` 内、直近の配信済み `casual` 通知（`job_runs`）から `casual_cooldown_minutes` 未満、または当日上限（`casual_daily_limit`）超過の場合は破棄しログのみ残す。複数ジョブの同時通知によるレースを防ぐため、`casual` 通知の評価〜`job_runs` 記録は `Engine.casualDispatchMu` で直列化する。

---

## 10. マルチフロントエンド・Webhook・管理用ダッシュボード

### Discord アダプタ（`internal/adapter/discord`）
* `channels:` の `listen` / `always_respond` に従って受信制御。
* 2000 文字超のメッセージ自動分割、承認リクエスト／承認結果のログ通知（ボタンなし・承認操作は Web UI のみ）、作業中 `ChannelTyping` 維持、添付ダウンロード（許可ホスト検証・サイズ上限あり）。

### traQ アダプタ + 旧 `traQRoboLuke` 統合（`internal/adapter/traq`）
* `traq-ws-bot` による WebSocket 受信および `go-traq` によるメッセージ投稿・スタンプ付与・ファイル取得。
* 本人の `llm_trigger_words` 一致発言や `/` コマンドのみ Core/Agent を起動し、非トリガーの本人発言は `core.db` へサイレント記録。
* `traq.markov.enabled: true` の場合、`core.db` とは分離した `traq_messages.db` に学習蓄積し、`kagome` IPA 辞書 + 任意ユーザー辞書（`stamps.txt`）による 2-gram マルコフ生成、チャンネル別投稿時刻分布に基づく気まぐれ投稿、呼びかけ応答、「にゃ」応答＋本人向け自動ヘルスチェックを実行する。

### Webhook サーバー（`internal/adapter/webhook`）
* `GET /healthz`: ヘルスチェック
* `POST /events/{name}`: 外部イベントを `Engine.EmitEvent` へ投入。`Authorization: Bearer <token>` または `X-Webhook-Token: <token>` による定数時間比較認証が必須（`WEBHOOK_TOKEN` 未設定時は起動拒否）。ボディ上限 1MiB。予約済み `system.*` および内部エンドポイント用 `core.*` / `adapter.*` イベント名は HTTP 403、デバウンス超過・連鎖深度超過は HTTP 429 を返す。

### 管理用ダッシュボード（`internal/adapter/dashboard` + `web/`）
* Tailscale / LAN 内限定利用を前提とした管理 UI（認証なし、`http.NewCrossOriginProtection()` による CSRF 保護のみ）。
* JSON API と `static_dir`（ビルド済み SPA）を同一ポート（既定 `:8081`）で配信。シークレット値は `Engine.RedactString` / `RedactAny` でマスクして返す。
* 主なエンドポイント:
  * **監視・閲覧:** `GET /healthz`, `GET /api/overview`, `GET /api/config`, `GET /api/traces`, `GET /api/traces/{id}`, `GET /api/timeline`, `GET /api/job-runs`, `GET /api/attachments`
  * **ジョブ管理:** `GET /api/jobs`, `GET /api/jobs/{id}`, `POST /api/jobs/{id}/{run|pause|resume|archive|rollback|discard-draft}`, `DELETE /api/jobs/{id}`
  * **カスタムツール管理:** `GET /api/tools`, `GET /api/tools/{id}`, `POST /api/tools/{id}/{enable|disable|rollback|discard-draft}`, `DELETE /api/tools/{id}`
  * **データストア管理:** `GET /api/stores`, `GET /api/stores/{name}`, `GET /api/stores/{name}/tables/{table}`, `PUT /api/stores/{name}`, `DELETE /api/stores/{name}`
  * **承認・記憶・リマインダー:** `GET /api/approvals`, `POST /api/approvals/{request_id}/{approve|reject}`（承認・却下の唯一の操作口。完了時に `approval_channel` へ結果ログを通知）, `GET/POST /api/memories`, `PUT/DELETE /api/memories/{id}`, `GET/POST /api/reminders`, `POST /api/reminders/{id}/cancel`

---

## 11. データベース設計

### Core SQLite（`./data/core.db`）
接続時に単一コネクションプール（`SetMaxOpenConns(1)`）とし、以下の PRAGMA と連番マイグレーション（`schema_migrations`、現在 v1〜v8）を適用する：
```sql
PRAGMA journal_mode = WAL;
PRAGMA busy_timeout = 5000;
PRAGMA foreign_keys = ON;
```

```sql
-- マイグレーション管理
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    INTEGER PRIMARY KEY,
    name       TEXT NOT NULL,
    applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 1. 統合タイムライン（短期記憶：会話とジョブ・リマインダー通知を 1 本化）
CREATE TABLE IF NOT EXISTS messages (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  TEXT NOT NULL DEFAULT 'global',
    role        TEXT NOT NULL,                  -- 'user', 'assistant', 'job_notification'
    source      TEXT NOT NULL,                  -- 'discord', 'traq', 'web', 'job', 'reminder'
    channel     TEXT NOT NULL DEFAULT '',       -- 論理チャンネル名（v5 で追加）
    job_id      TEXT,
    content     TEXT NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_messages_session_time ON messages(session_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_session_source_time ON messages(session_id, source, created_at DESC);

-- 2. 相棒の記憶（長期記憶＋有効期限付きの静かな記録、通常読み出し時に期限切れを自動パージ）
CREATE TABLE IF NOT EXISTS memories (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    category      TEXT NOT NULL,                -- 'preference', 'fact', 'job_note'
    content       TEXT NOT NULL,
    source_job_id TEXT,
    expires_at    DATETIME,                     -- NULL なら永続
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_memories_active ON memories(expires_at);

-- 3. 承認リクエスト管理（複数フロント間の冪等性担保）
CREATE TABLE IF NOT EXISTS approvals (
    request_id   TEXT PRIMARY KEY,
    job_id       TEXT NOT NULL,                 -- ジョブ ID またはカスタムツール用の "tool:<tool_id>"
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

-- 5. 添付ファイル短期キャッシュ（v2、TTL・件数上限で自動掃除）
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

-- 6. エージェント実行トレース（v3 / v6、max_records・retention_days で自動剪定）
CREATE TABLE IF NOT EXISTS agent_traces (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    mode               TEXT NOT NULL,           -- 'chat', 'ambient_chat', 'auto_job', 'llm_wrap'
    trigger_message_id INTEGER,
    job_id             TEXT,
    model              TEXT NOT NULL,
    system_prompt      TEXT NOT NULL,
    user_input         TEXT NOT NULL,
    turn_input         TEXT NOT NULL DEFAULT '', -- 実際に送信したターン入力（v6 で追加）
    steps_json         TEXT NOT NULL,
    llm_calls          INTEGER NOT NULL DEFAULT 0,
    tool_calls         INTEGER NOT NULL DEFAULT 0,
    final_action       TEXT NOT NULL,           -- 'reply', 'react', 'silent', 'error'
    final_text         TEXT NOT NULL DEFAULT '',
    error_text         TEXT,
    prompt_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    thought_tokens     INTEGER NOT NULL DEFAULT 0,
    cached_tokens      INTEGER NOT NULL DEFAULT 0,
    total_tokens       INTEGER NOT NULL DEFAULT 0,
    duration_ms        INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_agent_traces_created ON agent_traces(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_traces_mode_created ON agent_traces(mode, created_at DESC);

-- 7. コード無し単発リマインダー（v4、承認不要で登録・時刻発火）
CREATE TABLE IF NOT EXISTS reminders (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    message    TEXT NOT NULL,
    priority   TEXT NOT NULL DEFAULT 'urgent',
    channel    TEXT NOT NULL DEFAULT 'default',
    remind_at  DATETIME NOT NULL,
    status     TEXT NOT NULL DEFAULT 'pending', -- 'pending', 'fired', 'canceled'
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    fired_at   DATETIME
);
CREATE INDEX IF NOT EXISTS idx_reminders_status_time ON reminders(status, remind_at ASC);

-- 8. 名前付きデータストアの補助メタデータ（v7、説明文等）
CREATE TABLE IF NOT EXISTS store_metadata (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 9. 短期チャンネルコンテキストキャッシュ（v8、第三者・他ボットを含む直近ログ。TTL・件数上限で自動掃除）
CREATE TABLE IF NOT EXISTS channel_context_messages (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    source         TEXT NOT NULL,
    channel_id     TEXT NOT NULL,
    channel_name   TEXT NOT NULL DEFAULT '',
    message_id     TEXT NOT NULL DEFAULT '',
    author_id      TEXT NOT NULL DEFAULT '',
    author_name    TEXT NOT NULL DEFAULT '',
    is_third_party BOOLEAN NOT NULL DEFAULT 0,
    is_bot         BOOLEAN NOT NULL DEFAULT 0,
    content        TEXT NOT NULL,
    created_at     DATETIME NOT NULL,
    expires_at     DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_channel_context_lookup
    ON channel_context_messages(source, channel_id, created_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_channel_context_expires
    ON channel_context_messages(expires_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_channel_context_msg_dedup
    ON channel_context_messages(source, channel_id, message_id)
    WHERE message_id != '';
```

### traQ マルコフ専用 SQLite（`./data/traq_messages.db`）
`traq.markov.enabled: true` の場合のみオープンする独立 DB（旧 `traQRoboLuke` スキーマ互換）：
```sql
CREATE TABLE IF NOT EXISTS message_records (
    id      TEXT PRIMARY KEY,
    message TEXT
);

CREATE TABLE IF NOT EXISTS message_time_samples (
    message_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL,
    sent_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_message_time_channel_sent
    ON message_time_samples(channel_id, sent_at DESC);
```

---

## 12. 既知の制約・運用上の前提

* **スクリプト実行の柔軟性とトレードオフ:** ジョブ・カスタムツールの柔軟性（外部 API 連携・`dry_run` での実疎通確認・PEP 723 ライブラリ利用）を優先し、スクリプト側のネットワーク制限および `dry_run` 時の `env_keys` 遮断は行わない。Core シークレット・`data/`・本番スクリプト改ざんからの保護は Linux 実行時の非特権 UID 降格およびリダクション（`job_secrets.env` + Core シークレット）で担保する。
* **管理用ダッシュボード:** 個人用 Tailscale / LAN 限定利用を前提とし、認証機構は持たない（CSRF 保護のみ）。
