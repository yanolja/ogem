[English](../../README.md) | **한국어** | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem은 **Go 1.26+**으로 작성된 초경량 단일 정적 바이너리 엔터프라이즈 AI 게이트웨이입니다(~25 MB RAM, <20 ms 콜드 스타트, Python/Prisma 오버헤드 제로). **3방향 통합 인바운드 프로토콜**(OpenAI + OpenRouter `/api/v1/*` + WebSocket `/v1/responses`·`/backend-api/codex/responses`, Anthropic Messages + Vertex AI 배치, Google Gemini `v1beta`), **네이티브 클라우드 SDK 패스스루**(`/bedrock/*`, `/vertex_ai/*`, `/vertex_ai/live`, `/v1beta/live`), **특화 데이터 플레인 API**(Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals), **엔터프라이즈 MCP 게이트웨이**(OAuth 2.1, 레거시 SSE, `stdio`, 툴셋, BM25 검색) & **A2A 에이전트 프록시**(5종 브리지 + HTTP 423 킬스위치), **137개 기본 프로바이더**, **SQLite(WAL)·PostgreSQL(`pgx/v5`)** 영속화, **5-역할 RBAC · OIDC · SAML 2.0 SP · SCIM v2**, **5종 클라우드 시크릿 매니저**, **5종 턴키 가드레일 어댑터**(`during_call`/섀도우 모드), **FinOps FOCUS 1.0 및 10종 관측성 싱크**, 그리고 Brotli 사전 압축(`<100 KiB`) **React 19 워크벤치 & RBAC 관리자 컨트롤 플레인(`/#/admin`)**을 하나의 바이너리에 담았습니다 (**100% Apache 2.0, 페이월 없음**).

