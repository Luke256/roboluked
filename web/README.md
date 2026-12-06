# roboluked Web Dashboard

SolidJS + Vite+ (`vp`) で構築した `roboluked` 管理用ダッシュボードのフロントエンドです。

## 開発サーバー（HMR）

```bash
# リポジトリルートで Go API を管理専用モードで起動
go run ./cmd/roboluked -config ./data/config.yaml -dashboard-only -dashboard-addr 127.0.0.1:8081

# web/ で Vite+ 開発サーバーを起動（/api・/healthz を 127.0.0.1:8081 へプロキシ）
cd web
vp dev
```

## チェック・本番ビルド

```bash
vp check       # フォーマット・Lint・型チェック
pnpm run build # dist/ に本番バンドルを出力（Go の dashboard.static_dir から配信）
```
