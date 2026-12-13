[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | **简体中文** | [Español](./README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem 是一款使用 **Go 1.26+** 编写的高性能单静态二进制企业级 AI 网关（内存约 25 MB，冷启动 <20 ms，零 Python/Prisma 开销）。它将**三向入站协议**（OpenAI + OpenRouter `/api/v1/*` + WebSocket `/v1/responses` 与 `/backend-api/codex/responses`、Anthropic Messages + Vertex AI 批处理、Google Gemini `v1beta`）、**原生云 SDK 透传**（`/bedrock/*`、`/vertex_ai/*`、`/vertex_ai/live`、`/v1beta/live`）、**专项数据面 API**（Vector Stores/RAG、Videos、OCR、Search、Prompts、Evals）、**企业级 MCP 网关**（OAuth 2.1、传统 SSE、`stdio`、工具集、BM25 搜索）与 **A2A 智能体代理**（5 种桥接 + HTTP 423 紧急熔断开关）、**137 家内置供应商**、**SQLite（WAL）与 PostgreSQL（`pgx/v5`）**持久化、**5 角色 RBAC、OIDC、SAML 2.0 SP 与 SCIM v2**、**5 种云端密钥管理器**、**5 种开箱即用护栏适配器**（并行 `during_call` 与影子模式）、**FinOps FOCUS 1.0 与 10 种可观测性导出器**，以及经 Brotli 预压缩（`<100 KiB`）的 **React 19 工作台与 RBAC 管理控制面（`/#/admin`）**集于一身，**100% Apache 2.0，永久零付费墙**。

![Ogem Web 工作台：单条提示词并排对比三个模型的响应、延迟、Token 与成本](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 能力维度 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **运行时与持久化** | 单静态二进制（~25 MB RAM、<20 ms 启动）、纯 Go **SQLite（WAL）** + **PostgreSQL（`pgx/v5`）**、`ogem run`、`ogem serve --watch` 与可嵌入 Go `gateway` | Python + Postgres + Prisma | 托管 SaaS 专用 | 轻量 Go 二进制 + `sdk/cliproxy` |
| **协议、云透传与专项数据 API** | **OpenAI**（`/v1/*`、`/api/v1/*`、HTTP & WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS）、**Anthropic** `/v1/messages`、**Gemini** `/v1beta/*`、**原生云透传**（`/bedrock/*`、`/vertex_ai/*`、Live WS）与 **Vector Stores/RAG、Videos、OCR、Search、Prompts、Evals** | OpenAI + 部分适配 | OpenAI + Anthropic Beta | OpenAI + Claude/Gemini CLI |
| **供应商与凭证池** | **137 家内置**（17 原生 + 120 预设 + 自定义）、`<PROVIDER>_API_KEYS` `KeyPool`、单账号 `provider_credentials`（HTTP/SOCKS5 `proxy_url`、`headers`、`prefix`、`priority`、`weight`）与可选 `oauth_pool`（`ogem login`） | 约 110 家 Python SDK 封装 / 手动配置 | 托管目录 | 消费级 CLI / OAuth 池 |
| **智能路由与代理可靠性** | `ogem/auto`、`fill_first` 与 `usage_based`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`、内联 `model(high\|16384\|none)` + 思考块清洗、`context_window`/`content_policy` 回退、模型级冷却、`prompt_cache_key` 与抗压缩会话亲和、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap` 故障转移、`residency_groups`、对冲、三态熔断 | 基础回退与标签 | 原生（`openrouter/auto`、后缀变体、`provider`） | 账号故障转移 + 别名 + 负载规则 |
| **身份、RBAC、管理后台、MCP、A2A 与护栏** | **React 19 工作台与 RBAC `/#/admin`**（SAML 按钮 + **Enterprise** 标签页）+ `/admin`、**5 角色 RBAC + OIDC + SAML 2.0 SP + SCIM v2** + JWT、**企业级 MCP**（OAuth 2.1、SSE、`stdio`、工具集、BM25）+ **A2A 代理**（5 种桥接 + HTTP 423 急停）、**5 种护栏**（Presidio、Lakera、Azure、OpenAI、Bedrock）+ `during_call`/影子模式 | SSO/SAML/SCIM/RBAC/护栏/MCP/A2A/UI 企业付费 | 托管面板 + 基础审核 | 不支持 |
| **密钥管理、缓存、FinOps 与可观测性** | **5 种云端密钥管理器**（Vault、AWS、GCP、Azure、Conjur）+ 虚拟密钥镜像、Valkey/Redis 语义/SSE 重放/向量缓存、SHA-256 `AuditLogs` + SIEM、**GCS、FinOps FOCUS 1.0、HMAC Webhook 扇出、Braintrust、Helicone、PostHog、Arize Phoenix**、Datadog/OTel/Langfuse/ClickHouse/S3-JSONL、`usage_callback`、告警 | 密钥管理/审计/SSO 付费 | 托管面板 + `/v1/generation`、`/v1/credits` | 基础日志 |
| **安全与开源协议** | **100% Apache 2.0，零付费墙**（Fail-Closed `auth.Gate`、AES-256-GCM 与 KMS 加密、统一 `utils/safenet` SSRF 防护含 WS） | 企业功能付费 | 托管 SaaS 抽成与加价 | 开源 |

---

## 核心特性一览

- **零配置启动、自动热重载与进程内 Go 嵌入**：仅凭环境变量即刻启动（`--detect-local` 自动探测 Ollama/LM Studio/vLLM/SGLang），通过 `ogem serve --watch`（`fsnotify`）自动热重载本地编辑与 Kubernetes ConfigMap 切换，`ogem migrate` 转换 LiteLLM/CLIProxyAPI 配置，`ogem env` / `ogem run -- claude` 一键接入编码代理，或 via `github.com/yanolja/ogem/gateway` 直接嵌入 Go 程序。
- **企业身份、密钥管理与 React 19 控制面（`/#/admin`）**：纯 Go **SQLite（WAL）**（`CGO_ENABLED=0`）或 **PostgreSQL（`pgx/v5`）**持久化 `Organizations → Teams → Users → Virtual Keys`、批量 `SpendLogs` 与 SHA-256 哈希链 `AuditLogs`。内置 5 角色 RBAC、**OIDC SSO**、**纯 Go SAML 2.0 SP**（exc-c14n XMLDSig 与 XSW/重放防御）、**SCIM v2**（`/scim/v2/*`，停用/删除用户即刻吊销会话并封禁虚拟密钥）、**5 种云端密钥管理器**（Vault KV v1/v2 + AppRole、AWS SigV4、GCP ADC、Azure Entra/IMDS、Conjur，支持 `secret://` 解析与虚拟密钥镜像），以及含 SAML 登录与按需加载 **Enterprise** 标签页的 React 19 `/#/admin` 控制面（`<100 KiB`）。
- **通用协议、原生云透传与专项数据面 API**：支持 OpenAI（`/v1/*`、`/api/v1/*`、HTTP & WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS）、Anthropic `/v1/messages`（含 Vertex AI 批处理）、Gemini `/v1beta/*`、**原生云 SDK 透传**（`/bedrock/*` SigV4 + EventStream、`/vertex_ai/*` ADC、`/vertex_ai/live` 与 `/v1beta/live` 双向 WS）及 **专项 API**：Vector Stores/RAG（`/v1/vector_stores*`、`/v1/rag/*`）、Videos（`/v1/videos*` Sora/Veo/Runway/fal）、OCR（`/v1/ocr`）、Search（`/v1/search`）、版本化 Prompts（`/v1/prompts*` + 对话 `prompt_id`）与 Evals（`/v1/evals*`）。
- **企业级 MCP 网关、A2A 智能体代理与开箱即用护栏**：**MCP 网关**（`/v1/mcp*`）支持 OAuth 2.1（RFC 9728/8414/7591 DCR + PKCE S256）、5 种上游认证模式、传统 HTTP+SSE（`/v1/mcp/sse`、`/v1/mcp/messages`）、`stdio` 子进程、`X-MCP-Toolset`、按工具计费、BM25 `ogem_search_tools` 与动态 CRUD。**A2A 代理与注册表**（`/.well-known/agent.json`、`/a2a/{id}/*`、`/v1/agents*`）支持 5 种桥接（`a2a`、`vertex_agent`、`bedrock_agentcore`、`langgraph`、`azure_foundry`）、Fail-Closed RBAC 与一键 **HTTP 423 急停开关**。分层 **护栏 `PolicyRouter`**（`global -> org -> team -> key`）内置 5 种适配器（**Presidio、Lakera v2、Azure Content Safety、OpenAI Moderation、AWS Bedrock Guardrails**）与 6 种模式（`pre_call`、并行 `during_call`、`post_call`、`logging_only`、`pre_mcp_call`、`post_mcp_call`）。
- **137 家供应商、智能路由、FinOps 与可观测性**：17 家原生/企业适配器 + 120 预设 + 单账号 `provider_credentials` + 可选 `oauth_pool`，支持 `ogem/auto`、`fill_first`/`usage_based`、错误分类回退、会话亲和、`residency_groups`、对冲与三态熔断。集成 AES-256-GCM/KMS 加密、`utils/safenet` SSRF 防护、Valkey 语义/流/向量缓存、SIEM 审计输出以及 **FinOps/可观测性导出器**（GCS JSONL/gzip、**CNCF FOCUS 1.0**、HMAC Webhook 扇出、Braintrust、Helicone、PostHog、Arize Phoenix、Datadog、OTel、Langfuse、ClickHouse、S3-JSONL、`usage_callback` 与主动告警）。

---

## 快速开始：一键启动与切换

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

配置 `ui_dir` / `OGEM_UI_DIR` 后访问 **`http://localhost:8080/#/admin`** 即可使用 React 19 工作台与 RBAC 管理控制面（密钥、组织/团队/用户、费用与审计哈希链校验、运维中心、**Enterprise**：SCIM、SAML、密钥管理、护栏、MCP、A2A 急停开关），单二进制亦内置零依赖 **`http://localhost:8080/admin`** 控制台。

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
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI（HTTP & WS `/v1/responses` + `/backend-api/codex/responses`、`/v1/realtime` WS、`/v1/moderations`、`GET /v1/providers`）、`/api/v1/*`、Anthropic `/v1/messages`、Gemini `/v1beta/*`、**企业级 MCP（OAuth 2.1、SSE、`stdio`、工具集、BM25）**、**A2A 代理与注册表**、**原生云透传（`/bedrock/*`、`/vertex_ai/*`、Live WS）**、**Vector Stores/RAG、Videos、OCR、Search、Prompts、Evals**、**SCIM v2 与 SAML 2.0**、`/v1/keys/{id}` 及 RBAC `/admin/api/*` |
| [Providers & KeyPool](../providers.md) | 17 家原生/企业级供应商（统一 Vertex AI Gemini+Claude、Bedrock `ApplyGuardrail`、HF 审核）、120 预设、`KeyPool`、单账号 `provider_credentials`（HTTP/SOCKS5 代理/请求头/前缀/优先级/权重）与可选 `oauth-*` 池 |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first` & `usage_based`、`ogem/auto`、变体与内联思考 `model(high\|16384\|none)` + 清洗器、按错误分类 `fallbacks`、模型级冷却、`prompt_cache_key` 与抗压缩会话亲和、`payload_rules`、`keepalive`、HTTP-200 `stream_bootstrap`、`residency_groups`、对冲与三态熔断 |
| [Security & Operations](../security-and-operations.md) | SQLite（WAL）& PostgreSQL `database`、5 角色 RBAC + **OIDC + SAML 2.0 SP + SCIM v2** + `SessionManager` + `jwt`、**5 种云端密钥管理器**与虚拟密钥镜像、AES-256-GCM/KMS 加密、`utils/safenet` SSRF 防护、**5 种开箱即用护栏** + 6 种模式（`during_call`/影子/`pre_mcp_call`）+ `PolicyRouter`、SHA-256 `audit_log` + SIEM、`diagnostics`、`remote_pricing`、`watch_config`、Valkey 缓存、**FinOps FOCUS 1.0 / GCS / Webhook 扇出 / Braintrust / Helicone / PostHog / Arize Phoenix** + Datadog/OTel/Langfuse/ClickHouse/S3-JSONL 与 `oauth_pool` |
| [Configuration & Deployment](../configuration.md) | 零配置自动发现、CLI 子命令（`ogem serve --watch`、`ogem login`）、完整 YAML 配置参考、环境变量、SQLite/PostgreSQL/Valkey 持久化及 Cloud Run/Render/Railway/Fly.io/Helm/Docker 部署 |
| [SDKs & Development](../sdks-and-development.md) | 官方 Go、Python 与 JS/TS SDK、`go test -race ./...` 测试、静态检查、安全扫描及多架构 Docker 构建 |

---

## 许可证与贡献指南

- **开源协议**：本项目基于 [Apache 2.0 许可证](../../LICENSE) 发布。
- **参与贡献**：提交 Pull Request 前，请先阅读 [贡献者许可协议（CLA）](../../CLA.md) 与 [行为准则（Code of Conduct）](../../CODE_OF_CONDUCT.md)。