![Ogem 웹 워크벤치: 하나의 프롬프트로 세 모델의 응답·지연 시간·토큰·비용을 나란히 비교](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 항목 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **런타임 및 영속성** | 단일 정적 바이너리 (~25 MB RAM, <20 ms 시작), 순수 Go **SQLite(WAL)** + **PostgreSQL(`pgx/v5`)**, `ogem run`, `ogem serve --watch`, 임베디드 Go `gateway` | Python + Postgres + Prisma | 호스팅 SaaS 전용 | 경량 Go 바이너리 + `sdk/cliproxy` |
| **프로토콜, 클라우드 패스스루 & 데이터 API** | **OpenAI** (`/v1/*`, `/api/v1/*`, HTTP·WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS), **Anthropic** `/v1/messages`, **Gemini** `/v1beta/*`, **클라우드 패스스루**(`/bedrock/*`, `/vertex_ai/*`, Live WS), **Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals** | OpenAI + 일부 어댑터 | OpenAI + Anthropic 베타 | OpenAI + Claude/Gemini CLI |
| **프로바이더 및 자격 증명 풀** | **137개 기본**(네이티브 17 + 프리셋 120 + 커스텀), `<PROVIDER>_API_KEYS` `KeyPool`, 계정별 `provider_credentials`(HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`), 옵트인 `oauth_pool`(`ogem login`) | 약 110개 Python SDK 래퍼 / 수동 라우터 | 호스팅 카탈로그 | 소비자 CLI / OAuth 풀 |
| **스마트 라우팅 & 프록시 신뢰성** | `ogem/auto`, `fill_first`·`usage_based`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, 인라인 `model(high\|16384\|none)` + 추론 정제기, `context_window`/`content_policy` 폴백, 모델 단위 쿨다운, `prompt_cache_key`·압축 복원 세션 어피니티, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap` 페일오버, `residency_groups`, 헤징, 3단계 브레이커 | 기본 폴백 및 태그 | 네이티브 (`openrouter/auto`, 변형 접미사, `provider`) | 계정 페일오버 + 별칭 + 페이로드 규칙 |
| **ID, RBAC, 관리자 UI, MCP, A2A & 가드레일** | **React 19 워크벤치 & RBAC `/#/admin`**(SAML 버튼 + **Enterprise** 탭) + `/admin`, **5-역할 RBAC + OIDC + SAML 2.0 SP + SCIM v2** + JWT, **엔터프라이즈 MCP**(OAuth 2.1, SSE, `stdio`, 툴셋, BM25) + **A2A 프록시**(5종 브리지 + HTTP 423 킬스위치), **5종 가드레일**(Presidio, Lakera, Azure, OpenAI, Bedrock) + `during_call`/섀도우 모드 | SSO·SAML·SCIM·RBAC·가드레일·MCP·A2A·UI 유료 | 호스팅 UI + 기본 모더레이션 | 미지원 |
| **시크릿, 캐시, FinOps & 텔레메트리** | **5종 클라우드 시크릿 매니저**(Vault, AWS, GCP, Azure, Conjur) + 가상 키 미러링, Valkey/Redis 시맨틱·SSE 리플레이·임베딩 캐시, SHA-256 `AuditLogs` + SIEM, **GCS, FinOps FOCUS 1.0, HMAC 웹훅 팬아웃, Braintrust, Helicone, PostHog, Arize Phoenix**, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `usage_callback`, 알림 | 시크릿 매니저·감사·SSO 유료 | 호스팅 UI + `/v1/generation`, `/v1/credits` | 기본 로그 |
| **보안 및 라이선스** | **100% Apache 2.0, 페이월 없음** (Fail-Closed `auth.Gate`, AES-256-GCM & KMS 봉투 암호화, 통합 `utils/safenet` SSRF 방어(WS 포함)) | 엔터프라이즈 기능 유료 | 매니지드 SaaS 수수료 | 오픈소스 |

---

## 핵심 기능 한눈에 보기

- **무설정 시작, 자동 리로드 & 인프로세스 Go 임베딩**: 환경 변수만으로 즉시 실행하고(`--detect-local`로 Ollama/LM Studio/vLLM/SGLang 자동 탐지), `ogem serve --watch`(`fsnotify`)로 파일 수정 및 Kubernetes ConfigMap 교체를 자동 리로드하며, `ogem migrate`로 LiteLLM/CLIProxyAPI 설정을 변환하고 `ogem env`, `ogem run -- claude`, 또는 `github.com/yanolja/ogem/gateway` 임베딩으로 즉시 연동합니다.
- **엔터프라이즈 ID, 시크릿 매니저 & React 19 컨트롤 플레인(`/#/admin`)**: 순수 Go **SQLite(WAL)**(`CGO_ENABLED=0`) 또는 **PostgreSQL(`pgx/v5`)**로 `Organizations → Teams → Users → Virtual Keys`, 배치 `SpendLogs`, SHA-256 해시 체인 `AuditLogs`를 영속화합니다. 5-역할 RBAC, **OIDC SSO**, **순수 Go SAML 2.0 SP**(exc-c14n XMLDSig + XSW/리플레이 방어), **SCIM v2**(`/scim/v2/*`, 비활성화/삭제 시 세션 및 가상 키 즉시 해지), **5종 클라우드 시크릿 매니저**(Vault KV v1/v2 + AppRole, AWS SigV4, GCP ADC, Azure Entra/IMDS, Conjur, `secret://` 해석 및 가상 키 미러링), 그리고 SAML 로그인 및 지연 로드 **Enterprise** 탭이 포함된 React 19 `/#/admin` UI(`<100 KiB`)를 제공합니다.
- **통합 프로토콜, 클라우드 패스스루 & 특화 데이터 플레인 API**: OpenAI(`/v1/*`, `/api/v1/*`, HTTP·WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS), Anthropic `/v1/messages`(Vertex AI 배치 포함), Gemini `/v1beta/*`, **네이티브 클라우드 SDK 패스스루**(`/bedrock/*` SigV4 + EventStream, `/vertex_ai/*` ADC, `/vertex_ai/live`·`/v1beta/live` 양방향 WS), 그리고 **특화 API**(Vector Stores & RAG `/v1/vector_stores*`·`/v1/rag/*`, Videos `/v1/videos*` Sora/Veo/Runway/fal, OCR `/v1/ocr`, Search `/v1/search`, 버전 관리 Prompts `/v1/prompts*` + 채팅 `prompt_id`, Evals `/v1/evals*`)를 지원합니다.
- **엔터프라이즈 MCP 게이트웨이, A2A 프록시 & 턴키 가드레일**: **MCP 게이트웨이**(`/v1/mcp*`)는 OAuth 2.1(RFC 9728/8414/7591 DCR + PKCE S256), 5종 업스트림 인증, 레거시 HTTP+SSE(`/v1/mcp/sse`, `/v1/mcp/messages`), `stdio` 서브프로세스, `X-MCP-Toolset`, 툴별 비용 계측, BM25 `ogem_search_tools` 및 동적 CRUD를 제공합니다. **A2A 프록시 & 레지스트리**(`/.well-known/agent.json`, `/a2a/{id}/*`, `/v1/agents*`)는 5종 브리지(`a2a`, `vertex_agent`, `bedrock_agentcore`, `langgraph`, `azure_foundry`), Fail-Closed RBAC 및 1클릭 **HTTP 423 킬스위치**를 지원합니다. 계층형 **가드레일 `PolicyRouter`**(`global -> org -> team -> key`)는 5종 턴키 어댑터(**Presidio, Lakera v2, Azure Content Safety, OpenAI Moderation, AWS Bedrock Guardrails**)와 6가지 실행 모드(`pre_call`, 병렬 `during_call`, `post_call`, `logging_only`, `pre_mcp_call`, `post_mcp_call`)를 제공합니다.
- **137개 프로바이더, 스마트 라우팅, FinOps & 관측성**: 네이티브 17종 + 120개 프리셋 + 계정별 `provider_credentials` + 옵트인 `oauth_pool`, `ogem/auto`, `fill_first`/`usage_based`, 오류 유형별 폴백, 세션 어피니티, `residency_groups`, 헤징, 3단계 브레이커를 제공합니다. AES-256-GCM/KMS 암호화, `utils/safenet` SSRF 방어, Valkey 시맨틱/스트림/임베딩 캐시, SIEM 감사 싱크, 그리고 **FinOps/관측성 익스포터**(GCS JSONL/gzip, **CNCF FOCUS 1.0**, HMAC 웹훅 팬아웃, Braintrust, Helicone, PostHog, Arize Phoenix, Datadog, OTel, Langfuse, ClickHouse, S3-JSONL, `usage_callback`, 능동 알림)를 모두 무료로 제공합니다.

---

## 빠른 시작: 원클릭 시작 및 전환

### 1. 한 줄 설치 & 무설정 즉시 실행 (`config.yaml` 불필요)

```bash
# SHA-256 검증된 단일 정적 바이너리 설치 (Linux/macOS amd64/arm64)
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# 환경 변수만으로 즉시 실행 (--detect-local 로컬 탐지, --watch 자동 핫 리로드)
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem serve --watch
# 내장 CLI 도구: ogem init | ogem doctor | ogem providers | ogem login <claude|codex|copilot|gemini>
```

### 2. 한 줄 마이그레이션 & 코딩 에이전트 전환

```bash
# LiteLLM 또는 CLIProxyAPI 설정 1클릭 변환 (비밀 키는 .env로 분리, YAML에 절대 미저장)
ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env

# Claude Code, Codex, Gemini CLI, OpenRouter 클라이언트 한 줄 연결
eval "$(ogem env --target claude-code)"   # codex | gemini-cli | openrouter | cursor | all 지원

# 또는 데몬 없이 일회성 인프로세스 프록시로 즉시 실행 (127.0.0.1:0, 256비트 세션 토큰 격리)
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem run -- claude
```

### 3. 첫 요청 전송 & 워크벤치 / 관리자 컨트롤 플레인 열기

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-5.4-mini", "messages": [{"role": "user", "content": "3단계 서킷 브레이커를 한 문장으로 설명해 주세요."}]}'
```

`ui_dir` / `OGEM_UI_DIR` 설정 시 **`http://localhost:8080/#/admin`**에서 React 19 워크벤치 및 RBAC 관리자 컨트롤 플레인(키, 조직/팀/사용자, 지출·감사 해시 체인 검증기, 운영, **Enterprise**: SCIM·SAML·시크릿 매니저·가드레일·MCP·A2A 킬스위치)을 열 수 있으며, 단독 바이너리에서는 **`http://localhost:8080/admin`** 내장 콘솔을 바로 사용할 수 있습니다.

> **로컬 개발 참고:** Ogem은 기본값이 **실패 시 차단(Fail-Closed)**입니다(`ALLOW_UNAUTHENTICATED=false`). 인증 없이 로컬 테스트할 때만 명시적으로 `ALLOW_UNAUTHENTICATED=true`를 설정하세요.

### 4. 원클릭 클라우드·Kubernetes·Docker 배포

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **GCP Cloud Run & API 게이트웨이**: 비루트 `USER 10001` 컨테이너, `API-KEY` 인증, SQLite/PostgreSQL 컨트롤 플레인 및 사용량 콜백 지원 ([Configuration & Deployment](../configuration.md#5-deployment-options)).
- **Render** ([`render.yaml`](../../render.yaml)) & **Railway** ([`railway.toml`](../../railway.toml)): `AUTO_DISCOVER=true` 및 `/healthz` 기본 탑재 원클릭 배포.
- **Fly.io** ([`fly.toml`](../../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`.
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`.
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml)): `cp .env.template .env && docker compose up -d` (Ogem + Valkey 8 AOF + Prometheus).

---

## 상세 문서 (Documentation)

아래 상세 레퍼런스 가이드는 **영문(English)**으로 제공됩니다.

| 가이드 (영문) | 다루는 내용 |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | 무설정 시작(`scripts/install.sh`, `--detect-local`, `ogem init`/`doctor`/`providers`), 일회성 `ogem run`, 임베디드 Go `gateway`, OpenRouter(`/api/v1/*`)·LiteLLM·CLIProxyAPI 원클릭 전환(`ogem migrate`, `ogem env`), 클라우드/K8s 배포, 관리자 콘솔 |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI(HTTP·WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS, `/v1/moderations`, `GET /v1/providers`), `/api/v1/*`, Anthropic `/v1/messages`, Gemini `/v1beta/*`, **엔터프라이즈 MCP(OAuth 2.1, SSE, `stdio`, 툴셋, BM25)**, **A2A 프록시 & 레지스트리**, **클라우드 패스스루(`/bedrock/*`, `/vertex_ai/*`, Live WS)**, **Vector Stores/RAG·Videos·OCR·Search·Prompts·Evals**, **SCIM v2 & SAML 2.0**, `/v1/keys/{id}`, RBAC `/admin/api/*` |
| [Providers & KeyPool](../providers.md) | 네이티브·엔터프라이즈 17종(통합 Vertex AI Gemini+Claude, Bedrock `ApplyGuardrail`, HF 모더레이션 포함), 120종 프리셋, `KeyPool`, 계정별 `provider_credentials`(HTTP/SOCKS5 프록시·헤더·접두사·우선순위·가중치), 옵트인 `oauth-*` 풀 |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first`·`usage_based`, `ogem/auto`, 변형·인라인 추론 `model(high\|16384\|none)` + 추론 정제기, 오류 유형별 `fallbacks`, 모델 단위 쿨다운, `prompt_cache_key`·압축 복원 세션 어피니티, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap`, `residency_groups`, 헤징, 3단계 브레이커 |
| [Security & Operations](../security-and-operations.md) | SQLite(WAL)·PostgreSQL `database`, 5-역할 RBAC + **OIDC + SAML 2.0 SP + SCIM v2** + `SessionManager` + `jwt`, **5종 클라우드 시크릿 매니저** + 가상 키 미러링, AES-256-GCM/KMS 암호화, `utils/safenet` SSRF 방어, **5종 턴키 가드레일** + 6가지 모드(`during_call`/섀도우/`pre_mcp_call`) + `PolicyRouter`, SHA-256 `audit_log` + SIEM, `diagnostics`, `remote_pricing`, `watch_config`, Valkey 캐시, **FinOps FOCUS 1.0 / GCS / 웹훅 팬아웃 / Braintrust / Helicone / PostHog / Arize Phoenix** + Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `oauth_pool` |
| [Configuration & Deployment](../configuration.md) | 무설정 자동 탐지, CLI 서브커맨드(`ogem serve --watch`, `ogem login`), 전체 YAML 레퍼런스, 환경 변수, SQLite/PostgreSQL/Valkey 영속화, Cloud Run/Render/Railway/Fly.io/Helm/Docker 배포 |
| [SDKs & Development](../sdks-and-development.md) | 공식 Go·Python·JS/TS SDK, 테스트(`go test -race ./...`), 린트·보안 스캔, 멀티 아키텍처 Docker 빌드 |

---

## 라이선스 및 기여

- **라이선스**: [Apache 2.0 License](../../LICENSE) 하에 배포됩니다.
- **기여 안내**: Pull Request를 제출하기 전에 [기여자 라이선스 동의서(CLA)](../../CLA.md)와 [행동 강령(Code of Conduct)](../../CODE_OF_CONDUCT.md)을 확인해 주세요.
