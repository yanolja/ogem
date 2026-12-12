[English](../../README.md) | [한국어](./README.ko.md) | **日本語** | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem は **Go 1.26+** で実装された高性能・単一静的バイナリのエンタープライズ AI ゲートウェイです（RAM 約 25 MB、コールドスタート 20 ms 未満、Python/Prisma 不要）。**3系統の統合インバウンドプロトコル**（OpenAI + OpenRouter `/api/v1/*` + WebSocket `/v1/responses`・`/backend-api/codex/responses`、Anthropic Messages + Vertex AI バッチ、Google Gemini `v1beta`）、**MCP ゲートウェイ**、**137 の組み込みプロバイダー**（ネイティブ 17 + プリセット 120 + カスタム + アカウント別 HTTP/SOCKS5 プロキシ隔離 `provider_credentials` + オプトイン OAuth プール）、**組込み SQLite（WAL）＆ PostgreSQL（`pgx/v5`）**永続化、**5 ロール RBAC**・OIDC SSO・SHA-256 ハッシュチェーン監査ログ・AES-256-GCM/KMS エンベロープ暗号化、そして Brotli 事前圧縮（`<100 KiB`）**React 19 ワークベンチ＆ RBAC 管理コントロールプレーン（`/#/admin`）**を 1 バイナリに統合しています（**100% Apache 2.0・ペイウォールなし**）。

