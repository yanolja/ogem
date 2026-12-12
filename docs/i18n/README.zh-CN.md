[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | **简体中文** | [Español](./README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem 是一款使用 **Go 1.26+** 编写的高性能单静态二进制企业级 AI 网关（内存约 25 MB，冷启动 <20 ms，零 Python/Prisma 开销）。它将**三向入站协议**（OpenAI + OpenRouter `/api/v1/*` + WebSocket `/v1/responses` 与 `/backend-api/codex/responses`、Anthropic Messages + Vertex AI 批处理、Google Gemini `v1beta`）、**MCP 网关**、**137 家内置供应商**（17 原生/企业 + 120 预设 + 自定义 + 支持 HTTP/SOCKS5 代理隔离的单账号 `provider_credentials` + 可选 OAuth 池）、**嵌入式 SQLite（WAL）与 PostgreSQL（`pgx/v5`）**控制面持久化、**5 角色 RBAC**、OIDC SSO、SHA-256 哈希链防篡改审计日志、AES-256-GCM/KMS 信封加密，以及经 Brotli 预压缩（`<100 KiB`）的 **OpenRouter 级 React 19 工作台与 RBAC 管理控制面（`/#/admin`）**集于一身——**100% Apache 2.0，永久零付费墙**。

![Ogem Web 工作台：单条提示词并排对比三个模型的响应、延迟、Token 与成本](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 能力维度 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **运行时与持久化** | 单静态二进制（~25 MB RAM、<20 ms 启动）、纯 Go **SQLite（WAL）** + **PostgreSQL（`pgx/v5`）**、`ogem run`、`ogem serve --watch` 与可嵌入 Go `gateway` | Python + Postgres + Prisma | 托管 SaaS 专用 | 轻量 Go 二进制 + `sdk/cliproxy` |
| **三向入站协议** | **OpenAI**（`/v1/*`、`/api/v1/*`、HTTP & WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS）+ **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 部分适配 | OpenAI + Anthropic Beta | OpenAI + Claude/Gemini CLI |
| **供应商与凭证池** | **137 家内置**（17 原生 + 120 预设 + 自定义）、`<PROVIDER>_API_KEYS` `KeyPool`、单账号 `provider_credentials`（HTTP/SOCKS5 `proxy_url`、`headers`、`prefix`、`priority`、`weight`）与可选 `oauth_pool`（`ogem login`） | 约 110 家 Python SDK 封装 / 手动配置 | 托管目录 | 消费级 CLI / OAuth 池 |
| **智能路由与代理可靠性** | `ogem/auto`、`fill_first` 与 `usage_based`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`、内联 `model(high\|16384\|none)` + 思考块清洗、`context_window`/`content_policy` 回退、模型级冷却、`prompt_cache_key` 与抗压缩会话亲和、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap` 故障转移、`residency_groups`、对冲、三态熔断 | 基础回退与标签 | 原生（`openrouter/auto`、后缀变体、`provider`） | 账号故障转移 + 别名 + 负载规则 |
| **RBAC、管理后台、MCP 与护栏** | **React 19 工作台与 RBAC `/#/admin`**（`<100 KiB` br/gzip）+ 内置 `/admin`、5 角色 RBAC + OIDC SSO + `SessionManager` 即时撤销 + JWT、MCP `2025-11-25`、统一护栏 + `ContentFilter` + Bedrock `ApplyGuardrail` & HF 审核、SSE PII 脱敏 | SSO/RBAC/护栏/MCP/UI 企业付费 | 托管面板 + 基础审核 | 不支持 |
| **缓存、审计与可观测性** | Valkey/Redis 语义 + SSE 流重放 + 向量缓存、批量 `SpendLogs`、SHA-256 哈希链 `AuditLogs`（`/admin/api/audit/verify`）+ ES/OCSF/Webhook/syslog、仅错脱敏 `diagnostics` 线抓包、定时 `remote_pricing` 同步、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL、`usage_callback`、主动告警 | 外部 Redis；审计日志付费 | 托管面板 + `/v1/generation`、`/v1/credits` | 基础日志 |
| **安全与开源协议** | **100% Apache 2.0，零付费墙**（Fail-Closed `auth.Gate`、AES-256-GCM 与 Vault/本地 KMS 加密、统一 `utils/safenet` SSRF 防护含 WS） | SSO/RBAC/KMS/审计日志付费 | 托管 SaaS 抽成与加价 | 开源 |

---

## 核心特性一览

- **零配置启动、自动热重载与进程内 Go 嵌入**：仅凭环境变量即刻启动（`--detect-local` 自动探测 Ollama/LM Studio/vLLM/SGLang），通过 `ogem serve --watch`（`fsnotify`）自动热重载本地编辑与 Kubernetes ConfigMap 切换，`ogem migrate` 转换 LiteLLM/CLIProxyAPI 配置，`ogem env` / `ogem run -- claude` 一键接入编码代理，或 via `github.com/yanolja/ogem/gateway` 直接嵌入 Go 程序。
- **企业级 SQL 持久化、RBAC 与 React 19 控制面（`/#/admin`）**：嵌入式纯 Go **SQLite（WAL）**（`CGO_ENABLED=0`）或 **PostgreSQL（`pgx/v5`）**持久化 `Organizations → Teams → Users → Virtual Keys`（带宽限期轮换、封禁/解封、预算重置）、单事务批量 `SpendLogs` 及防篡改 SHA-256 哈希链 `AuditLogs`（`/admin/api/audit/verify`）。内置 5 角色 RBAC（`platform_admin`、`org_admin`、`team_admin`、`viewer`、`service_account`）、OIDC `group_role_mapping`/`admin_emails`、`SessionManager` 即时登出与管理员强制吊销、外部 `JWT` 及预压缩（`<100 KiB`）React 19 `/#/admin` 控制面。
- **三向协议与编码 CLI 高可靠性**：统一支持 OpenAI（`/v1/*`、`/api/v1/*`、`/v1/realtime` WS 以及 **WebSocket `/v1/responses` 与 `/backend-api/codex/responses`** 直连中继 + HTTP/SSE 桥接）、Anthropic `/v1/messages`（含 Vertex AI 批处理）、Gemini `/v1beta/*` 及 Streamable-HTTP MCP（`/v1/mcp`）。提供 HTTP-200 `StreamBootstrapBuffering` 过载故障转移、SSE/非流式 `keepalive`、声明式 JSON 路径 `payload_rules`（`default`/`override`/`replace`/`filter`）、仅错脱敏 `diagnostics` 抓包缓冲及 SSRF 安全定时 `remote_pricing` LiteLLM 价格同步。
- **137 家供应商、精细凭证池与智能路由**：17 家原生/企业适配器（统一 Vertex AI Gemini+Claude、Bedrock `ApplyGuardrail`、HuggingFace 内容审核、ElevenLabs、Deepgram、BFL FLUX、IBM watsonx.ai）+ 120 预设 + 单账号 `provider_credentials`（HTTP/HTTPS/SOCKS5 `proxy_url`、自定义 `headers`、`prefix`、`excluded_models`、`priority`、`weight`）+ 可选 `oauth_pool`（默认关闭，AES-256-GCM 加密存储、防崩溃刷新日志、最小堆主动续期、`ogem login`）。支持 `ogem/auto`、`fill_first` & `usage_based`、`context_window`/`content_policy` 回退、模型级冷却、`prompt_cache_key` 与抗压缩会话亲和、内联 `model(high|16384|none)` 思考参数与跨供应商思考块清洗、`residency_groups`、对冲与三态熔断。
- **零信任安全、缓存与可观测性**：AES-256-GCM 与 KMS 信封静态加密（`LocalEnvelopeKMS`、HashiCorp Vault Transit、HTTP KMS）、统一 `utils/safenet` SSRF 防护（含 WS）、统一护栏 + `ContentFilter` + SSE PII 脱敏、Valkey/Redis 语义 + SSE 流重放 + 向量缓存、Elasticsearch/OCSF/Webhook/syslog/SQL 审计输出、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL 异步导出器、异步 `usage_callback` 及 Slack/JSON 主动告警。

---

## 快速开始 — 一键启动与切换

### 1. 一行安装与零配置即启（无需 `config.yaml`）

```bash
# 安装经 SHA-256 校验的单静态二进制（Linux/macOS amd64/arm64）
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# 仅凭环境变量即刻启动（--detect-local 发现本地引擎，--watch 开启自动热重载）
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem serve --watch
# 内置 CLI 助手：ogem init | ogem doctor | ogem providers | ogem login <claude|codex|copilot|gemini>
```

### 2. 一条命令迁移与切换编码代理

```bash
# 一键转换 LiteLLM 或 CLIProxyAPI 配置（密钥隔离至 .env，绝不写入 YAML）
ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env

# 一条命令将 Claude Code、Codex、Gemini CLI 或 OpenRouter 客户端指向 Ogem
eval "$(ogem env --target claude-code)"   # 同时支持 codex | gemini-cli | openrouter | cursor | all

# 或以零守护进程模式启动一次性会话代理（127.0.0.1:0，自动隔离 256 位会话令牌）
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem run -- claude
```

### 3. 发送首次请求并打开工作台 / 管理控制面

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-5.4-mini", "messages": [{"role": "user", "content": "用一句话介绍三态熔断器的作用。"}]}'
```

配置 `ui_dir` / `OGEM_UI_DIR` 后访问 **`http://localhost:8080/#/admin`** 即可使用 React 19 工作台与 RBAC 管理控制面（密钥、组织/团队/用户、费用与审计哈希链校验、运维中心），单二进制亦内置零依赖 **`http://localhost:8080/admin`** 控制台。

> **仅限本地开发提示：** Ogem 默认采用 **Fail-Closed（未认证即拒绝）**（`ALLOW_UNAUTHENTICATED=false`）。仅在本地免认证调试时显式设置 `ALLOW_UNAUTHENTICATED=true`。

### 4. 一键云端、Kubernetes 与 Docker 部署

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **GCP Cloud Run 与 API 网关**：非 root `USER 10001` 容器、`API-KEY` 鉴权、SQLite/PostgreSQL 控制面与用量回调（[Configuration & Deployment](../configuration.md#5-deployment-options)）。
- **Render** ([`render.yaml`](../../render.yaml)) & **Railway** ([`railway.toml`](../../railway.toml))：内置 `AUTO_DISCOVER=true` 与 `/healthz` 的一键部署。
- **Fly.io** ([`fly.toml`](../../fly.toml))：`fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`。
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/))：`helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`。
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml))：`cp .env.template .env && docker compose up -d`（Ogem + Valkey 8 AOF + Prometheus）。

