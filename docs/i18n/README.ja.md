[English](../../README.md) | [한국어](./README.ko.md) | **日本語** | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem は **Go 1.26+** で実装された高性能・単一静的バイナリのエンタープライズ AI ゲートウェイです（RAM 約 25 MB、コールドスタート 20 ms 未満、Python/Prisma 不要）。**3系統の統合インバウンドプロトコル**（OpenAI + OpenRouter `/api/v1/*` + WebSocket `/v1/responses`・`/backend-api/codex/responses`、Anthropic Messages + Vertex AI バッチ、Google Gemini `v1beta`）、**ネイティブクラウド SDK パススルー**（`/bedrock/*`、`/vertex_ai/*`、`/vertex_ai/live`、`/v1beta/live`）、**特化データプレーン API**（Vector Stores/RAG、Videos、OCR、Search、Prompts、Evals）、**エンタープライズ MCP ゲートウェイ**（OAuth 2.1、レガシー SSE、`stdio`、ツールセット、BM25 検索）＆ **A2A エージェントプロキシ**（5種ブリッジ＋HTTP 423 キルスイッチ）、**137 の組み込みプロバイダー**、**SQLite（WAL）＆ PostgreSQL（`pgx/v5`）**永続化、**5 ロール RBAC・OIDC・SAML 2.0 SP・SCIM v2**、**5種クラウドシークレットマネージャー**、**5種ターンキーガードレール**（並列 `during_call`・シャドウモード）、**FinOps FOCUS 1.0 ＆ 10種可観測性シンク**、そして Brotli 事前圧縮（`<100 KiB`）**React 19 ワークベンチ＆ RBAC 管理コントロールプレーン（`/#/admin`）**を 1 バイナリに統合しています（**100% Apache 2.0・ペイウォールなし**）。

