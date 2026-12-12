[English](../../README.md) | [한국어](./README.ko.md) | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | **Español**

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem es un gateway empresarial de IA de alto rendimiento escrito en **Go 1.26+** en un único binario estático (~25 MB de RAM, arranque en frío <20 ms, sin Python ni Prisma). Unifica **tres protocolos de entrada nativos** (OpenAI + alias OpenRouter `/api/v1/*` + WebSocket `/v1/responses` y `/backend-api/codex/responses`, Anthropic Messages + Vertex AI Batch Prediction y Google Gemini `v1beta`), un **MCP Gateway**, **137 proveedores integrados** (17 nativos/empresariales + 120 presets + personalizados + `provider_credentials` por cuenta con aislamiento de proxy HTTP/SOCKS5 + pool OAuth opcional), persistencia SQL **SQLite (WAL) embebido y PostgreSQL (`pgx/v5`)**, **RBAC de 5 roles**, SSO OIDC, registros de auditoría encadenados con SHA-256, cifrado de sobre AES-256-GCM/KMS y un **Workbench React 19 y plano de control RBAC (`/#/admin`, `<100 KiB` precomprimido con Brotli)**—**100 % Apache 2.0 y sin muros de pago**.

![Workbench web de Ogem: un prompt, tres modelos en paralelo con latencia, tokens y coste](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| Capacidad | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Runtime y persistencia** | Binario estático único (~25 MB RAM, <20 ms arranque), **SQLite (WAL)** en Go puro + **PostgreSQL (`pgx/v5`)**, `ogem run`, `ogem serve --watch` y Go `gateway` embebible | Python + Postgres + Prisma | SaaS gestionado | Binario Go + `sdk/cliproxy` |
| **3 protocolos de entrada** | **OpenAI** (`/v1/*`, `/api/v1/*`, HTTP y WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + adaptadores parciales | OpenAI + Anthropic beta | OpenAI + Claude/Gemini CLI |
| **Proveedores y pools de credenciales** | **137 integrados** (17 nativos + 120 presets + personalizados), `<PROVIDER>_API_KEYS` `KeyPool`, `provider_credentials` por cuenta (HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`) y `oauth_pool` opcional (`ogem login`) | ~110 proveedores vía Python SDKs / router manual | Catálogo gestionado | Cuentas CLI / OAuth |
| **Enrutamiento inteligente y fiabilidad** | `ogem/auto`, `fill_first` y `usage_based`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, sufijos `model(high\|16384\|none)` + saneador de razonamiento, fallbacks `context_window`/`content_policy`, cooldowns por modelo, afinidad `prompt_cache_key` resistente a compactación, `payload_rules`, `keepalive`, failover HTTP-200 `stream_bootstrap`, `residency_groups`, hedging, breakers de 3 estados | Fallbacks básicos y etiquetas | Nativo (`openrouter/auto`, variantes, `provider`) | Failover + alias + reglas payload |
| **RBAC, UI Admin, MCP y guardrails** | **Workbench React 19 y RBAC `/#/admin`** (`<100 KiB` br/gzip) + `/admin` embebido, RBAC de 5 roles + SSO OIDC + revocación `SessionManager` + JWT, MCP `2025-11-25`, Guardrails unificados + `ContentFilter` + Bedrock `ApplyGuardrail` y moderación HF, PII en SSE | SSO, RBAC, guardrails, MCP y UI de pago | Panel SaaS + moderación básica | No incluido |
| **Caché, auditoría y telemetría** | Caché Valkey/Redis semántica + replay SSE + embeddings, `SpendLogs` por lotes, `AuditLogs` con cadena SHA-256 (`/admin/api/audit/verify`) + ES/OCSF/webhook/syslog, spool redactado `diagnostics`, sincronización `remote_pricing`, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `usage_callback`, alertas proactivas | Redis externo; auditoría de pago | Panel SaaS + `/v1/generation` y `/v1/credits` | Logs básicos |
| **Seguridad y licencia** | **100 % Apache 2.0, sin muros de pago** (`auth.Gate` fail-closed, cifrado de sobre AES-256-GCM y KMS Vault/local, defensa SSRF `utils/safenet` incl. WS) | SSO, RBAC, KMS y auditoría de pago | Comisiones y margen SaaS | Código abierto |

---

## Características clave

- **Inicio sin configuración, recarga automática e incrustación Go**: arranca solo con variables de entorno (`--detect-local` descubre Ollama/LM Studio/vLLM/SGLang), recarga automáticamente ediciones y cambios de ConfigMap en Kubernetes con `ogem serve --watch` (`fsnotify`), migra LiteLLM/CLIProxyAPI con `ogem migrate`, conecta agentes CLI con `ogem env` / `ogem run -- claude`, o incrusta el gateway en Go mediante `github.com/yanolja/ogem/gateway`.
- **Persistencia SQL, RBAC y plano de control React 19 (`/#/admin`)**: **SQLite (WAL)** en Go puro (`CGO_ENABLED=0`) o **PostgreSQL (`pgx/v5`)** persiste `Organizations → Teams → Users → Virtual Keys` (rotación con periodo de gracia, bloqueo/desbloqueo y reinicio de presupuesto), `SpendLogs` por lotes y `AuditLogs` inmutables con cadena SHA-256 (`/admin/api/audit/verify`). Aplica RBAC de 5 roles (`platform_admin`, `org_admin`, `team_admin`, `viewer`, `service_account`), OIDC `group_role_mapping`/`admin_emails`, revocación instantánea `SessionManager`, `JWT` externo y UI React 19 precomprimida (`<100 KiB`) en `/#/admin`.
- **3 protocolos nativos y fiabilidad para CLI de código**: OpenAI (`/v1/*`, `/api/v1/*`, `/v1/realtime` WS y **WebSocket `/v1/responses` y `/backend-api/codex/responses`** con relé directo + puente HTTP/SSE), Anthropic `/v1/messages` (con Vertex AI Batch Prediction), Gemini `/v1beta/*` y MCP Streamable-HTTP (`/v1/mcp`). Incluye failover HTTP-200 `StreamBootstrapBuffering`, `keepalive` SSE y no-stream, `payload_rules` declarativas por JSON-path (`default`/`override`/`replace`/`filter`), spool redactado `diagnostics` solo para errores y sincronización `remote_pricing` con LiteLLM JSON protegida contra SSRF.
- **137 proveedores, pools de credenciales y enrutamiento avanzado**: 17 adaptadores nativos/empresariales (Vertex AI unificado Gemini+Claude, Bedrock `ApplyGuardrail`, moderación HuggingFace, ElevenLabs, Deepgram, BFL FLUX, IBM watsonx.ai) + 120 presets + `provider_credentials` por cuenta (HTTP/HTTPS/SOCKS5 `proxy_url`, `headers`, `prefix`, `excluded_models`, `priority`, `weight`) + `oauth_pool` opcional (desactivado por defecto, almacén AES-256-GCM, diario resistente a fallos, renovación proactiva min-heap, `ogem login`). Enrutamiento con `ogem/auto`, `fill_first` y `usage_based`, fallbacks `context_window`/`content_policy`, cooldowns por modelo, afinidad `prompt_cache_key` resistente a compactación, sufijos `model(high|16384|none)` + saneador entre proveedores, `residency_groups`, hedging y breakers de 3 estados.
- **Seguridad Zero-Trust, caché y observabilidad**: cifrado en reposo AES-256-GCM y sobre KMS (`LocalEnvelopeKMS`, HashiCorp Vault Transit, HTTP KMS), protección SSRF unificada `utils/safenet` (incl. WS), Guardrails unificados + `ContentFilter` + PII en SSE, caché Valkey/Redis semántica + replay SSE + embeddings, destinos de auditoría Elasticsearch/OCSF/webhook/syslog/SQL, exportadores Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `usage_callback` asíncrono y alertas Slack/JSON.

---

## Inicio rápido — Arranque y cambio en 1 clic

### 1. Instalación en 1 línea e inicio sin `config.yaml`

```bash
# Binario estático único verificado con SHA-256 (Linux/macOS amd64/arm64)
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# Arranque inmediato solo con variables de entorno (--detect-local para locales, --watch para autorecarga)
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem serve --watch
# Utilidades CLI integradas: ogem init | ogem doctor | ogem providers | ogem login <claude|codex|copilot|gemini>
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

### 3. Primera solicitud y plano de control Admin

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-5.4-mini", "messages": [{"role": "user", "content": "Explica los circuit breakers de 3 estados en una frase."}]}'
```

Abre **`http://localhost:8080/#/admin`** (con `ui_dir` / `OGEM_UI_DIR`) para el Workbench React 19 y plano de control RBAC (Claves, Orgs/Equipos/Usuarios, Gasto y verificador de auditoría, Operaciones), o **`http://localhost:8080/admin`** para la consola embebida sin dependencias.

> **Solo para desarrollo local:** Ogem opera en modo **fail-closed** por defecto (`ALLOW_UNAUTHENTICATED=false`). Configura explícitamente `ALLOW_UNAUTHENTICATED=true` solo para pruebas locales sin clave.

### 4. Despliegue en 1 clic en la nube, Kubernetes y Docker

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **GCP Cloud Run y gateways API**: contenedor sin root `USER 10001`, autenticación `API-KEY`, plano de control SQLite/PostgreSQL y callbacks de uso ([Configuration & Deployment](../configuration.md#5-deployment-options)).
- **Render** ([`render.yaml`](../../render.yaml)) y **Railway** ([`railway.toml`](../../railway.toml)): despliegue en 1 clic con `AUTO_DISCOVER=true` y `/healthz`.
- **Fly.io** ([`fly.toml`](../../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`.
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`.
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml)): `cp .env.template .env && docker compose up -d` (Ogem + Valkey 8 AOF + Prometheus).

---

## Documentación detallada

Las siguientes guías de referencia están redactadas **en inglés (English)**:

| Guía (en inglés) | Contenido |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | Inicio sin configuración (`scripts/install.sh`, `--detect-local`, `ogem init`/`doctor`/`providers`), `ogem run` efímero, Go `gateway` embebible, cambio desde OpenRouter (`/api/v1/*`), LiteLLM y CLIProxyAPI, despliegue cloud/K8s y consolas Admin |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI (HTTP y WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS, `/v1/moderations`, `GET /v1/providers`), `/api/v1/*`, Anthropic `/v1/messages`, Gemini `/v1beta/*`, MCP, ciclo de vida de claves (`/v1/keys/{id}`) y plano de control RBAC `/admin/api/*` |
| [Providers & KeyPool](../providers.md) | 17 proveedores nativos/empresariales (Vertex AI unificado Gemini+Claude, Bedrock `ApplyGuardrail`, moderación HF), 120 presets, `KeyPool`, `provider_credentials` por cuenta (proxies HTTP/SOCKS5, headers, prefijo, prioridad, peso) y endpoints opcionales `oauth-*` |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first` y `usage_based`, `ogem/auto`, variantes y sufijos `model(high\|16384\|none)` + saneador, `fallbacks` por clase de error, cooldowns por modelo, afinidad `prompt_cache_key` resistente a compactación, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap`, `residency_groups`, hedging y circuit breakers de 3 estados |
| [Security & Operations](../security-and-operations.md) | `database` SQLite (WAL) y PostgreSQL + `SpendLogs` por lotes, RBAC de 5 roles + OIDC SSO + `SessionManager` + `jwt`, cifrado AES-256-GCM y KMS Vault/local, defensa SSRF `utils/safenet`, Guardrails + `ContentFilter`, cadena de auditoría SHA-256 + SIEM, spool `diagnostics`, `remote_pricing`, `watch_config`, caché Valkey semántica/SSE/embeddings, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL y `oauth_pool` |
| [Configuration & Deployment](../configuration.md) | Auto-descubrimiento, subcomandos CLI (`ogem serve --watch`, `ogem login`), esquema YAML completo, variables de entorno, persistencia SQLite/PostgreSQL/Valkey y despliegue en Cloud Run/Render/Railway/Fly.io/Helm/Docker |
| [SDKs & Development](../sdks-and-development.md) | SDKs oficiales (Go, Python y JS/TS), pruebas (`go test -race ./...`), linters, escaneo de seguridad y compilación Docker multiarquitectura |

---

## Licencia y contribuciones

- **Licencia**: distribuido bajo la [Licencia Apache 2.0](../../LICENSE).
- **Contribuciones**: revisa el [Acuerdo de Licencia de Colaborador (CLA)](../../CLA.md) y el [Código de Conducta](../../CODE_OF_CONDUCT.md) antes de enviar un Pull Request.
