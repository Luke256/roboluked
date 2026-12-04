# roboluked

Raspberry Pi 4（ARM64）上で常駐し、定点観測・情報収集・気配りを自律的に行う個人向けアシスタントです。  
定型処理は LLM を呼ばない軽量な Python スクリプト（`uv run` + PEP 723）に任せ、会話・深掘り・スクリプト生成が必要なときだけ統一 `Agent`（Gemini API）を起動する 2 層構造を採用しています。

設計仕様の詳細は [SPEC.md](./SPEC.md) を参照してください。

---

## 初回セットアップ

1. ランタイムディレクトリと設定ファイルを準備します。

```bash
mkdir -p data jobs uv-cache
cp config.yaml.example data/config.yaml
cp .env.example .env
cp job_secrets.env.example data/job_secrets.env
```

2. `data/config.yaml` を編集します。
   - `discord.allowed_user_ids` / `discord.allowed_channel_ids` に自分の Discord ユーザー ID・チャンネル ID を設定してください。
   - メンション無しでも自動で返信・リアクション・無反応を判断させたいチャンネルがある場合は、`discord.always_respond_channel_ids` にチャンネル ID を設定してください。
   - `discord.notification_channels.default` / `discord.notification_channels.urgent` に通知・承認リクエストの送信先チャンネル ID を設定してください。
   - Webhook（`/events/:name`）を使う場合は `webhook.enabled: true` にし、`.env` に `WEBHOOK_TOKEN` を設定してください（空のままでは起動しません）。

3. `.env` に Core 用のシークレットを設定します。
   - `DISCORD_BOT_TOKEN`: Discord Bot トークン（Message Content Intent を有効化）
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

### 3. Docker Compose での起動

```bash
docker compose up -d --build
docker compose logs -f roboluked
```

---

## Raspberry Pi 4 / Arcane デプロイ手順

1. Pi 4 の USB SSD 上にプロジェクトディレクトリ（例: `/srv/roboluked`）を配置し、初回セットアップ手順どおり `data/config.yaml`・`data/job_secrets.env` を用意します。
2. Arcane の Stacks（Docker Compose）から [compose.yaml](./compose.yaml) を登録します。
   - 永続ボリューム: `./data:/app/data`, `./jobs:/app/jobs`, `./uv-cache:/app/uv-cache`
   - 環境変数: Arcane の Environment 設定（または `.env`）に `DISCORD_BOT_TOKEN`, `LLM_API_KEY`, `WEBHOOK_TOKEN`, `TZ=Asia/Tokyo` を設定します。
   - Webhook を使う場合のみ `compose.yaml` の `ports: - "8080:8080"` を有効化してください（Tailscale / LAN 内限定での公開を推奨）。
3. スタックをデプロイ（Build & Up）すると、`/app/roboluked -config /app/data/config.yaml` が起動します。

### Discord での基本操作

- 定型コマンド（LLM 不使用）: `/jobs`, `/pause <id>`, `/resume <id>`, `/archive <id>`, `/rollback <id>`, `/run <id>`（常時反応チャンネルでも `/` コマンドは Agent に流されません）
- 会話・ジョブ作成: Bot へのメンション、または `bot.names`（既定: `ろぼるーく`, `るーく`）を含む発言で `Agent` が起動し、下書き作成 → ドライラン → 承認ボタン送信までを対話的に行えます。`discord.always_respond_channel_ids` に登録したチャンネルでは、メンション無しでも Agent が返信・リアクション・無反応を自動で判断します。
