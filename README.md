# roboluked

Raspberry Pi 4（ARM64）上で常駐し、定点観測・情報収集・気配りを自律的に行う個人向けアシスタントです。  
定型処理は LLM を呼ばない軽量な Python スクリプト（`uv run` + PEP 723）に任せ、会話・深掘り・スクリプト生成が必要なときだけ統一 `Agent`（Gemini API）を起動する 2 層構造を採用しています。

設計仕様の詳細は [SPEC.md](./SPEC.md) を参照してください。

---

## 初回セットアップ

1. ランタイムディレクトリと設定ファイルを準備します。

```bash
mkdir -p data jobs tools stores uv-cache
cp config.yaml.example data/config.yaml
cp .env.example .env
cp job_secrets.env.example data/job_secrets.env
```

2. `data/config.yaml` を編集します。
   - `channels:` に各フロントエンドの論理チャンネル（`frontend`, `channel_id`, Discord 用 `listen` / `always_respond`）を定義し、`dispatcher.default_channel` / `approval_channel` / `system_log_channel` / `urgent_channel` を設定してください。
   - `discord.allowed_user_ids` に自分の Discord ユーザー ID を設定してください。
   - Webhook（`/events/:name`）を使う場合は `webhook.enabled: true` にし、`.env` に `WEBHOOK_TOKEN` を設定してください（空のままでは起動しません）。

3. `.env` に Core 用のシークレットを設定します。
   - `DISCORD_BOT_TOKEN`: Discord Bot トークン（Message Content Intent を有効化）
   - `TRAQ_BOT_ACCESS_TOKEN`: traQ WebSocket Bot アクセストークン（`traq.enabled: true` の場合必須）
   - `LLM_API_KEY`: Gemini API キー
   - `WEBHOOK_TOKEN`: Webhook 認証トークン（`webhook.enabled: true` の場合必須）

4. （任意）サンプルジョブを配置して動作確認できます。

```bash
cp -r examples/jobs/hello_ping jobs/hello_ping
```

---

## ローカル実行・テスト

前提: Go（最新安定版）および `uv` がインストールされていること。

```bash
# 全テスト実行（Linux / WSL など CGO 有効環境では -race 付きを推奨）
go test -race -count=1 ./...

# ローカル起動
export DISCORD_BOT_TOKEN="..."
export LLM_API_KEY="..."
go run ./cmd/roboluked -config ./data/config.yaml
```

---

## Docker ビルド・動作確認

### 1. イメージビルド

```bash
# 現在のプラットフォーム向けビルド
docker build -t roboluked:local .

# Raspberry Pi 4 (ARM64) 向けマルチアーキテクチャビルド例（buildx）
docker buildx build --platform linux/arm64 -t roboluked:arm64 --load .
```

### 2. コンテナ内での `uv run` サンプルジョブ動作確認

```bash
docker run --rm --entrypoint sh \
  -v "$(pwd)/examples/jobs/hello_ping:/app/jobs/hello_ping:ro" \
  roboluked:local \
  -c 'echo "{\"args\":{\"greeting\":\"テスト\"},\"context\":{\"trigger\":\"manual\",\"dry_run\":true}}" | JOB_ID=hello_ping uv run --no-project --quiet /app/jobs/hello_ping/script.py'
```

JSON 出力が返れば、コンテナ内の `uv` + Python 環境は正常に動作しています。

### 3. Docker Compose でのローカルビルド・起動

リポジトリの [compose.yaml](./compose.yaml) はローカル開発・ビルド確認用（`build: .`・`127.0.0.1` バインド）です。

```bash
docker compose up -d --build
docker compose logs -f roboluked
```

---

## Raspberry Pi 4 / Arcane デプロイ手順

1. Pi 4 の USB SSD 上にプロジェクトディレクトリ（例: `/srv/roboluked`）を配置し、初回セットアップ手順どおり `data/config.yaml`・`data/job_secrets.env` を用意します。
2. Arcane の Stacks（Docker Compose）に [compose.prod.example.yaml](./compose.prod.example.yaml) をベースとした本番用 `compose.yaml` を独立して登録します（リポジトリのローカル開発用 [compose.yaml](./compose.yaml) とは分離して管理）。
   - 永続ボリューム: `./data:/app/data`, `./jobs:/app/jobs`, `./tools:/app/tools`, `./stores:/app/stores`, `./uv-cache:/app/uv-cache`
   - 環境変数: Arcane の Environment 設定（または `.env`）に `DISCORD_BOT_TOKEN`, `TRAQ_BOT_ACCESS_TOKEN`, `LLM_API_KEY`, `WEBHOOK_TOKEN`, `TZ=Asia/Tokyo` を設定します。
   - ポート公開: 管理用ダッシュボード（`:8081`）は認証なし（CSRF 対策のみ）のため、`127.0.0.1:8081:8081` に絞ってホスト側で `tailscale serve --bg 8081` を使うか、Tailscale IP 限定でバインドする構成を推奨します。Webhook を使う場合のみ `:8080` も有効化してください。
