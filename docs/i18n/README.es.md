[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | **Español**

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem es un gateway de IA de alto rendimiento escrito en **Go 1.26+** que se distribuye como un único binario estático (~25 MB de RAM, arranque en frío <20 ms). Unifica **tres protocolos de entrada nativos** (OpenAI + Anthropic Messages + Google Gemini v1beta), un **MCP Gateway** integrado, **138 proveedores integrados** (18 nativos/empresariales + 120 presets declarativos + endpoints OpenAI personalizados), rotación multicuenta **`KeyPool`** y enrutamiento por solicitud al nivel de OpenRouter, sin ninguna dependencia de Python, Postgres ni Prisma.

Todas las capacidades empresariales —seguridad, enrutamiento, guardrails, MCP, caché semántica, observabilidad y multitenencia— son **100 % Apache 2.0 y siempre gratuitas, sin muros de pago**.

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| Capacidad | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Despliegue y consumo** | Binario estático único (~25 MB RAM, <20 ms de arranque) + Docker Compose | Runtime de Python + Postgres + Prisma | SaaS gestionado (no autoalojado) | Binario ligero en Go |
| **3 protocolos de entrada** | **OpenAI** (`/v1/chat/completions`, `/v1/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + adaptadores parciales | OpenAI + Anthropic beta | Enfocado en CLI de OpenAI, Claude y Gemini |
| **Proveedores y `KeyPool`** | **138 integrados** (18 nativos + 120 presets + personalizados, superando los ~110 de LiteLLM) con **`KeyPool`** 429 cooldown y `GET /v1/providers` | ~110 proveedores reales vía SDKs de Python / router manual | Catálogo SaaS gestionado | Rotación de cuentas CLI / OAuth |
| **Enrutamiento y hedging** | Router **`ogem/auto`**, `models`, `provider` (ZDR, precio máximo, ordenación), `transforms: ["middle-out"]`, hedging multirregión | Fallbacks básicos y etiquetas | Nativo (`openrouter/auto`, `provider`), sin hedging configurable | Solo failover de cuentas |
| **MCP y fiabilidad** | **MCP Gateway** integrado (`/v1/mcp`, listas permitidas por clave) + **circuit breakers de 3 estados** + guardrails + redacción PII en SSE | Guardrails, PII y MCP a menudo de pago | Moderación básica | No incluido |
| **Caché, telemetría y recarga** | Caché semántica vectorial + Valkey HA + OTel `gen_ai.*`, Prometheus `/metrics`, `/v1/generation` + recarga `SIGHUP` sin cortes | Redis externo + reinicio / sincronización DB | Caché del proveedor + panel SaaS | Logs básicos |
| **Seguridad y licencia** | **100 % Apache 2.0, sin muros de pago** (`auth.Gate` fail-closed, claves virtuales, JWT/OAuth2, defensa SSRF a nivel de socket) | SSO, RBAC y auditoría en plan Enterprise | Comisiones y margen SaaS | Código abierto |

---

## Características clave

- **3 protocolos de entrada nativos**: enruta de forma transparente peticiones OpenAI (`/v1/chat/completions`, `/v1/responses` con estado, `/v1/realtime` WS), Anthropic (`/v1/messages`) y Google Gemini (`/v1beta/models/*`) hacia cualquier proveedor sin reescribir SDKs.
- **MCP Gateway integrado**: agrega servidores MCP mediante JSON-RPC 2.0 Streamable HTTP (`/v1/mcp`) y catálogo REST (`/v1/mcp/tools`), con listas de herramientas permitidas por clave y defensa SSRF a nivel de socket.
- **138 proveedores integrados y `KeyPool` multicuenta**: incluye 18 proveedores nativos/empresariales (incl. ElevenLabs, Deepgram, Black Forest Labs FLUX e IBM watsonx.ai), 120 presets declarativos y endpoints OpenAI personalizados —descubribles mediante `GET /v1/providers` junto a `/v1/models`—, con rotación round-robin y failover automático por cooldown ante HTTP 429/401/403.
- **Enrutamiento inteligente y resiliencia**: selección dinámica por complejidad con `ogem/auto`, restricciones `zdr`/`max_price`/`sort`, compresión de contexto `transforms: ["middle-out"]`, hedging especulativo multirregión y circuit breakers de 3 estados por endpoint.
- **Caché semántica, telemetría y recarga sin cortes**: caché semántica basada en embeddings (en memoria o Valkey HA), OpenTelemetry `gen_ai.*`, Prometheus `/metrics`, atribución de costos en `/v1/generation` y recarga atómica con `SIGHUP` o `POST /admin/api/reload`.
- **Seguridad Zero-Trust (siempre gratis)**: perímetro fail-closed `auth.Gate`, claves virtuales persistentes, JWT/OAuth2, guardrails contra inyección de prompts, redacción PII en streaming SSE y defensa SSRF a nivel de socket sin muros de pago.

---

## Inicio rápido en 30 segundos

### 1. Stack con Docker Compose (Ogem + Valkey + Prometheus)

Levanta el entorno completo de producción usando [`docker-compose.yml`](../../docker-compose.yml) y [`.env.template`](../../.env.template):

```bash
cp .env.template .env
# Edita .env y define OPEN_GEMINI_API_KEY junto con al menos una clave de proveedor (p. ej. OPENAI_API_KEY)
docker compose up -d

# Comprueba el estado de salud
curl -fsS http://localhost:8080/healthz
```

### 2. Binario estático único desde el código fuente (Go 1.26+)

```bash
go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
OPEN_GEMINI_API_KEY="ogem-master-secret" \
OPENAI_API_KEY="sk-..." \
./ogem
```

### 3. Primera solicitud (`curl`)

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "messages": [
      {"role": "user", "content": "Explica en una frase qué aporta el hedging multirregión de Ogem."}
    ]
  }'
```

### 4. Conexión directa con Claude Code y Gemini CLI

```bash
# Claude Code / SDK de Anthropic (/v1/messages → claude-sonnet-5-5 o cualquier backend)
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

# Gemini CLI / SDK de Google GenAI (/v1beta/models/* → gemini-3.8-flash o cualquier backend)
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"
```

Desde el mismo gateway también puedes usar `"model": "ogem/auto"` para enrutar automáticamente según la complejidad de cada solicitud.

> **Solo para desarrollo local:** Ogem opera en modo **fail-closed** por defecto. Si necesitas ejecutarlo localmente sin autenticación, configura explícitamente `ALLOW_UNAUTHENTICATED=true` (nunca en producción).

---

## Documentación detallada

Las siguientes guías de referencia están redactadas **en inglés (English)**:

| Guía (en inglés) | Contenido |
|---|---|
| [Protocols & APIs](../protocols-and-apis.md) | API completa de OpenAI (`/v1/chat/completions`, `/v1/responses`, `/v1/realtime`, `/v1/models`, `GET /v1/providers`), Anthropic `/v1/messages` (Claude Code), Gemini `/v1beta/models/*` (Gemini CLI), MCP `/v1/mcp` y atribución `/v1/generation` |
| [Supported Providers](../providers.md) | 18 proveedores nativos/empresariales, 120 presets declarativos en 5 categorías, descubrimiento `GET /v1/providers`, rotación multicuenta `KeyPool` y proveedores personalizados |
| [Routing & Reliability](../routing-and-reliability.md) | Router `ogem/auto`, restricciones `provider` (ZDR, precio, ordenación), compresión `middle-out`, hedging multirregión, circuit breakers de 3 estados y `@batch` |
| [Security & Operations](../security-and-operations.md) | `auth.Gate`, claves virtuales, JWT/OAuth2, guardrails y redacción PII en SSE, defensa SSRF, caché semántica con Valkey HA, OTel, Prometheus y recarga `SIGHUP` |
| [Configuration Reference](../configuration.md) | Esquema completo de configuración YAML, prioridad de variables de entorno, recarga en caliente y ajuste en producción |
| [SDKs & Development](../sdks-and-development.md) | SDKs oficiales (Go, Python y JS/TS), pruebas (`go test -race ./...`), linters, escaneo de seguridad y compilación Docker multiarquitectura |

**Archivos principales de configuración y despliegue:**
- [`config.yaml`](../../config.yaml) — configuración de referencia para proveedores, enrutamiento, hedging, circuit breakers, guardrails y MCP
- [`.env.template`](../../.env.template) — plantilla de variables de entorno para autenticación, seguridad, telemetría y 138 proveedores integrados
- [`docker-compose.yml`](../../docker-compose.yml) — definición del stack Ogem + Valkey + Prometheus

---

## Licencia y contribuciones

- **Licencia**: distribuido bajo la [Licencia Apache 2.0](../../LICENSE).
- **Contribuciones**: revisa el [Acuerdo de Licencia de Colaborador (CLA)](../../CLA.md) y el [Código de Conducta](../../CODE_OF_CONDUCT.md) antes de enviar un Pull Request.