![Ogem Web ワークベンチ: 1 つのプロンプトで 3 モデルの応答・レイテンシ・トークン・コストを並列比較](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 機能・特性 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **ランタイム・永続化** | 単一静的バイナリ（約 25 MB RAM・<20 ms 起動）、純 Go **SQLite（WAL）** + **PostgreSQL（`pgx/v5`）**、`ogem run`、`ogem serve --watch`、組込み Go `gateway` | Python + Postgres + Prisma | ホスト型 SaaS 専用 | 軽量 Go バイナリ + `sdk/cliproxy` |
| **3系統インバウンド API** | **OpenAI**（`/v1/*`, `/api/v1/*`, HTTP・WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS）+ **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 一部アダプター | OpenAI + Anthropic ベータ | OpenAI + Claude/Gemini CLI |
| **プロバイダー・資格情報プール** | **137 標準**（ネイティブ 17 + プリセット 120 + カスタム）、`<PROVIDER>_API_KEYS` `KeyPool`、アカウント別 `provider_credentials`（HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`）、オプトイン `oauth_pool`（`ogem login`） | 約 110 の Python SDK ラッパー / 手動構成 | ホスト型カタログ | 個人向け CLI / OAuth プール |
| **スマートルーティング・高信頼性** | `ogem/auto`、`fill_first`・`usage_based`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`、インライン `model(high\|16384\|none)` + 思考サニタイザ、`context_window`/`content_policy` フォールバック、モデル別クールダウン、`prompt_cache_key`・圧縮耐性セッション親和性、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap` 切替、`residency_groups`、ヘッジ、3状態ブレーカー | 基本フォールバック・タグ | ネイティブ（`openrouter/auto`、バリアント、`provider`） | アカウント切替 + エイリアス + ペイロード規則 |
| **RBAC・管理 UI・MCP・ガードレール** | **React 19 ワークベンチ＆ RBAC `/#/admin`**（`<100 KiB` br/gzip）+ 内蔵 `/admin`、5 ロール RBAC + OIDC SSO + `SessionManager` 即時失効 + JWT、MCP `2025-11-25`、統合ガードレール + `ContentFilter` + Bedrock `ApplyGuardrail`・HF モデレーション、SSE PII 秘匿 | SSO・RBAC・ガードレール・MCP・UI 有償 | ホスト型 UI + 基本モデレーション | 非対応 |
| **キャッシュ・監査・テレメトリ** | Valkey/Redis セマンティック + SSE ストリーム再生 + 埋め込みキャッシュ、バッチ `SpendLogs`、SHA-256 ハッシュチェーン `AuditLogs`（`/admin/api/audit/verify`）+ ES/OCSF/Webhook/syslog、エラー専用秘匿 `diagnostics` スプール、定期 `remote_pricing` 同期、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL、`usage_callback`、アラート | 外部 Redis; 監査ログ有償 | ホスト型 UI + `/v1/generation`, `/v1/credits` | 基本ログ |
| **セキュリティ・ライセンス** | **100% Apache 2.0・ペイウォールなし**（フェイルクローズド `auth.Gate`、AES-256-GCM ＆ Vault/ローカル KMS 暗号化、統合 `utils/safenet` SSRF 対策（WS 含む）） | SSO・RBAC・KMS・監査ログ有償 | マネージド SaaS 手数料 | オープンソース |

---

## 主な特徴

- **ゼロ設定起動・自動リロード＆組込み Go SDK**: 環境変数のみで即起動（`--detect-local` で Ollama/LM Studio/vLLM/SGLang 検出）、`ogem serve --watch`（`fsnotify`）で設定編集や Kubernetes ConfigMap 切替を自動ホットリロード、`ogem migrate` / `ogem env` / `ogem run -- claude` / `github.com/yanolja/ogem/gateway` で既存環境へ即統合できます。
- **SQL 永続化・5 ロール RBAC＆React 19 コントロールプレーン（`/#/admin`）**: 純 Go **SQLite（WAL）**（`CGO_ENABLED=0`）または **PostgreSQL（`pgx/v5`）**で `Organizations → Teams → Users → Virtual Keys`（猶予期間付きローテーション・ブロック/解除・予算リセット）、バッチ `SpendLogs`、改ざん検知可能な SHA-256 ハッシュチェーン `AuditLogs`（`/admin/api/audit/verify`）を永続化。5 ロール RBAC（`platform_admin` / `org_admin` / `team_admin` / `viewer` / `service_account`）、OIDC `group_role_mapping`/`admin_emails`、`SessionManager` 即時ログアウト＆管理者強制失効、外部 `JWT`、事前圧縮（`<100 KiB`）React 19 `/#/admin` UI を備えます。
- **3系統プロトコル＆コーディング CLI 高信頼性**: OpenAI（`/v1/*`・`/api/v1/*`・`/v1/realtime` WS・**WebSocket `/v1/responses` ＆ `/backend-api/codex/responses`** 直接リレー＋HTTP/SSE ブリッジ）、Anthropic `/v1/messages`（Vertex AI バッチ対応）、Gemini `/v1beta/*`、Streamable-HTTP MCP（`/v1/mcp`）に対応。HTTP-200 `StreamBootstrapBuffering` 過負荷フェイルオーバー、SSE・非ストリーム `keepalive`、宣言的 JSON パス `payload_rules`（`default`/`override`/`replace`/`filter`）、エラー専用秘匿 `diagnostics` スプール、SSRF 保護付き定期 `remote_pricing` LiteLLM JSON 同期を搭載します。
- **137 プロバイダー・高機能資格情報プール＆スマートルーティング**: ネイティブ 17 種（統合 Vertex AI Gemini+Claude、Bedrock `ApplyGuardrail`、HuggingFace モデレーション、ElevenLabs、Deepgram、BFL FLUX、IBM watsonx.ai）+ 120 プリセット + アカウント別 `provider_credentials`（HTTP/HTTPS/SOCKS5 `proxy_url`、`headers`、`prefix`、`excluded_models`、`priority`、`weight`）+ オプトイン `oauth_pool`（既定無効、AES-256-GCM 暗号化保存、クラッシュ耐性リフレッシュジャーナル、最小ヒープ事前更新、`ogem login`）。`ogem/auto`、`fill_first`・`usage_based`、`context_window`/`content_policy` フォールバック、モデル別クールダウン、`prompt_cache_key`・圧縮耐性セッション親和性、インライン `model(high|16384|none)` + クロスプロバイダー思考サニタイザ、`residency_groups`、ヘッジ、3状態ブレーカーをサポートします。
- **ゼロトラストセキュリティ・キャッシュ＆可観測性**: AES-256-GCM ＆ KMS エンベロープ暗号化（`LocalEnvelopeKMS`、HashiCorp Vault Transit、HTTP KMS）、統合 `utils/safenet` SSRF 防御（WS 含む）、統合ガードレール + `ContentFilter` + SSE PII 秘匿、Valkey/Redis セマンティック・SSE ストリーム再生・埋め込みキャッシュ、Elasticsearch/OCSF/Webhook/syslog/SQL 監査シンク、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL エクスポーター、非同期 `usage_callback`、Slack/JSON アラートを標準搭載します。

---

## クイックスタート: ワンクリック起動＆切り替え

### 1. 1 行インストール & ゼロ設定即起動（`config.yaml` 不要）

```bash
# SHA-256 検証済みの単一静的バイナリを導入（Linux/macOS amd64/arm64）
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# 環境変数のみで即起動（ローカル検出は --detect-local、自動リロードは --watch）
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem serve --watch
# 内蔵 CLI ヘルパー: ogem init | ogem doctor | ogem providers | ogem login <claude|codex|copilot|gemini>
```

### 2. 1 コマンド移行 & コーディングエージェント接続

```bash
# LiteLLM / CLIProxyAPI 設定を 1 コマンド変換（機密キーは .env へ分離し YAML に混入しない）
ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env

# Claude Code / Codex / Gemini CLI / OpenRouter クライアントを 1 行で接続
eval "$(ogem env --target claude-code)"   # codex | gemini-cli | openrouter | cursor | all 対応

# または常駐デーモン不要の一時インプロセスプロキシで即起動（127.0.0.1:0・256-bit セッション鍵隔離）
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem run -- claude
```

### 3. 最初のリクエスト送信 & ワークベンチ / 管理コントロールプレーンを開く

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-5.4-mini", "messages": [{"role": "user", "content": "3状態サーキットブレーカーを 1 文で説明してください。"}]}'
```

`ui_dir` / `OGEM_UI_DIR` 設定時は **`http://localhost:8080/#/admin`** で React 19 ワークベンチ＆ RBAC 管理コントロールプレーン（キー、組織/チーム/ユーザー、コスト・監査チェーン検証、運用）を、単体バイナリでは **`http://localhost:8080/admin`** の組込みコンソールをすぐ利用できます。

> **ローカル開発時の注意:** Ogem はデフォルトで **フェイルクローズド** です（`ALLOW_UNAUTHENTICATED=false`）。認証なし実行はローカル検証時のみ `ALLOW_UNAUTHENTICATED=true` を明示設定してください。

### 4. ワンクリック クラウド・Kubernetes・Docker デプロイ

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **GCP Cloud Run & API ゲートウェイ**: 非 root `USER 10001` コンテナ、`API-KEY` 認証、SQLite/PostgreSQL コントロールプレーン、使用量コールバック対応（[Configuration & Deployment](../configuration.md#5-deployment-options)）。
- **Render** ([`render.yaml`](../../render.yaml)) & **Railway** ([`railway.toml`](../../railway.toml)): `AUTO_DISCOVER=true`・`/healthz` 標準搭載のワンクリックデプロイ。
- **Fly.io** ([`fly.toml`](../../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`。
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`。
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml)): `cp .env.template .env && docker compose up -d`（Ogem + Valkey 8 AOF + Prometheus）。

---

## ドキュメント

以下の詳細リファレンスガイドは **英語（English）** で提供されています。

| ガイド（英語） | 内容 |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | ゼロ設定起動（`scripts/install.sh`、`--detect-local`、`ogem init`/`doctor`/`providers`）、一時実行 `ogem run`、組込み Go `gateway`、OpenRouter（`/api/v1/*`）・LiteLLM・CLIProxyAPI からの 1 クリック移行、クラウド/K8s デプロイ、管理コンソール |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI（HTTP・WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS、`/v1/moderations`、`GET /v1/providers`）、`/api/v1/*`、Anthropic `/v1/messages`、Gemini `/v1beta/*`、MCP、仮想キーライフサイクル（`/v1/keys/{id}`）、RBAC `/admin/api/*` コントロールプレーン |
| [Providers & KeyPool](../providers.md) | ネイティブ 17 種（統合 Vertex AI Gemini+Claude、Bedrock `ApplyGuardrail`、HF モデレーション含む）、120 プリセット、`KeyPool`、アカウント別 `provider_credentials`（HTTP/SOCKS5 プロキシ・ヘッダー・プレフィックス・優先度・重み）、オプトイン `oauth-*` プール |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first`・`usage_based`、`ogem/auto`、バリアント＆インライン思考 `model(high\|16384\|none)` + サニタイザ、エラー分類別 `fallbacks`、モデル別クールダウン、`prompt_cache_key`・圧縮耐性セッション親和性、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap`、`residency_groups`、ヘッジ、3状態ブレーカー |
| [Security & Operations](../security-and-operations.md) | SQLite（WAL）・PostgreSQL `database` + バッチ `SpendLogs`、5 ロール RBAC + OIDC SSO + `SessionManager` + `jwt`、AES-256-GCM・Vault/ローカル KMS 暗号化、`utils/safenet` SSRF 対策、統合ガードレール・`ContentFilter`、SHA-256 監査チェーン・SIEM シンク、`diagnostics` スプール、`remote_pricing`、`watch_config`、Valkey セマンティック/ストリーム/埋め込みキャッシュ、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL、`oauth_pool` |
| [Configuration & Deployment](../configuration.md) | ゼロ設定自動検出、CLI サブコマンド（`ogem serve --watch`、`ogem login`）、YAML 設定リファレンス全体、環境変数、SQLite/PostgreSQL/Valkey 永続化、Cloud Run/Render/Railway/Fly.io/Helm/Docker デプロイ |
| [SDKs & Development](../sdks-and-development.md) | 公式 Go / Python / JS・TS SDK、`go test -race ./...`・Lint・セキュリティスキャン、マルチアーキテクチャ Docker ビルド |

---

## ライセンスとコントリビューション

- **ライセンス**: [Apache 2.0 License](../../LICENSE) の下で公開されています。
- **コントリビューション**: Pull Request を作成する前に、[Contributor License Agreement (CLA)](../../CLA.md) および [行動規範（Code of Conduct）](../../CODE_OF_CONDUCT.md) をご確認ください。
