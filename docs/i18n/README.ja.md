[English](../../README.md) | [한국어](./README.ko.md) | **日本語** | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem は **Go 1.26+** で実装された高性能・単一静的バイナリの AI ゲートウェイです（RAM 約 25 MB、コールドスタート 20 ms 未満）。**3系統の統合インバウンドプロトコル**（OpenAI + Anthropic Messages + Google Gemini v1beta）、内蔵 **MCP ゲートウェイ**、**138 の組み込みプロバイダー**（ネイティブ・エンタープライズ 18 + 宣言的プリセット 120 + 任意 OpenAI 互換）、複数アカウント **`KeyPool`** ローテーション、OpenRouter 相当のリクエスト単位ルーティングを、Python・Postgres・Prisma のオーバーヘッドなしで 1 つのバイナリに集約しています。

セキュリティ、ルーティング、ガードレール、MCP、セマンティックキャッシュ、オブザーバビリティ、マルチテナンシーまで、**すべてのエンタープライズ機能を 100% Apache 2.0 ライセンスで完全無料（ペイウォールなし）**で提供します。

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 機能・特性 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **デプロイ・フットプリント** | 単一静的バイナリ（約 25 MB RAM・<20 ms 起動）+ Docker Compose | Python ランタイム + Postgres + Prisma | ホスト型 SaaS（セルフホスト不可） | 軽量 Go バイナリ |
| **3系統インバウンド API** | **OpenAI**（`/v1/chat/completions`, `/v1/responses`, `/v1/realtime` WS）+ **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 一部 Anthropic/Gemini アダプター | OpenAI + Anthropic ベータ | OpenAI + Claude + Gemini CLI 特化 |
| **プロバイダーと `KeyPool`** | **138 の標準プロバイダー**（ネイティブ 18 + プリセット 120 + 任意互換、LiteLLM の約 110 を上回る）+ **`KeyPool`** 429 クールダウン切替 + `GET /v1/providers` | 約 110 の Python SDK ラッパー / 手動ルーター設定 | ホスト型カタログ | 個人向け CLI / OAuth ローテーション |
| **スマートルーティング・ヘッジ** | **`ogem/auto`** 複雑度ルーター、`models`、`provider`（ZDR・価格上限・ソート）、`transforms: ["middle-out"]`、マルチリージョン投機的ヘッジング | 基本的なフォールバック・タグ | ネイティブ（`openrouter/auto`, `provider`）、ヘッジング非対応 | アカウント切替のみ |
| **MCP と信頼性制御** | 内蔵 **MCP ゲートウェイ**（`/v1/mcp`、キー別ツール許可リスト）+ **3状態サーキットブレーカー** + ガードレール + SSE ストリーミング PII 秘匿 | ガードレール・PII・MCP の多くが有償 | 基本モデレーション | 非対応 |
| **キャッシュ・監視・ホットリロード** | ベクトルセマンティックキャッシュ + Valkey HA + OTel `gen_ai.*`・Prometheus `/metrics`・`/v1/generation` + 無停止 `SIGHUP` リロード | 外部 Redis + 再起動 / DB 同期 | プロバイダーキャッシュ + ホスト型ダッシュボード | 基本ログ |
| **セキュリティ・ライセンス** | **100% Apache 2.0・ペイウォールなし**（フェイルクローズド `auth.Gate`、仮想キー、JWT/OAuth2、ソケットレベル SSRF 対策） | SSO・RBAC・監査ログは Enterprise 有償 | マネージド SaaS 手数料 | オープンソース |

---

## 主な特徴

- **3系統の統合インバウンドプロトコル**: SDK コードを書き換えることなく、OpenAI（`/v1/chat/completions`、ステートフル `/v1/responses`、`/v1/realtime` WS）、Anthropic（`/v1/messages`）、Google Gemini（`/v1beta/models/*`）のリクエストを任意のバックエンドへ透過的にルーティングします。
- **内蔵 MCP ゲートウェイ**: JSON-RPC 2.0 Streamable HTTP（`/v1/mcp`）と REST ツール一覧（`/v1/mcp/tools`）で上流 MCP サーバーを統合し、キー別ツール許可リストとソケットレベルの SSRF 対策を適用します。
- **138 の組み込みプロバイダー & 複数アカウント `KeyPool`**: ネイティブ・エンタープライズ 18 種（ElevenLabs、Deepgram、Black Forest Labs FLUX、IBM watsonx.ai を含む）・宣言的プリセット 120 種・任意の OpenAI 互換エンドポイントに対応し（`/v1/models` とともに `GET /v1/providers` で検出可能）、複数キーでのラウンドロビン分散および HTTP 429/401/403 自動クールダウン切替を行います。
- **OpenRouter 級ルーティング & 高信頼性**: `ogem/auto` 複雑度ルーター、`zdr`・`max_price`・`sort` 制約、`transforms: ["middle-out"]` コンテキスト圧縮、マルチリージョン投機的ヘッジング、エンドポイント単位の 3状態サーキットブレーカーを標準搭載しています。
- **セマンティックキャッシュ・監視・無停止リロード**: ベクトル埋め込みセマンティックキャッシュ（インメモリまたは Valkey HA）、OpenTelemetry `gen_ai.*`、Prometheus `/metrics`、`/v1/generation` コスト照会、`SIGHUP` / `POST /admin/api/reload` による無停止ホットリロードを備えています。
- **ゼロトラスト設計（完全無料）**: フェイルクローズド `auth.Gate`、永続化対応の仮想キー、JWT/OAuth2、プロンプトインジェクション対策ガードレール、SSE ストリーミング PII 秘匿、ソケットレベル SSRF 対策をすべて無料で利用できます。

