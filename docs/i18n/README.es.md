[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | **Español**

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem es un gateway de IA de alto rendimiento escrito en **Go 1.26+** en un único binario estático (~25 MB de RAM, arranque en frío <20 ms). Unifica **tres protocolos de entrada nativos** (OpenAI + alias OpenRouter `/api/v1/*`, Anthropic Messages y Google Gemini v1beta), un **MCP Gateway**, **137 proveedores integrados** (17 nativos/empresariales + 120 presets + personalizados), rotación multicuenta universal **`<PROVIDER>_API_KEYS` `KeyPool`**, enrutamiento al nivel de OpenRouter (`:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/<name>`, `model_aliases`) y una consola **`/admin`** integrada de 4 pestañas—**100 % Apache 2.0 y sin muros de pago**.

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| Capacidad | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Despliegue y consumo** | Binario estático único (~25 MB RAM, <20 ms arranque), inicio sin config, `ogem run` y Go `gateway` embebible | Python + Postgres + Prisma | SaaS gestionado | Binario Go + `sdk/cliproxy` |
| **3 protocolos de entrada** | **OpenAI** (`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + adaptadores parciales | OpenAI + Anthropic beta | OpenAI + Claude/Gemini CLI |
| **Proveedores y `KeyPool`** | **137 integrados** (17 nativos + 120 presets + personalizados) con `<PROVIDER>_API_KEYS` universal (cooldown 429) y `GET /v1/providers` | ~110 proveedores vía Python SDKs / router manual | Catálogo gestionado | Cuentas CLI / OAuth |
| **Enrutamiento y hedging** | `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/*`, `model_aliases`, `provider`, `middle-out`, hedging, breakers de 3 estados | Fallbacks básicos y etiquetas | Nativo (`openrouter/auto`, variantes, `provider`) | Solo failover + alias |
| **MCP, guardrails y UI Admin** | **MCP** integrado (`/v1/mcp`), guardrails, redacción PII en SSE y consola `/admin` de 4 pestañas sin dependencias | Guardrails/MCP/UI a menudo Enterprise | Panel SaaS + moderación básica | No incluido |
| **Caché, telemetría y recarga** | Caché semántica versionada + Valkey HA + OTel `gen_ai.*`, Prometheus `/metrics`, `/v1/generation`, `/v1/credits` + recarga `SIGHUP` | Redis externo; auditoría de pago | Panel SaaS + `/v1/generation` y `/v1/credits` | Logs básicos |
| **Seguridad y licencia** | **100 % Apache 2.0, sin muros de pago** (`auth.Gate` fail-closed, claves virtuales, JWT/OAuth2, defensa SSRF a nivel de socket) | SSO, RBAC y auditoría de pago | Comisiones y margen SaaS | Código abierto |

---

## Características clave

- **Inicio sin configuración y cambio en 1 clic**: arranca al instante solo con variables de entorno (`--detect-local` descubre Ollama/LM Studio/vLLM/SGLang), migra LiteLLM o CLIProxyAPI con `ogem migrate`, conecta agentes de código en 1 comando con `ogem env` y administra todo desde `/admin`.
- **Proxy Go en proceso y CLI efímero (`ogem run`)**: embebe Ogem directamente en Go con `github.com/yanolja/ogem/gateway` (llamadas sin sockets `ChatCompletion`/`ChatCompletionStream`, HTTP en memoria `Handler()`/`RoundTripper()`/`HTTPClient()` o servidor embebido `Start(ctx)`/`Run(ctx)`), o envuelve cualquier agente CLI sin demonio con `ogem run -- claude`.
- **3 protocolos de entrada nativos**: enruta peticiones OpenAI (`/v1/*` y alias OpenRouter `/api/v1/*`, `/v1/responses`, `/v1/realtime` WS), Anthropic (`/v1/messages`) y Google Gemini (`/v1beta/models/*`) hacia cualquier proveedor sin cambiar SDKs.
- **137 proveedores integrados y `KeyPool` universal**: 17 nativos/empresariales (incl. ElevenLabs, Deepgram, BFL FLUX e IBM watsonx.ai), 120 presets declarativos y endpoints personalizados (`GET /v1/providers`), con failover 429/401/403 y atestación ZDR.
- **Enrutamiento inteligente y seguridad Zero-Trust**: `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/<name>`, `model_aliases` con comodines, filtros `provider`, `middle-out`, hedging especulativo, breakers de 3 estados, `auth.Gate`, guardrails, PII en SSE, defensa SSRF, caché semántica y recarga `SIGHUP` gratis.

---

## Inicio rápido — Arranque y cambio en 1 clic

### 1. Instalación en 1 línea e inicio sin `config.yaml`

```bash
# Binario estático único verificado con SHA-256 (Linux/macOS amd64/arm64)
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# Arranque inmediato solo con variables de entorno (añade --detect-local para Ollama/LM Studio/vLLM/SGLang)
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem
# Utilidades CLI integradas: ogem init | ogem doctor | ogem providers
```

### 2. Migración y conexión de agentes en 1 comando

```bash
# Migra LiteLLM o CLIProxyAPI (secretos aislados en .env, nunca en YAML)
ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env

# Conecta Claude Code, Codex, Gemini CLI u OpenRouter en 1 comando
eval "$(ogem env --target claude-code)"   # también: codex | gemini-cli | openrouter | cursor | all

# O ejecuta cualquier CLI con un proxy efímero sin demonio (127.0.0.1:0, token de sesión de 256 bits)
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem run -- claude
```

### 3. Primera solicitud y consola `/admin`

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-6.2-sol", "messages": [{"role": "user", "content": "Explica en una frase qué aporta el hedging multirregión de Ogem."}]}'
```

Abre **`http://localhost:8080/admin`** para usar la consola de 4 pestañas (Resumen y pools de cuentas, Claves virtuales y Quick Connect, Explorador de 137 proveedores y API Playground).

> **Solo para desarrollo local:** Ogem opera en modo **fail-closed** por defecto (`ALLOW_UNAUTHENTICATED=false`). Configura explícitamente `ALLOW_UNAUTHENTICATED=true` solo para pruebas locales sin clave.

### 4. Despliegue en 1 clic en la nube, Kubernetes y Docker

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **Render** ([`render.yaml`](../../render.yaml)) y **Railway** ([`railway.toml`](../../railway.toml)): despliegue en 1 clic con `AUTO_DISCOVER=true` y `/healthz`.
- **Fly.io** ([`fly.toml`](../../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`.
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`.
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml)): `cp .env.template .env && docker compose up -d` (Ogem + Valkey 8 AOF + Prometheus).

---

## Documentación detallada

Las siguientes guías de referencia están redactadas **en inglés (English)**:

| Guía (en inglés) | Contenido |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | Inicio sin configuración (`scripts/install.sh`, `--detect-local`, `ogem init`/`doctor`/`providers`), `ogem run` efímero, Go `gateway` embebible, cambio desde OpenRouter (`/api/v1/*`), LiteLLM y CLIProxyAPI (`ogem migrate`, `ogem env`), despliegue cloud/K8s y `/admin` |
| [Protocols & APIs](../protocols-and-apis.md) | API completa de OpenAI (`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime`, `/v1/credits`, `GET /v1/providers`), Anthropic `/v1/messages`, Gemini `/v1beta/*`, MCP `/v1/mcp` y `/v1/generation` |
| [Supported Providers](../providers.md) | 17 proveedores nativos/empresariales, 120 presets declarativos en 5 categorías, `GET /v1/providers`, rotación multicuenta `KeyPool` universal y proveedores personalizados |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto`, variantes `:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/<name>`, `model_aliases`, restricciones `provider`, `middle-out`, hedging, circuit breakers de 3 estados y `@batch` |
| [Security & Operations](../security-and-operations.md) | `auth.Gate`, claves virtuales, JWT/OAuth2, guardrails y redacción PII en SSE, defensa SSRF, caché semántica con Valkey HA, OTel, Prometheus y recarga `SIGHUP` |
| [Configuration Reference](../configuration.md) | Auto-descubrimiento sin configuración, subcomandos CLI, esquema YAML completo, `<PROVIDER>_API_KEYS` y despliegue en Render/Railway/Fly.io/Helm/Docker |
| [SDKs & Development](../sdks-and-development.md) | SDKs oficiales (Go, Python y JS/TS), pruebas (`go test -race ./...`), linters, escaneo de seguridad y compilación Docker multiarquitectura |

---

## Licencia y contribuciones

- **Licencia**: distribuido bajo la [Licencia Apache 2.0](../../LICENSE).
- **Contribuciones**: revisa el [Acuerdo de Licencia de Colaborador (CLA)](../../CLA.md) y el [Código de Conducta](../../CODE_OF_CONDUCT.md) antes de enviar un Pull Request.
