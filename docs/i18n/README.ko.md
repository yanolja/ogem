[English](../../README.md) | **한국어** | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem은 **Go 1.26+**으로 작성된 초경량 단일 정적 바이너리 AI 게이트웨이입니다(~25 MB RAM, <20 ms 콜드 스타트). **3방향 통합 인바운드 프로토콜**(OpenAI + OpenRouter `/api/v1/*` 별칭, Anthropic Messages, Google Gemini v1beta), 내장 **MCP 게이트웨이**, **137개 기본 프로바이더**(네이티브·엔터프라이즈 17 + 선언형 프리셋 120 + 커스텀), 전 프로바이더 다중 계정 **`<PROVIDER>_API_KEYS` `KeyPool`**, OpenRouter 수준 스마트 라우팅(`:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/<name>`, `model_aliases`), 4탭 내장 **`/admin`** 콘솔을 하나의 바이너리로 통합했습니다—**100% Apache 2.0, 페이월 없음**.

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 항목 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **배포 및 리소스** | 단일 정적 바이너리 (~25 MB RAM, <20 ms 시작) + 무설정 시작 + `ogem run` + 임베디드 Go `gateway` | Python + Postgres + Prisma | 호스팅 SaaS 전용 | 경량 Go 바이너리 + `sdk/cliproxy` |
| **3방향 인바운드 프로토콜** | **OpenAI** (`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 일부 어댑터 | OpenAI + Anthropic 베타 | OpenAI + Claude/Gemini CLI |
| **프로바이더 및 `KeyPool`** | **137개 기본 제공**(네이티브 17 + 프리셋 120 + 커스텀) + 전 프로바이더 `<PROVIDER>_API_KEYS` 429 페일오버 + `GET /v1/providers` | 약 110개 Python SDK 래퍼 / 수동 라우터 | 호스팅 카탈로그 | 소비자 CLI / OAuth 풀 |
| **스마트 라우팅 및 헤징** | `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/*`, `model_aliases`, `provider`, `middle-out`, 헤징, 3단계 서킷 브레이커 | 기본 폴백 및 태그 | 네이티브 (`openrouter/auto`, 변형 접미사, `provider`) | 계정 페일오버 + 별칭 |
| **MCP, 가드레일 & 관리자 UI** | 내장 **MCP** (`/v1/mcp`), 가드레일, SSE PII 마스킹, 무의존 4탭 `/admin` 콘솔 | 가드레일·MCP·UI 다수 Enterprise 유료 | 호스팅 UI + 기본 모더레이션 | 미지원 |
| **캐시, 관측성, 핫 리로드** | 정책 버전 시맨틱 캐시 + Valkey HA + OTel `gen_ai.*`, Prometheus `/metrics`, `/v1/generation`, `/v1/credits` + `SIGHUP` 리로드 | 외부 Redis; 감사 로그 유료 | 호스팅 UI + `/v1/generation`, `/v1/credits` | 기본 로그 |
| **보안 및 라이선스** | **100% Apache 2.0, 페이월 없음** (Fail-Closed `auth.Gate`, 가상 키, JWT/OAuth2, 소켓 수준 SSRF 방어) | SSO·RBAC·감사 로그 유료 | 매니지드 SaaS 수수료 | 오픈소스 |

---

## 핵심 기능 한눈에 보기

- **무설정 시작 & 원클릭 전환**: `config.yaml` 없이 환경 변수만으로 즉시 실행하고(`--detect-local`로 Ollama/LM Studio/vLLM/SGLang 자동 탐지), `ogem migrate`로 LiteLLM/CLIProxyAPI 설정을 변환하며, `ogem env` 한 줄로 코딩 에이전트를 연결하고, 내장 4탭 `/admin` 콘솔에서 키·프로바이더·플레이그라운드를 관리합니다.
- **인프로세스 Go 프록시 & 일회성 CLI (`ogem run`)**: `github.com/yanolja/ogem/gateway` 패키지로 Go 앱에 직접 임베딩하거나(소켓 없는 `ChatCompletion`/`ChatCompletionStream`, 인메모리 `Handler()`/`RoundTripper()`/`HTTPClient()`, 임베디드 `Start(ctx)`/`Run(ctx)`), `ogem run -- claude`로 백그라운드 데몬 없이 코딩 에이전트를 즉시 실행합니다.
- **3방향 통합 인바운드 프로토콜**: SDK 코드 수정 없이 OpenAI(`/v1/*`, OpenRouter 드롭인 `/api/v1/*`, `/v1/responses`, `/v1/realtime` WS), Anthropic(`/v1/messages`), Google Gemini(`/v1beta/models/*`) 요청을 모든 백엔드로 라우팅합니다.
- **137개 기본 프로바이더 & 범용 `KeyPool`**: 네이티브·엔터프라이즈 17종(ElevenLabs, Deepgram, BFL FLUX, IBM watsonx.ai 포함)과 선언형 프리셋 120종, 커스텀 엔드포인트(`GET /v1/providers` 조회)를 지원하며 429/401/403 쿨다운 페일오버와 ZDR 검증을 제공합니다.
- **OpenRouter 수준 라우팅 & 제로 트러스트 운영**: `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`, `@preset/<name>`, 와일드카드 `model_aliases`, `provider` 제약, `middle-out` 압축, 멀티 리전 헤징, 3단계 서킷 브레이커, Fail-Closed `auth.Gate`, 가드레일, SSE PII 마스킹, SSRF 방어, 시맨틱 캐시, `SIGHUP` 무중단 리로드를 모두 무료로 제공합니다.

---

## 빠른 시작 — 원클릭 시작 및 전환

### 1. 한 줄 설치 & 무설정 즉시 실행 (`config.yaml` 불필요)

```bash
# SHA-256 검증된 단일 정적 바이너리 설치 (Linux/macOS amd64/arm64)
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# 환경 변수만으로 즉시 실행 (로컬 Ollama/LM Studio/vLLM/SGLang 탐지 시 --detect-local 추가)
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem
# 내장 CLI 도구: ogem init | ogem doctor | ogem providers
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

### 3. 첫 요청 전송 & `/admin` 콘솔 열기

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-6.2-sol", "messages": [{"role": "user", "content": "Ogem의 멀티 리전 헤징을 한 문장으로 설명해 주세요."}]}'
```

브라우저에서 **`http://localhost:8080/admin`**을 열면 4탭 관리자 콘솔(Overview·계정 풀 상태, 가상 키·Quick Connect, 137 프로바이더 탐색기, API 플레이그라운드)을 바로 사용할 수 있습니다.

> **로컬 개발 참고:** Ogem은 기본값이 **실패 시 차단(Fail-Closed)**입니다(`ALLOW_UNAUTHENTICATED=false`). 인증 없이 로컬 테스트할 때만 명시적으로 `ALLOW_UNAUTHENTICATED=true`를 설정하세요.

### 4. 원클릭 클라우드·Kubernetes·Docker 배포

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **Render** ([`render.yaml`](../../render.yaml)) & **Railway** ([`railway.toml`](../../railway.toml)): `AUTO_DISCOVER=true` 및 `/healthz` 기본 탑재 원클릭 배포.
- **Fly.io** ([`fly.toml`](../../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`.
- **Kubernetes Helm** ([`deploy/helm/ogem/`](../../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`.
- **Docker Compose** ([`docker-compose.yml`](../../docker-compose.yml)): `cp .env.template .env && docker compose up -d` (Ogem + Valkey 8 AOF + Prometheus).

---

## 상세 문서 (Documentation)

아래 상세 레퍼런스 가이드는 **영문(English)**으로 제공됩니다.

| 가이드 (영문) | 다루는 내용 |
|---|---|
| **[1-Click Switch & Migration](../migration.md)** | 무설정 시작(`scripts/install.sh`, `--detect-local`, `ogem init`/`doctor`/`providers`), 일회성 `ogem run`, 임베디드 Go `gateway`, OpenRouter(`/api/v1/*`)·LiteLLM·CLIProxyAPI 원클릭 전환(`ogem migrate`, `ogem env`), 클라우드/K8s 배포, 4탭 `/admin` 콘솔 |
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI 전체 API(`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime`, `/v1/credits`, `GET /v1/providers`), Anthropic `/v1/messages`, Gemini `/v1beta/*`, MCP `/v1/mcp`, `/v1/generation` |
| [Supported Providers](../providers.md) | 네이티브·엔터프라이즈 프로바이더 17종, 5개 카테고리 선언형 프리셋 120종, `GET /v1/providers` 조회, 범용 다중 계정 `KeyPool` 로테이션, 커스텀 엔드포인트 |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online` 변형, `@preset/<name>`, `model_aliases`, `provider` 제약, `middle-out` 압축, 헤징, 3단계 서킷 브레이커, `@batch` |
| [Security & Operations](../security-and-operations.md) | `auth.Gate`·가상 키·JWT/OAuth2, 가드레일·스트리밍 SSE PII 마스킹, SSRF 방어, 시맨틱 캐시·Valkey HA, OTel·Prometheus·`SIGHUP` 핫 리로드 |
| [Configuration Reference](../configuration.md) | 무설정 자동 탐지, CLI 서브커맨드, 전체 YAML 스키마, `<PROVIDER>_API_KEYS`, Render/Railway/Fly.io/Helm/Docker 배포 가이드 |
| [SDKs & Development](../sdks-and-development.md) | 공식 Go·Python·JS/TS SDK, 테스트(`go test -race ./...`), 린트·보안 스캔, 멀티 아키텍처 Docker 빌드 |

---

## 라이선스 및 기여

- **라이선스**: [Apache 2.0 License](../../LICENSE) 하에 배포됩니다.
- **기여 안내**: Pull Request를 제출하기 전에 [기여자 라이선스 동의서(CLA)](../../CLA.md)와 [행동 강령(Code of Conduct)](../../CODE_OF_CONDUCT.md)을 확인해 주세요.
