[English](../../README.md) | **한국어** | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem은 **Go 1.26+**으로 작성된 초경량 단일 정적 바이너리 엔터프라이즈 AI 게이트웨이입니다(~25 MB RAM, <20 ms 콜드 스타트, Python/Prisma 오버헤드 제로). **3방향 통합 인바운드 프로토콜**(OpenAI + OpenRouter `/api/v1/*` + WebSocket `/v1/responses`·`/backend-api/codex/responses`, Anthropic Messages + Vertex AI 배치, Google Gemini `v1beta`), **MCP 게이트웨이**, **137개 기본 프로바이더**(네이티브·엔터프라이즈 17 + 선언형 프리셋 120 + 커스텀 + 계정별 HTTP/SOCKS5 프록시 격리 `provider_credentials` + 옵트인 OAuth 풀), **내장 SQLite(WAL)·PostgreSQL(`pgx/v5`)** 컨트롤 플레인 영속화, **5-역할 RBAC**·OIDC SSO·SHA-256 해시 체인 감사 로그·AES-256-GCM/KMS 봉투 암호화, 그리고 Brotli 사전 압축(`<100 KiB`) **React 19 워크벤치 & RBAC 관리자 컨트롤 플레인(`/#/admin`)**을 하나의 바이너리에 담았습니다 (**100% Apache 2.0, 페이월 없음**).