3. Private GHCR (`ghcr.io/luke256/roboluked:latest`) を使うため、Arcane の Registry 設定に GitHub PAT（`read:packages` 権限）を登録します。
4. スタックをデプロイ（Pull & Up）すると、`/app/roboluked -config /app/data/config.yaml` が起動します。

### Discord での基本操作

- 定型コマンド（LLM 不使用）: `/jobs`, `/pause <id>`, `/resume <id>`, `/archive <id>`, `/delete <id>`, `/rollback <id>`, `/run <id>`, `/tools`, `/tool <disable|enable|rollback|delete> <id>`, `/stores`, `/store delete <name>`, `/reminders`, `/reminder cancel <id>`（常時反応チャンネルでも `/` コマンドは Agent に流されません）
- 会話・ジョブ作成: Bot へのメンション、または `bot.names`（既定: `ろぼるーく`, `るーく`）を含む発言で `Agent` が起動し、下書き作成 → ドライラン → 承認リクエスト作成（Discord へは通知・ログのみ送信し、承認・却下は管理用 Web UI から実施）までを対話的に行えます。`channels.<name>.always_respond: true` を設定した Discord チャンネルでは、メンション無しでも Agent が返信・リアクション・無反応を自動で判断します。

### マルチフロントエンド（traQ + 旧 traQRoboLuke 統合）

- `config.yaml` のトップレベル `channels:` に論理チャンネル（論理名 → `{frontend, channel_id}`）を定義し、`dispatcher.default_channel` / `approval_channel` / `system_log_channel` / `urgent_channel` で用途ごとの送信先を制御できます。
- ジョブの `meta.json` に `allowed_channels` を指定すると、そのジョブが通知可能な論理チャンネルを制限でき、実行時に `channel` または `channels`（複数配列）で許可リスト内への動的切り替え・同時送信が行えます。
- `traq.enabled: true` で traQ WebSocket Bot が起動し、`traq.llm_trigger_words` に一致する本人の発言（または `/` コマンド）のみ LLM / Core を呼び出します。非トリガーの本人発言は LLM を呼ばずに `core.db` へ記録され、`traq.markov.enabled: true` の場合は旧 `traQRoboLuke` 互換の `messages.db`（`core.db` とは分離）へ学習蓄積しつつ、気まぐれマルコフ投稿・他メンバー応答・「にゃ」自動ヘルスチェックが動作します。

### 管理用ダッシュボード（SolidJS + Vite+ / Go 配信）

- `web/` に SolidJS + Vite+ (`vp`) のフロントエンドプロジェクトを配置し、`Dockerfile` のマルチステージビルドで `/app/web/dist` として単一コンテナイメージに同梱します。
- `data/config.yaml` で `dashboard.enabled: true`（既定ポート `:8081`、`static_dir: "./web/dist"`）を設定すると、`roboluked` が JSON API（`/api/*`）とビルド済み SPA を同一ポートで配信します（Tailscale / LAN 内限定での利用前提・認証なし）。
- 主な機能:
  - **概要**: 本日の LLM 利用量（呼び出し回数・トークン消費・キャッシュ率）、時系列アクティビティ、Dispatcher（おやすみ時間・casual クールダウン）状態、直近エラー
  - **Agent トレース**: `agent_traces` の検索・絞り込み、ステップごとの思考プロセス・ツール入出力 JSON・サブ LLM 呼び出し・System Prompt スナップショットの詳細確認
  - **タイムライン**: Discord / traQ / ジョブ通知 / リマインダーの横断検索、前後コンテキスト表示、起点メッセージから該当 Agent トレースへの直接ジャンプ
  - **管理操作**: ジョブの手動実行・一時停止・再開・ロールバック・アーカイブ・削除、スクリプト・下書き・`last_run.log` 閲覧、カスタムツール管理、名前付きデータストア（`stores`）のスキーマ／テーブル内容閲覧・説明編集・削除、承認リクエストの承認/却下（Web UI 専用・完了時に承認チャンネルへ結果ログを通知）、長期記憶（`memories`）およびリマインダーの作成・編集・削除
- ローカルでフロント開発（HMR）を行う場合:

```bash
# ターミナル 1: Go API を管理専用モードで起動（Discord / traQ / Scheduler は接続しない）
go run ./cmd/roboluked -config ./data/config.yaml -dashboard-only -dashboard-addr 127.0.0.1:8081

# ターミナル 2: SolidJS + Vite+ 開発サーバー（/api を 127.0.0.1:8081 へプロキシ）
cd web && vp dev
```

- ビルド済みバンドルを Go から直接配信して確認する場合:

```bash
cd web && pnpm run build
cd .. && go run ./cmd/roboluked -config ./data/config.yaml -dashboard-only -dashboard-addr 127.0.0.1:8081
```
