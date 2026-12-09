[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | **简体中文** | [Español](./README.es.md)

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem 是一款使用 **Go 1.26+** 编写的高性能单静态二进制 AI 网关（内存占用约 25 MB，冷启动 <20 ms）。它在单个二进制文件中统一集成了**三向入站协议**（OpenAI + Anthropic Messages + Google Gemini v1beta）、内置 **MCP 网关**、**138 家内置模型供应商**（18 家原生/企业级 + 120 个声明式预设 + 任意自定义 OpenAI 兼容端点）、多账号 **`KeyPool`** 密钥轮换以及 OpenRouter 级别的请求级智能路由，彻底摆脱 Python、Postgres 与 Prisma 开销。

从安全防线、智能路由、护栏、MCP、向量语义缓存到可观测性与多租户隔离，**全部企业级能力均采用 100% Apache 2.0 开源协议，永久免费、零付费墙**。

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 能力维度 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **部署与资源占用** | 单静态二进制（约 25 MB 内存、<20 ms 启动）+ Docker Compose | Python 运行时 + Postgres + Prisma | 托管 SaaS（不支持自托管） | 轻量 Go 二进制 |
| **三向入站协议** | **OpenAI**（含 `/v1/chat/completions`、`/v1/responses`、`/v1/realtime` WS）+ **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 部分 Anthropic/Gemini 适配 | OpenAI + Anthropic Beta | 聚焦 OpenAI / Claude / Gemini CLI |
| **供应商覆盖与 `KeyPool`** | **138 家内置供应商**（18 原生/企业 + 120 声明式预设 + 任意自定义，超越 LiteLLM 约 110 家）+ **`KeyPool`** 429 冷却切换 + `GET /v1/providers` | 约 110 家 Python SDK 封装 / 需手动配置路由 | 托管聚合目录 | 消费级 CLI / OAuth 账号轮换 |
| **智能路由与对冲** | **`ogem/auto`** 复杂度路由、`models`、`provider`（ZDR/限价/排序）、`transforms: ["middle-out"]`、多区域推测性对冲 | 基础模型回退与标签 | 原生支持（`openrouter/auto`、`provider`），不支持自定义对冲 | 仅账号故障转移 |
| **MCP 网关与稳定性** | 内置 **MCP 网关**（`/v1/mcp`、按密钥配置工具白名单）+ **三态熔断器** + 护栏 + SSE 流式 PII 脱敏 | 护栏、PII、MCP 多为企业版付费功能 | 基础内容审核 | 不支持 |
| **缓存、观测与热重载** | 向量语义缓存 + Valkey HA + OTel `gen_ai.*`、Prometheus `/metrics`、`/v1/generation` + `SIGHUP` 零停机热重载 | 外部 Redis + 重启或数据库同步 | 仅供应商提示词缓存 + 托管面板 | 基础日志 |
| **安全与开源协议** | **100% Apache 2.0，零付费墙**（Fail-Closed `auth.Gate`、虚拟密钥、JWT/OAuth2、套接字级 SSRF 防护） | SSO、RBAC、审计日志为企业版付费 | 托管 SaaS 抽成与加价 | 开源 |

---

## 核心特性一览

- **三向入站协议统一接入**：无需修改现有 SDK 代码，即可将 OpenAI（`/v1/chat/completions`、有状态 `/v1/responses`、`/v1/realtime` WS）、Anthropic（`/v1/messages`）和 Google Gemini（`/v1beta/models/*`）请求透明路由至任意后端供应商。
- **内置 MCP 工具网关**：通过 JSON-RPC 2.0 Streamable HTTP（`/v1/mcp`）与 REST 工具目录（`/v1/mcp/tools`）聚合上游 MCP 服务器，原生支持按密钥配置工具白名单与套接字级 SSRF 防护。
- **138 家内置供应商与多账号 `KeyPool`**：开箱支持 18 家原生/企业级供应商（含 ElevenLabs、Deepgram、Black Forest Labs FLUX、IBM watsonx.ai）、120 个声明式预设及任意自定义 OpenAI 兼容端点（与 `/v1/models` 一同通过 `GET /v1/providers` 动态发现）；支持多密钥轮询调度与 HTTP 429/401/403 指数退避冷却故障转移。
- **OpenRouter 级路由与高可用**：内置 `ogem/auto` 动态复杂度自动路由、`zdr` / `max_price` / `sort` 精细约束、`transforms: ["middle-out"]` 上下文压缩、多区域推测性对冲及按端点独立运行的三态熔断器。
- **语义缓存、可观测性与零停机热重载**：内置真实向量嵌入语义缓存（内存或 Valkey HA）、OpenTelemetry `gen_ai.*` 链路追踪、Prometheus `/metrics`、`/v1/generation` 归因成本查询，以及 `SIGHUP` / `POST /admin/api/reload` 原子热重载。
- **零信任安全防线（永久免费）**：默认安全拒绝（Fail-Closed）`auth.Gate`、虚拟密钥持久化、JWT/OAuth2、提示词注入护栏、SSE 流式 PII 脱敏与套接字级 SSRF 防护全部免费开放。

---

## 30 秒快速开始

### 1. Docker Compose 完整栈（Ogem + Valkey + Prometheus）

使用 [`docker-compose.yml`](../../docker-compose.yml) 与 [`.env.template`](../../.env.template) 一键启动生产级服务栈：

```bash
cp .env.template .env
# 编辑 .env，设置 OPEN_GEMINI_API_KEY 以及至少一个供应商密钥（例如 OPENAI_API_KEY）
docker compose up -d

# 验证服务健康状态
curl -fsS http://localhost:8080/healthz
```

### 2. 从源码构建单静态二进制（Go 1.26+）

```bash
go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
OPEN_GEMINI_API_KEY="ogem-master-secret" \
OPENAI_API_KEY="sk-..." \
./ogem
```

### 3. 发送首次请求（`curl`）

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "messages": [
      {"role": "user", "content": "用一句话介绍 Ogem 的多区域推测性对冲。"}
    ]
  }'