![Ogem 웹 워크벤치: 하나의 프롬프트로 세 모델의 응답·지연 시간·토큰·비용을 나란히 비교](../images/workbench-chat.jpg)

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 항목 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **런타임 및 영속성** | 단일 정적 바이너리 (~25 MB RAM, <20 ms 시작), 순수 Go **SQLite(WAL)** + **PostgreSQL(`pgx/v5`)**, `ogem run`, `ogem serve --watch`, 임베디드 Go `gateway` | Python + Postgres + Prisma | 호스팅 SaaS 전용 | 경량 Go 바이너리 + `sdk/cliproxy` |
| **3방향 인바운드 프로토콜** | **OpenAI** (`/v1/*`, `/api/v1/*`, HTTP·WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 일부 어댑터 | OpenAI + Anthropic 베타 | OpenAI + Claude/Gemini CLI |
| **프로바이더 및 자격 증명 풀** | **137개 기본**(네이티브 17 + 프리셋 120 + 커스텀), `<PROVIDER>_API_KEYS` `KeyPool`, 계정별 `provider_credentials`(HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`), 옵트인 `oauth_pool`(`ogem login`) | 약 110개 Python SDK 래퍼 / 수동 라우터 | 호스팅 카탈로그 | 소비자 CLI / OAuth 풀 |
| **스마트 라우팅 & 프록시 신뢰성** | `ogem/auto`, `fill_first`·`usage_based`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, 인라인 `model(high\|16384\|none)` + 추론 정제기, `context_window`/`content_policy` 폴백, 모델 단위 쿨다운, `prompt_cache_key`·압축 복원 세션 어피니티, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap` 페일오버, `residency_groups`, 헤징, 3단계 브레이커 | 기본 폴백 및 태그 | 네이티브 (`openrouter/auto`, 변형 접미사, `provider`) | 계정 페일오버 + 별칭 + 페이로드 규칙 |
| **RBAC, 관리자 UI, MCP & 가드레일** | **React 19 워크벤치 & RBAC `/#/admin`**(`<100 KiB` br/gzip) + 내장 `/admin`, 5-역할 RBAC + OIDC SSO + `SessionManager` 즉시 폐기 + JWT, MCP `2025-11-25`, 통합 가드레일 + `ContentFilter` + Bedrock `ApplyGuardrail`·HF 모더레이션, SSE PII 마스킹 | SSO·RBAC·가드레일·MCP·UI 유료 | 호스팅 UI + 기본 모더레이션 | 미지원 |
| **캐시, 감사 & 텔레메트리** | Valkey/Redis 시맨틱 + SSE 스트림 리플레이 + 임베딩 캐시, 배치 `SpendLogs`, SHA-256 해시 체인 `AuditLogs`(`GET /admin/api/audit/verify`) + ES/OCSF/웹훅/syslog, 에러 전용 마스킹 `diagnostics` 스풀, 예약 `remote_pricing` 동기화, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `usage_callback`, 능동 알림 | 외부 Redis; 감사 로그 유료 | 호스팅 UI + `/v1/generation`, `/v1/credits` | 기본 로그 |
| **보안 및 라이선스** | **100% Apache 2.0, 페이월 없음** (Fail-Closed `auth.Gate`, AES-256-GCM & Vault/로컬 KMS 봉투 암호화, 통합 `utils/safenet` SSRF 방어(WS 포함)) | SSO·RBAC·KMS·감사 로그 유료 | 매니지드 SaaS 수수료 | 오픈소스 |

---

## 핵심 기능 한눈에 보기

- **무설정 시작, 자동 리로드 & 인프로세스 Go 임베딩**: 환경 변수만으로 즉시 실행하고(`--detect-local`로 Ollama/LM Studio/vLLM/SGLang 자동 탐지), `ogem serve --watch`(`fsnotify`)로 파일 수정 및 Kubernetes ConfigMap 교체를 자동 리로드하며, `ogem migrate`로 LiteLLM/CLIProxyAPI 설정을 변환하고 `ogem env`, `ogem run -- claude`, 또는 `github.com/yanolja/ogem/gateway` 임베딩으로 즉시 연동합니다.
- **엔터프라이즈 SQL 영속성, RBAC & React 19 컨트롤 플레인(`/#/admin`)**: 순수 Go **SQLite(WAL)**(`CGO_ENABLED=0`) 또는 **PostgreSQL(`pgx/v5`)**로 `Organizations → Teams → Users → Virtual Keys`(유예 기간 회전·차단/해제·예산 초기화), 배치 `SpendLogs`, 위변조 검증 가능한 SHA-256 해시 체인 `AuditLogs`(`GET /admin/api/audit/verify`)를 영속화합니다. 5-역할 RBAC(`platform_admin`, `org_admin`, `team_admin`, `viewer`, `service_account`), OIDC `group_role_mapping`/`admin_emails`, `SessionManager` 즉시 로그아웃 및 강제 세션 해지, 외부 `JWT`, 사전 압축(`<100 KiB`) React 19 `/#/admin` UI를 제공합니다.
- **3방향 프로토콜 & 코딩 CLI 신뢰성**: OpenAI(`/v1/*`, `/api/v1/*`, `/v1/realtime` WS, **WebSocket `/v1/responses` 및 `/backend-api/codex/responses`** 직접 릴레이 + HTTP/SSE 브리지), Anthropic `/v1/messages`(Vertex AI 배치 포함), Gemini `/v1beta/*`, Streamable-HTTP MCP(`/v1/mcp`)를 통합 지원합니다. HTTP-200 `StreamBootstrapBuffering` 과부하 페일오버, SSE·비스트림 `keepalive`, 선언형 JSON-path `payload_rules`(`default`/`override`/`replace`/`filter`), 에러 전용 마스킹 `diagnostics` 스풀, SSRF 안전 예약 `remote_pricing` LiteLLM JSON 동기화를 제공합니다.
- **137개 프로바이더, 고급 자격 증명 풀 & 스마트 라우팅**: 네이티브·엔터프라이즈 17종(통합 Vertex AI Gemini+Claude, Bedrock `ApplyGuardrail`, HuggingFace 모더레이션, ElevenLabs, Deepgram, BFL FLUX, IBM watsonx.ai) + 120개 프리셋 + 계정별 `provider_credentials`(HTTP/HTTPS/SOCKS5 `proxy_url`, 커스텀 `headers`, `prefix`, `excluded_models`, `priority`, `weight`) + 옵트인 `oauth_pool`(기본 비활성, AES-256-GCM 저장소, 크래시 안전 리프레시 저널, 최소 힙 사전 갱신, `ogem login`). `ogem/auto`, `fill_first`·`usage_based`, `context_window`/`content_policy` 폴백, 모델 단위 쿨다운, `prompt_cache_key`·압축 복원 세션 어피니티, 인라인 `model(high|16384|none)` 추론 접미사 및 프로바이더 간 추론 정제기, `residency_groups`, 헤징, 3단계 브레이커를 지원합니다.
- **제로 트러스트 보안, 캐싱 & 관측성**: AES-256-GCM 및 KMS 봉투 암호화(`LocalEnvelopeKMS`, HashiCorp Vault Transit, HTTP KMS), 통합 `utils/safenet` SSRF 방어(WS 포함), 통합 가드레일 + `ContentFilter` + SSE PII 마스킹, Valkey/Redis 시맨틱·SSE 스트림 리플레이·임베딩 캐시, Elasticsearch/OCSF/웹훅/syslog/SQL 감사 싱크, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL 익스포터, 비동기 `usage_callback`, 능동 Slack/JSON 알림을 모두 무료로 제공합니다.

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

`ui_dir` / `OGEM_UI_DIR` 설정 시 **`http://localhost:8080/#/admin`**에서 React 19 워크벤치 및 RBAC 관리자 컨트롤 플레인(키, 조직/팀/사용자, 지출·감사 해시 체인 검증기, 운영)을 열 수 있으며, 단독 바이너리에서는 **`http://localhost:8080/admin`** 내장 콘솔을 바로 사용할 수 있습니다.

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
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI(HTTP·WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS, `/v1/moderations`, `GET /v1/providers`), `/api/v1/*`, Anthropic `/v1/messages`, Gemini `/v1beta/*`, MCP, 가상 키 수명 주기(`/v1/keys/{id}`), 전체 RBAC `/admin/api/*` 컨트롤 플레인 |
| [Providers & KeyPool](../providers.md) | 네이티브·엔터프라이즈 17종(통합 Vertex AI Gemini+Claude, Bedrock `ApplyGuardrail`, HF 모더레이션 포함), 120종 프리셋, `KeyPool`, 계정별 `provider_credentials`(HTTP/SOCKS5 프록시·헤더·접두사·우선순위·가중치), 옵트인 `oauth-*` 풀 |
| [Routing & Reliability](../routing-and-reliability.md) | `fill_first`·`usage_based`, `ogem/auto`, 변형·인라인 추론 `model(high\|16384\|none)` + 추론 정제기, 오류 유형별 `fallbacks`, 모델 단위 쿨다운, `prompt_cache_key`·압축 복원 세션 어피니티, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap`, `residency_groups`, 헤징, 3단계 브레이커 |
| [Security & Operations](../security-and-operations.md) | SQLite(WAL)·PostgreSQL `database` + 배치 `SpendLogs`, 5-역할 RBAC + OIDC SSO + `SessionManager` + `jwt`, AES-256-GCM·Vault/로컬 KMS 암호화, `utils/safenet` SSRF 방어, 통합 가드레일·`ContentFilter`, SHA-256 감사 체인·SIEM 싱크, `diagnostics` 스풀, `remote_pricing`, `watch_config`, Valkey 시맨틱/스트림/임베딩 캐시, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `oauth_pool` |
| [Configuration & Deployment](../configuration.md) | 무설정 자동 탐지, CLI 서브커맨드(`ogem serve --watch`, `ogem login`), 전체 YAML 레퍼런스, 환경 변수, SQLite/PostgreSQL/Valkey 영속화, Cloud Run/Render/Railway/Fly.io/Helm/Docker 배포 |
| [SDKs & Development](../sdks-and-development.md) | 공식 Go·Python·JS/TS SDK, 테스트(`go test -race ./...`), 린트·보안 스캔, 멀티 아키텍처 Docker 빌드 |

---

## 라이선스 및 기여

- **라이선스**: [Apache 2.0 License](../../LICENSE) 하에 배포됩니다.
- **기여 안내**: Pull Request를 제출하기 전에 [기여자 라이선스 동의서(CLA)](../../CLA.md)와 [행동 강령(Code of Conduct)](../../CODE_OF_CONDUCT.md)을 확인해 주세요.