---

## 30 秒クイックスタート

### 1. Docker Compose スタック（Ogem + Valkey + Prometheus）

[`docker-compose.yml`](../../docker-compose.yml) と [`.env.template`](../../.env.template) を使って本番相当のスタックを即座に起動します。

```bash
cp .env.template .env
# .env を編集し、OPEN_GEMINI_API_KEY と 1 つ以上のプロバイダーキー（例: OPENAI_API_KEY）を設定
docker compose up -d

# ヘルスチェックを確認
curl -fsS http://localhost:8080/healthz
```

### 2. 単一静的バイナリをソースからビルド（Go 1.26+）

```bash
go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
OPEN_GEMINI_API_KEY="ogem-master-secret" \
OPENAI_API_KEY="sk-..." \
./ogem
```

### 3. 最初のリクエスト（`curl`）

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "messages": [
      {"role": "user", "content": "Ogem のマルチリージョン・ヘッジングを 1 文で説明してください。"}
    ]
  }'
```

### 4. Claude Code & Gemini CLI への即時接続

```bash
# Claude Code / Anthropic SDK（/v1/messages → claude-sonnet-5-5 ほか任意バックエンド）
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

# Gemini CLI / Google GenAI SDK（/v1beta/models/* → gemini-3.8-flash ほか任意バックエンド）
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"
```

同じゲートウェイ上で `"model": "ogem/auto"` を指定すると、プロンプトの複雑度に応じた自動ルーティングもそのまま利用できます。

> **ローカル開発時の注意:** Ogem はデフォルトで **フェイルクローズド（Fail-Closed）** として動作します。ローカル環境で認証なし実行を行う場合のみ、明示的に `ALLOW_UNAUTHENTICATED=true` を設定してください（本番環境では必ず無効のままにしてください）。

---

## ドキュメント

以下の詳細リファレンスガイドは **英語（English）** で提供されています。

| ガイド（英語） | 内容 |
|---|---|
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI 全エンドポイント（`/v1/chat/completions`, `/v1/responses`, `/v1/realtime`, `/v1/models`, `GET /v1/providers`）、Anthropic `/v1/messages`（Claude Code）、Gemini `/v1beta/models/*`（Gemini CLI）、MCP `/v1/mcp`、`/v1/generation` |
| [Supported Providers](../providers.md) | ネイティブ・エンタープライズプロバイダー 18 種、5 カテゴリ宣言的プリセット 120 種、`GET /v1/providers` 検出、複数アカウント `KeyPool` ローテーション、カスタムプロバイダー設定 |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto` 複雑度ルーター、`provider` 制約（ZDR・価格・ソート）、`middle-out` 圧縮、マルチリージョン投機的ヘッジング、3状態サーキットブレーカー、`@batch` |
| [Security & Operations](../security-and-operations.md) | `auth.Gate`・仮想キー・JWT/OAuth2、ガードレール・SSE PII 秘匿、SSRF 対策、セマンティックキャッシュ・Valkey HA、OTel・Prometheus・`SIGHUP` ホットリロード |
| [Configuration Reference](../configuration.md) | YAML 設定スキーマ全体、環境変数の優先順位、ホットリロードおよび本番運用チューニング |
| [SDKs & Development](../sdks-and-development.md) | 公式 Go / Python / JS・TS SDK、`go test -race ./...`・Lint・セキュリティスキャン、マルチアーキテクチャ Docker ビルド |

**主要な設定・デプロイファイル:**
- [`config.yaml`](../../config.yaml) — プロバイダー、ルーティング、ヘッジング、サーキットブレーカー、ガードレール、MCP の設定例
- [`.env.template`](../../.env.template) — 認証・セキュリティ・監視および 138 の組み込みプロバイダー向け環境変数テンプレート
- [`docker-compose.yml`](../../docker-compose.yml) — Ogem + Valkey + Prometheus の構成定義

---

## ライセンスとコントリビューション

- **ライセンス**: [Apache 2.0 License](../../LICENSE) の下で公開されています。
- **コントリビューション**: Pull Request を作成する前に、[Contributor License Agreement (CLA)](../../CLA.md) および [行動規範（Code of Conduct）](../../CODE_OF_CONDUCT.md) をご確認ください。