```

### 4. 即插即用接入 Claude Code 与 Gemini CLI

```bash
# Claude Code / Anthropic SDK（/v1/messages → claude-sonnet-5-5 或任意后端）
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

# Gemini CLI / Google GenAI SDK（/v1beta/models/* → gemini-3.8-flash 或任意后端）
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"
```

在同一个网关实例中，直接传入 `"model": "ogem/auto"` 即可根据请求复杂度自动路由到最合适的模型层级。

> **仅限本地开发提示：** Ogem 默认采用 **Fail-Closed（未认证即拒绝）** 策略。若需在本地免认证调试，请显式设置 `ALLOW_UNAUTHENTICATED=true`（切勿在生产环境开启）。

---

## 详细文档

以下详细参考指南目前以 **英文（English）** 提供：

| 参考文档（英文） | 核心内容 |
|---|---|
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI 完整接口（`/v1/chat/completions`、`/v1/responses`、`/v1/realtime`、`/v1/models`、`GET /v1/providers`）、Anthropic `/v1/messages`（Claude Code）、Gemini `/v1beta/models/*`（Gemini CLI）、MCP `/v1/mcp` 与 `/v1/generation` 归因查询 |
| [Supported Providers](../providers.md) | 18 家原生/企业级供应商、5 大分类 120 个声明式预设、`GET /v1/providers` 发现接口、多账号 `KeyPool` 轮换与自定义端点配置 |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto` 自动路由、`provider` 约束（ZDR/限价/排序）、`middle-out` 压缩、多区域推测性对冲、三态熔断器与 `@batch` 批处理 |
| [Security & Operations](../security-and-operations.md) | `auth.Gate` / 虚拟密钥 / JWT 与 OAuth2、护栏与流式 SSE PII 脱敏、SSRF 防护、语义缓存与 Valkey HA、OTel / Prometheus / `SIGHUP` 热重载 |
| [Configuration Reference](../configuration.md) | 完整 YAML 配置项说明、环境变量覆盖规则、热重载与生产调优参考 |
| [SDKs & Development](../sdks-and-development.md) | 官方 Go、Python 与 JS/TS SDK、`go test -race ./...` 测试、静态检查、安全扫描及多架构 Docker 构建 |

**根目录核心配置文件：**
- [`config.yaml`](../../config.yaml) — 供应商、路由、对冲、熔断器、护栏与 MCP 参考配置
- [`.env.template`](../../.env.template) — 认证、安全、可观测性及 138 家内置供应商环境变量模板
- [`docker-compose.yml`](../../docker-compose.yml) — Ogem + Valkey + Prometheus 容器编排文件

---

## 许可证与贡献指南

- **开源协议**：本项目基于 [Apache 2.0 许可证](../../LICENSE) 发布。
- **参与贡献**：提交 Pull Request 前，请先阅读 [贡献者许可协议（CLA）](../../CLA.md) 与 [行为准则（Code of Conduct）](../../CODE_OF_CONDUCT.md)。