![Ogem Web ワークベンチ: 1 つのプロンプトで 3 モデルの応答・レイテンシ・トークン・コストを並列比較](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 機能・特性 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **ランタイム・永続化** | 単一静的バイナリ（約 25 MB RAM・<20 ms 起動）、純 Go **SQLite（WAL）** + **PostgreSQL（`pgx/v5`）**、`ogem run`、`ogem serve --watch`、組込み Go `gateway` | Python + Postgres + Prisma | ホスト型 SaaS 専用 | 軽量 Go バイナリ + `sdk/cliproxy` |
| **プロトコル・クラウドパススルー・データ API** | **OpenAI**（`/v1/*`, `/api/v1/*`, HTTP・WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS）、**Anthropic** `/v1/messages`、**Gemini** `/v1beta/*`、**クラウドパススルー**（`/bedrock/*`, `/vertex_ai/*`, Live WS）、**Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals** | OpenAI + 一部アダプター | OpenAI + Anthropic ベータ | OpenAI + Claude/Gemini CLI |
| **プロバイダー・資格情報プール** | **137 標準**（ネイティブ 17 + プリセット 120 + カスタム）、`<PROVIDER>_API_KEYS` `KeyPool`、アカウント別 `provider_credentials`（HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`）、オプトイン `oauth_pool`（`ogem login`） | 約 110 の Python SDK ラッパー / 手動構成 | ホスト型カタログ | 個人向け CLI / OAuth プール |
| **スマートルーティング・高信頼性** | `ogem/auto`、`fill_first`・`usage_based`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`、インライン `model(high\|16384\|none)` + 思考サニタイザ、`context_window`/`content_policy` フォールバック、モデル別クールダウン、`prompt_cache_key`・圧縮耐性セッション親和性、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap` 切替、`residency_groups`、ヘッジ、3状態ブレーカー | 基本フォールバック・タグ | ネイティブ（`openrouter/auto`、バリアント、`provider`） | アカウント切替 + エイリアス + ペイロード規則 |
| **ID・RBAC・管理 UI・MCP・A2A・ガードレール** | **React 19 ワークベンチ＆ RBAC `/#/admin`**（SAML ボタン＋**Enterprise** タブ）+ `/admin`、**5 ロール RBAC + OIDC + SAML 2.0 SP + SCIM v2** + JWT、**エンタープライズ MCP**（OAuth 2.1, SSE, `stdio`, ツールセット, BM25）+ **A2A プロキシ**（5種ブリッジ＋HTTP 423 キルスイッチ）、**5種ガードレール**（Presidio, Lakera, Azure, OpenAI, Bedrock）+ `during_call`/シャドウモード | SSO・SAML・SCIM・RBAC・ガードレール・MCP・A2A・UI 有償 | ホスト型 UI + 基本モデレーション | 非対応 |
| **シークレット・キャッシュ・FinOps・テレメトリ** | **5種クラウドシークレットマネージャー**（Vault, AWS, GCP, Azure, Conjur）+ 仮想キーミラー、Valkey/Redis セマンティック・SSE 再生・埋め込みキャッシュ、SHA-256 `AuditLogs` + SIEM、**GCS, FinOps FOCUS 1.0, HMAC Webhook ファンアウト, Braintrust, Helicone, PostHog, Arize Phoenix**、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL、`usage_callback`、アラート | シークレット管理・監査・SSO 有償 | ホスト型 UI + `/v1/generation`, `/v1/credits` | 基本ログ |
| **セキュリティ・ライセンス** | **100% Apache 2.0・ペイウォールなし**（フェイルクローズド `auth.Gate`、AES-256-GCM ＆ KMS 暗号化、統合 `utils/safenet` SSRF 対策（WS 含む）） | エンタープライズ機能有償 | マネージド SaaS 手数料 | オープンソース |

---

## 主な特徴

- **ゼロ設定起動・自動リロード＆組込み Go SDK**: 環境変数のみで即起動（`--detect-local` で Ollama/LM Studio/vLLM/SGLang 検出）、`ogem serve --watch`（`fsnotify`）で設定編集や Kubernetes ConfigMap 切替を自動ホットリロード、`ogem migrate` / `ogem env` / `ogem run -- claude` / `github.com/yanolja/ogem/gateway` で既存環境へ即統合できます。
- **エンタープライズ ID・シークレットマネージャー＆React 19 コントロールプレーン（`/#/admin`）**: 純 Go **SQLite（WAL）**（`CGO_ENABLED=0`）または **PostgreSQL（`pgx/v5`）**で `Organizations → Teams → Users → Virtual Keys`、バッチ `SpendLogs`、SHA-256 ハッシュチェーン `AuditLogs` を永続化。5 ロール RBAC、**OIDC SSO**、**純 Go SAML 2.0 SP**（exc-c14n XMLDSig＋XSW/リプレイ防御）、**SCIM v2**（`/scim/v2/*`、無効化/削除時にセッション＆仮想キーを即時失効）、**5種クラウドシークレットマネージャー**（Vault KV v1/v2＋AppRole、AWS SigV4、GCP ADC、Azure Entra/IMDS、Conjur、`secret://` 解決＆仮想キーミラー）、SAML ボタン＆遅延ロード **Enterprise** タブ搭載 React 19 `/#/admin` UI（`<100 KiB`）を備えます。
- **統合プロトコル・クラウドパススルー＆特化データプレーン API**: OpenAI（`/v1/*`・`/api/v1/*`・HTTP/WS `/v1/responses`＋`/backend-api/codex/responses`・`/v1/realtime` WS）、Anthropic `/v1/messages`（Vertex AI バッチ対応）、Gemini `/v1beta/*`、**ネイティブクラウド SDK パススルー**（`/bedrock/*` SigV4＋EventStream、`/vertex_ai/*` ADC、`/vertex_ai/live`・`/v1beta/live` 双方向 WS）、**特化 API**（Vector Stores/RAG `/v1/vector_stores*`・`/v1/rag/*`、Videos `/v1/videos*` Sora/Veo/Runway/fal、OCR `/v1/ocr`、Search `/v1/search`、バージョン管理 Prompts `/v1/prompts*`＋チャット `prompt_id`、Evals `/v1/evals*`）に対応します。
- **エンタープライズ MCP・A2A プロキシ＆ターンキーガードレール**: **MCP ゲートウェイ**（`/v1/mcp*`）は OAuth 2.1（RFC 9728/8414/7591 DCR＋PKCE S256）、5種アップストリーム認証、レガシー HTTP+SSE（`/v1/mcp/sse`・`/v1/mcp/messages`）、`stdio` サブプロセス、`X-MCP-Toolset`、ツール別課金計測、BM25 `ogem_search_tools`、動的 CRUD を実装。**A2A プロキシ＆レジストリ**（`/.well-known/agent.json`・`/a2a/{id}/*`・`/v1/agents*`）は 5種ブリッジ（`a2a`, `vertex_agent`, `bedrock_agentcore`, `langgraph`, `azure_foundry`）、RBAC、1クリック **HTTP 423 キルスイッチ**を搭載。階層型 **ガードレール `PolicyRouter`**（`global -> org -> team -> key`）は 5種アダプター（**Presidio, Lakera v2, Azure Content Safety, OpenAI Moderation, AWS Bedrock Guardrails**）と 6 実行モード（`pre_call`, 並列 `during_call`, `post_call`, `logging_only`, `pre_mcp_call`, `post_mcp_call`）を備えます。
- **137 プロバイダー・スマートルーティング・FinOps＆可観測性**: ネイティブ 17 種＋120 プリセット＋アカウント別 `provider_credentials`＋オプトイン `oauth_pool`、`ogem/auto`、`fill_first`/`usage_based`、エラー分類別フォールバック、セッション親和性、`residency_groups`、ヘッジ、3状態ブレーカーをサポート。AES-256-GCM/KMS 暗号化、`utils/safenet` SSRF 防御、Valkey セマンティック/ストリーム/埋め込みキャッシュ、SIEM 監査シンク、**FinOps/可観測性エクスポーター**（GCS JSONL/gzip、**CNCF FOCUS 1.0**、HMAC Webhook ファンアウト、Braintrust、Helicone、PostHog、Arize Phoenix、Datadog、OTel、Langfuse、ClickHouse、S3-JSONL、`usage_callback`、アラート）を標準搭載します。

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

`ui_dir` / `OGEM_UI_DIR` 設定時は **`http://localhost:8080/#/admin`** で React 19 ワークベンチ＆ RBAC 管理コントロールプレーン（キー、組織/チーム/ユーザー、コスト・監査チェーン検証、運用、**Enterprise**: SCIM・SAML・シークレット管理・ガードレール・MCP・A2A キルスイッチ）を、単体バイナリでは **`http://localhost:8080/admin`** の組込みコンソールをすぐ利用できます。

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
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI（HTTP・WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS、`/v1/moderations`、`GET /v1/providers`）、`/api/v1/*`、Anthropic `/v1/messages`、Gemini `/v1beta/*`、**エンタープライズ MCP（OAuth 2.1, SSE, `stdio`, ツールセット, BM25）**、**A2A プロキシ＆レジストリ**、**クラウドパススルー（`/bedrock/*`, `/vertex_ai/*`, Live WS）**、**Vector Stores/RAG・Videos・OCR・Search・Prompts・Evals**、**SCIM v2 ＆ SAML 2.0**、`/v1/keys/{id}`、RBAC `/admin/api/*` |
| [Providers & KeyPool](../providers.md) | ネイティブ 17 種（統合 Vertex AI Gemini+Claude、Bedrock `ApplyGuardrail`、HF モデレーション含む）、120 プリセット、`KeyPool`、アカウント別 `provider_credentials`（HTTP/SOCKS5 プロキシ・ヘッダー・プレフィックス・優先度・重み）、オプトイン `oauth-*` プール |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first`・`usage_based`、`ogem/auto`、バリアント＆インライン思考 `model(high\|16384\|none)` + サニタイザ、エラー分類別 `fallbacks`、モデル別クールダウン、`prompt_cache_key`・圧縮耐性セッション親和性、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap`、`residency_groups`、ヘッジ、3状態ブレーカー |
| [Security & Operations](../security-and-operations.md) | SQLite（WAL）・PostgreSQL `database`、5 ロール RBAC + **OIDC + SAML 2.0 SP + SCIM v2** + `SessionManager` + `jwt`、**5種クラウドシークレットマネージャー**＋仮想キーミラー、AES-256-GCM/KMS 暗号化、`utils/safenet` SSRF 対策、**5種ターンキーガードレール**＋6実行モード（`during_call`/シャドウ/`pre_mcp_call`）＋`PolicyRouter`、SHA-256 `audit_log`＋SIEM、`diagnostics`、`remote_pricing`、`watch_config`、Valkey キャッシュ、**FinOps FOCUS 1.0 / GCS / Webhook ファンアウト / Braintrust / Helicone / PostHog / Arize Phoenix**＋Datadog/OTel/Langfuse/ClickHouse/S3-JSONL、`oauth_pool` |
| [Configuration & Deployment](../configuration.md) | ゼロ設定自動検出、CLI サブコマンド（`ogem serve --watch`、`ogem login`）、YAML 設定リファレンス全体、環境変数、SQLite/PostgreSQL/Valkey 永続化、Cloud Run/Render/Railway/Fly.io/Helm/Docker デプロイ |
| [SDKs & Development](../sdks-and-development.md) | 公式 Go / Python / JS・TS SDK、`go test -race ./...`・Lint・セキュリティスキャン、マルチアーキテクチャ Docker ビルド |

---

## ライセンスとコントリビューション

- **ライセンス**: [Apache 2.0 License](../../LICENSE) の下で公開されています。
- **コントリビューション**: Pull Request を作成する前に、[Contributor License Agreement (CLA)](../../CLA.md) および [行動規範（Code of Conduct）](../../CODE_OF_CONDUCT.md) をご確認ください。