---

## 详细文档

以下详细参考指南目前以 **英文（English）** 提供：

| 参考文档（英文） | 核心内容 |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | 零配置启动（`scripts/install.sh`、`--detect-local`、`ogem init`/`doctor`/`providers`）、一次性 `ogem run`、可嵌入 Go `gateway`、从 OpenRouter（`/api/v1/*`）/LiteLLM/CLIProxyAPI 一键切换、云/K8s 部署与管理控制台 |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI（HTTP & WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS、`/v1/moderations`、`GET /v1/providers`）、`/api/v1/*`、Anthropic `/v1/messages`、Gemini `/v1beta/*`、MCP、虚拟密钥生命周期（`/v1/keys/{id}`）与完整 RBAC `/admin/api/*` 控制面 |
| [Providers & KeyPool](../providers.md) | 17 家原生/企业级供应商（统一 Vertex AI Gemini+Claude、Bedrock `ApplyGuardrail`、HF 审核）、120 预设、`KeyPool`、单账号 `provider_credentials`（HTTP/SOCKS5 代理/请求头/前缀/优先级/权重）与可选 `oauth-*` 池 |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first` & `usage_based`、`ogem/auto`、变体与内联思考 `model(high\|16384\|none)` + 清洗器、按错误分类 `fallbacks`、模型级冷却、`prompt_cache_key` 与抗压缩会话亲和、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap`、`residency_groups`、对冲与三态熔断 |
| [Security & Operations](../security-and-operations.md) | SQLite（WAL）& PostgreSQL `database` + 批量 `SpendLogs`、5 角色 RBAC + OIDC SSO + `SessionManager` + `jwt`、AES-256-GCM & Vault/本地 KMS 加密、`utils/safenet` SSRF 防护、统一护栏与 `ContentFilter`、SHA-256 审计链与 SIEM、错误抓包 `diagnostics`、`remote_pricing`、`watch_config`、Valkey 语义/流/向量缓存、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL 与 `oauth_pool` |
| [Configuration & Deployment](../configuration.md) | 零配置自动发现、CLI 子命令（`ogem serve --watch`、`ogem login`）、完整 YAML 配置参考、环境变量、SQLite/PostgreSQL/Valkey 持久化及 Cloud Run/Render/Railway/Fly.io/Helm/Docker 部署 |
| [SDKs & Development](../sdks-and-development.md) | 官方 Go、Python 与 JS/TS SDK、`go test -race ./...` 测试、静态检查、安全扫描及多架构 Docker 构建 |

---

## 许可证与贡献指南

- **开源协议**：本项目基于 [Apache 2.0 许可证](../../LICENSE) 发布。
- **参与贡献**：提交 Pull Request 前，请先阅读 [贡献者许可协议（CLA）](../../CLA.md) 与 [行为准则（Code of Conduct）](../../CODE_OF_CONDUCT.md)。
