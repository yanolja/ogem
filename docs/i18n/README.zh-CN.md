[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | **简体中文** | [Español](./README.es.md)

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem 是一款使用 **Go 1.26+** 编写的高性能单静态二进制 AI 网关（内存占用约 25 MB，冷启动 <20 ms）。它在单个二进制中集成**三向入站协议**（OpenAI + OpenRouter `/api/v1/*` 别名、Anthropic Messages、Google Gemini v1beta）、内置 **MCP 网关**、**137 家内置供应商**（17 原生/企业 + 120 声明式预设 + 自定义）、全供应商通用的多账号 **`<PROVIDER>_API_KEYS` `KeyPool`**、OpenRouter 级智能路由（`:nitro`/`:floor`/`:free`/`:thinking`/`:online`、`@preset/<name>`、`model_aliases`）及零依赖 4 标签 **`/admin`** 控制台——**100% Apache 2.0，永久零付费墙**。

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 能力维度 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **部署与资源占用** | 单静态二进制（约 25 MB 内存、<20 ms 启动）+ 零配置即启 + `ogem run` + 可嵌入 Go `gateway` | Python + Postgres + Prisma | 托管 SaaS 专用 | 轻量 Go 二进制 + `sdk/cliproxy` |
| **三向入站协议** | **OpenAI**（`/v1/*`、`/api/v1/*`、`/v1/responses`、`/v1/realtime` WS）+ **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 部分适配 | OpenAI + Anthropic Beta | OpenAI + Claude/Gemini CLI |
| **供应商覆盖与 `KeyPool`** | **137 家内置**（17 原生 + 120 预设 + 自定义）+ 全供应商 `<PROVIDER>_API_KEYS` 429 冷却切换 + `GET /v1/providers` | 约 110 家 Python SDK 封装 / 手动配置 | 托管目录 | 消费级 CLI / OAuth 池 |
| **智能路由与对冲** | `ogem/auto`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`、`@preset/*`、`model_aliases`、`provider`、`middle-out`、对冲、三态熔断器 | 基础回退与标签 | 原生（`openrouter/auto`、后缀变体、`provider`） | 账号故障转移 + 别名 |
| **MCP、护栏与管理控制台** | 内置 **MCP**（`/v1/mcp`）、护栏、SSE PII 脱敏、零依赖 4 标签 `/admin` 控制台 | 护栏/MCP/UI 多为企业付费 | 托管面板 + 基础审核 | 不支持 |
| **缓存、观测与热重载** | 策略版本语义缓存 + Valkey HA + OTel `gen_ai.*`、Prometheus `/metrics`、`/v1/generation`、`/v1/credits` + `SIGHUP` 热重载 | 外部 Redis；审计日志付费 | 托管面板 + `/v1/generation`、`/v1/credits` | 基础日志 |
| **安全与开源协议** | **100% Apache 2.0，零付费墙**（Fail-Closed `auth.Gate`、虚拟密钥、JWT/OAuth2、套接字级 SSRF 防护） | SSO/RBAC/审计日志付费 | 托管 SaaS 抽成与加价 | 开源 |

---

## 核心特性一览

- **零配置启动与一键切换**：无需 `config.yaml` 即可凭环境变量直接启动（`--detect-local` 自动探测 Ollama/LM Studio/vLLM/SGLang），使用 `ogem migrate` 一键转换 LiteLLM/CLIProxyAPI 配置，`ogem env` 一条命令接入编码代理，并通过内置 4 标签 `/admin` 控制台完成日常管理。
- **进程内 Go 代理与一次性 CLI（`ogem run`）**：通过 `github.com/yanolja/ogem/gateway` 直接嵌入 Go 应用（零套接字 `ChatCompletion`/`ChatCompletionStream`、内存 HTTP `Handler()`/`RoundTripper()`/`HTTPClient()` 或内置 `Start(ctx)`/`Run(ctx)`），或用 `ogem run -- claude` 零守护进程一键托管任意编码代理。
- **三向入站协议统一接入**：无需修改 SDK 代码，将 OpenAI（`/v1/*` 及 OpenRouter 兼容 `/api/v1/*`、`/v1/responses`、`/v1/realtime` WS）、Anthropic（`/v1/messages`）和 Google Gemini（`/v1beta/models/*`）请求透明路由至任意后端。
- **137 家内置供应商与通用 `KeyPool`**：开箱覆盖 17 家原生/企业级供应商（含 ElevenLabs、Deepgram、BFL FLUX、IBM watsonx.ai）、120 个声明式预设与自定义端点（`GET /v1/providers` 动态发现），全量支持 429/401/403 冷却故障转移与 ZDR 校验。
- **OpenRouter 级路由与零信任安全**：`ogem/auto`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online`、`@preset/<name>`、通配符 `model_aliases`、`provider` 约束、`middle-out` 压缩、多区域对冲、三态熔断器、`auth.Gate`、护栏、SSE PII 脱敏、SSRF 防护、语义缓存与 `SIGHUP` 热重载全部免费。

---

## 快速开始 — 一键启动与切换

### 1. 一行安装与零配置即启（无需 `config.yaml`）

```bash
# 安装经 SHA-256 校验的单静态二进制（Linux/macOS amd64/arm64）
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# 仅凭环境变量即刻启动（加 --detect-local 自动发现 Ollama/LM Studio/vLLM/SGLang）
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem
# 内置 CLI 助手：ogem init | ogem doctor | ogem providers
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

### 3. 发送首次请求并打开 `/admin`

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-6.2-sol", "messages": [{"role": "user", "content": "用一句话介绍 Ogem 的多区域推测性对冲。"}]}'
```

访问 **`http://localhost:8080/admin`** 即可使用内置 4 标签控制台（总览与账号池健康、虚拟密钥与 Quick Connect、137 供应商浏览器、API Playground）。

> **仅限本地开发提示：** Ogem 默认采用 **Fail-Closed（未认证即拒绝）**（`ALLOW_UNAUTHENTICATED=false`）。仅在本地免认证调试时显式设置 `ALLOW_UNAUTHENTICATED=true`。

### 4. 一键云端、Kubernetes 与 Docker 部署

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **Render** ([`render.yaml`](../../render.yaml)) & **Railway** ([`railway.toml`](../../railway.toml))：内置 `AUTO_DISCOVER=true` 与 `/healthz` 的一键部署。
- **Fly.io** ([`fly.toml`](../../fly.toml))：`fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`。
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/))：`helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`。
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml))：`cp .env.template .env && docker compose up -d`（Ogem + Valkey 8 AOF + Prometheus）。

---

## 详细文档

以下详细参考指南目前以 **英文（English）** 提供：

| 参考文档（英文） | 核心内容 |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | 零配置启动（`scripts/install.sh`、`--detect-local`、`ogem init`/`doctor`/`providers`）、一次性 `ogem run`、可嵌入 Go `gateway`、从 OpenRouter（`/api/v1/*`）/LiteLLM/CLIProxyAPI 一键切换（`ogem migrate`、`ogem env`）、云/K8s 部署与 4 标签 `/admin` |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI 完整接口（`/v1/*`、`/api/v1/*`、`/v1/responses`、`/v1/realtime`、`/v1/credits`、`GET /v1/providers`）、Anthropic `/v1/messages`、Gemini `/v1beta/*`、MCP `/v1/mcp` 与 `/v1/generation` |
| [Supported Providers](../providers.md) | 17 家原生/企业级供应商、5 大分类 120 个声明式预设、`GET /v1/providers` 发现接口、通用多账号 `KeyPool` 轮换与自定义端点 |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto`、`:nitro`/`:floor`/`:free`/`:thinking`/`:online` 变体、`@preset/<name>`、`model_aliases`、`provider` 约束、`middle-out` 压缩、对冲、三态熔断器与 `@batch` |
| [Security & Operations](../security-and-operations.md) | `auth.Gate` / 虚拟密钥 / JWT 与 OAuth2、护栏与流式 SSE PII 脱敏、SSRF 防护、语义缓存与 Valkey HA、OTel / Prometheus / `SIGHUP` 热重载 |
| [Configuration Reference](../configuration.md) | 零配置自动发现、CLI 子命令、完整 YAML 配置说明、`<PROVIDER>_API_KEYS` 及 Render/Railway/Fly.io/Helm/Docker 部署指南 |
| [SDKs & Development](../sdks-and-development.md) | 官方 Go、Python 与 JS/TS SDK、`go test -race ./...` 测试、静态检查、安全扫描及多架构 Docker 构建 |

---

## 许可证与贡献指南

- **开源协议**：本项目基于 [Apache 2.0 许可证](../../LICENSE) 发布。
- **参与贡献**：提交 Pull Request 前，请先阅读 [贡献者许可协议（CLA）](../../CLA.md) 与 [行为准则（Code of Conduct）](../../CODE_OF_CONDUCT.md)。
