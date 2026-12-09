[English](../../README.md) | [한국어](./README.ko.md) | **日本語** | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem は **Go 1.26+** で実装された高性能・単一静的バイナリの AI ゲートウェイです（RAM 約 25 MB、コールドスタート 20 ms 未満）。**3系統の統合インバウンドプロトコル**（OpenAI + OpenRouter `/api/v1/*` エイリアス、Anthropic Messages、Google Gemini v1beta）、内蔵 **MCP ゲートウェイ**、**137 の組み込みプロバイダー**（ネイティブ 17 + 宣言的プリセット 120 + カスタム）、全プロバイダー共通の複数アカウント **`<PROVIDER>_API_KEYS` `KeyPool`**、OpenRouter 級ルーティング（`:nitro`/`:floor`/`:free`/`:thinking`/`:online`、`@preset/<name>`、`model_aliases`）、内蔵 4 タブ **`/admin`** コンソールを 1 バイナリに集約—**100% Apache 2.0・ペイウォールなし**です。

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 機能・特性 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **デプロイ・フットプリント** | 単一静的バイナリ（約 25 MB RAM・<20 ms 起動）+ ゼロ設定起動 + `ogem run` + 組込み Go `gateway` | Python + Postgres + Prisma | ホスト型 SaaS 専用 | 軽量 Go バイナリ + `sdk/cliproxy` |
| **3系統インバウンド API** | **OpenAI**（`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime` WS）+ **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 一部アダプター | OpenAI + Anthropic ベータ | OpenAI + Claude/Gemini CLI |
| **プロバイダーと `KeyPool`** | **137 の標準プロバイダー**（ネイティブ 17 + プリセット 120 + カスタム）+ 共通 `<PROVIDER>_API_KEYS` 429 切替 + `GET /v1/providers` | 約 110 の Python SDK ラッパー / 手動構成 | ホスト型カタログ | 個人向け CLI / OAuth プール |
| **スマートルーティング・ヘッジ** | `ogem/auto`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`、`@preset/*`、`model_aliases`、`provider`、`middle-out`、ヘッジング、3状態ブレーカー | 基本フォールバック・タグ | ネイティブ（`openrouter/auto`、バリアント、`provider`） | アカウント切替 + エイリアス |
| **MCP・ガードレール・管理 UI** | 内蔵 **MCP**（`/v1/mcp`）、ガードレール、SSE PII 秘匿、依存ゼロの 4 タブ `/admin` コンソール | ガードレール・MCP・UI の多くが有償 | ホスト型 UI + 基本モデレーション | 非対応 |
| **キャッシュ・監視・ホットリロード** | ポリシー版セマンティックキャッシュ + Valkey HA + OTel `gen_ai.*`・Prometheus `/metrics`・`/v1/generation`・`/v1/credits` + `SIGHUP` リロード | 外部 Redis; 監査ログは有償 | ホスト型 UI + `/v1/generation`, `/v1/credits` | 基本ログ |
| **セキュリティ・ライセンス** | **100% Apache 2.0・ペイウォールなし**（フェイルクローズド `auth.Gate`、仮想キー、JWT/OAuth2、ソケットレベル SSRF 対策） | SSO・RBAC・監査ログは Enterprise 有償 | マネージド SaaS 手数料 | オープンソース |

---

## 主な特徴

- **ゼロ設定起動 & ワンクリック移行**: `config.yaml` なしで環境変数のみから即起動（`--detect-local` で Ollama/LM Studio/vLLM/SGLang を自動検出）、`ogem migrate` で LiteLLM / CLIProxyAPI 設定を変換、`ogem env` 1 行でコーディングエージェントを接続し、内蔵 4 タブ `/admin` コンソールで一元管理できます。
- **インプロセス Go プロキシ & 一時 CLI (`ogem run`)**: `github.com/yanolja/ogem/gateway` により Go アプリへ直接組み込み（ゼロソケット `ChatCompletion`/`ChatCompletionStream`、インメモリ `Handler()`/`RoundTripper()`/`HTTPClient()`、組込み `Start(ctx)`/`Run(ctx)`）、または `ogem run -- claude` で常駐デーモンなしにコーディングエージェントを即座にラップ実行できます。
- **3系統の統合インバウンドプロトコル**: SDK コードを書き換えずに OpenAI（`/v1/*`・OpenRouter 互換 `/api/v1/*`・`/v1/responses`・`/v1/realtime` WS）、Anthropic（`/v1/messages`）、Google Gemini（`/v1beta/models/*`）を任意のバックエンドへ透過ルーティングします。
- **137 の組み込みプロバイダー & 共通 `KeyPool`**: ネイティブ・エンタープライズ 17 種（ElevenLabs、Deepgram、BFL FLUX、IBM watsonx.ai 含む）・宣言的プリセット 120 種・カスタムエンドポイント（`GET /v1/providers` で検出）に対応し、429/401/403 クールダウン切替と ZDR 検証を備えます。
- **OpenRouter 級ルーティング & ゼロトラスト運用**: `ogem/auto`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`、`@preset/<name>`、グロブ `model_aliases`、`provider` 制約、`middle-out` 圧縮、マルチリージョン投機的ヘッジング、3状態サーキットブレーカー、`auth.Gate`、ガードレール、SSE PII 秘匿、SSRF 対策、セマンティックキャッシュ、`SIGHUP` 無停止リロードを完全無料で提供します。

---

## クイックスタート — ワンクリック起動＆切り替え

### 1. 1 行インストール & ゼロ設定即起動（`config.yaml` 不要）

```bash
# SHA-256 検証済みの単一静的バイナリを導入（Linux/macOS amd64/arm64）
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# 環境変数のみで即起動（ローカル Ollama/LM Studio/vLLM/SGLang 検出は --detect-local を追加）
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem
# 内蔵 CLI ヘルパー: ogem init | ogem doctor | ogem providers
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

### 3. 最初のリクエスト送信 & `/admin` コンソールを開く

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-6.2-sol", "messages": [{"role": "user", "content": "Ogem のマルチリージョン・ヘッジングを 1 文で説明してください。"}]}'
```

ブラウザで **`http://localhost:8080/admin`** を開くと 4 タブ管理コンソール（Overview・アカウントプール健全性、仮想キー・Quick Connect、137 プロバイダー検索、API Playground）が利用できます。

> **ローカル開発時の注意:** Ogem はデフォルトで **フェイルクローズド** です（`ALLOW_UNAUTHENTICATED=false`）。認証なし実行はローカル検証時のみ `ALLOW_UNAUTHENTICATED=true` を明示設定してください。

### 4. ワンクリック クラウド・Kubernetes・Docker デプロイ

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **Render** ([`render.yaml`](../../render.yaml)) & **Railway** ([`railway.toml`](../../railway.toml)): `AUTO_DISCOVER=true`・`/healthz` 標準搭載のワンクリックデプロイ。
- **Fly.io** ([`fly.toml`](../../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`。
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`。
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml)): `cp .env.template .env && docker compose up -d`（Ogem + Valkey 8 AOF + Prometheus）。

---

## ドキュメント

以下の詳細リファレンスガイドは **英語（English）** で提供されています。

| ガイド（英語） | 内容 |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | ゼロ設定起動（`scripts/install.sh`、`--detect-local`、`ogem init`/`doctor`/`providers`）、一時実行 `ogem run`、組込み Go `gateway`、OpenRouter（`/api/v1/*`）・LiteLLM・CLIProxyAPI からの 1 クリック移行（`ogem migrate`、`ogem env`）、クラウド/K8s デプロイ、4 タブ `/admin` |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI 全エンドポイント（`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime`, `/v1/credits`, `GET /v1/providers`）、Anthropic `/v1/messages`、Gemini `/v1beta/*`、MCP `/v1/mcp`、`/v1/generation` |
| [Supported Providers](../providers.md) | ネイティブ・エンタープライズ 17 種、5 カテゴリ宣言的プリセット 120 種、`GET /v1/providers` 検出、共通複数アカウント `KeyPool` ローテーション、カスタムプロバイダー |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online` バリアント、`@preset/<name>`、`model_aliases`、`provider` 制約、`middle-out` 圧縮、ヘッジング、3状態サーキットブレーカー、`@batch` |
| [Security & Operations](../security-and-operations.md) | `auth.Gate`・仮想キー・JWT/OAuth2、ガードレール・SSE PII 秘匿、SSRF 対策、セマンティックキャッシュ・Valkey HA、OTel・Prometheus・`SIGHUP` ホットリロード |
| [Configuration Reference](../configuration.md) | ゼロ設定自動検出、CLI サブコマンド、YAML 設定スキーマ全体、`<PROVIDER>_API_KEYS`、Render/Railway/Fly.io/Helm/Docker デプロイ |
| [SDKs & Development](../sdks-and-development.md) | 公式 Go / Python / JS・TS SDK、`go test -race ./...`・Lint・セキュリティスキャン、マルチアーキテクチャ Docker ビルド |

---

## ライセンスとコントリビューション

- **ライセンス**: [Apache 2.0 License](../../LICENSE) の下で公開されています。
- **コントリビューション**: Pull Request を作成する前に、[Contributor License Agreement (CLA)](../../CLA.md) および [行動規範（Code of Conduct）](../../CODE_OF_CONDUCT.md) をご確認ください。
