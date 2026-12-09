[English](../../README.md) | **한국어** | [日本語](./README.ja.md) | [简体中文](./README.zh-CN.md) | [Español](./README.es.md)

# Ogem

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](../../LICENSE)

Ogem은 **Go 1.26+**으로 작성된 초경량 단일 정적 바이너리 AI 게이트웨이입니다(~25 MB RAM, <20 ms 콜드 스타트). **3방향 통합 인바운드 프로토콜**(OpenAI + Anthropic Messages + Google Gemini v1beta), 내장 **MCP 게이트웨이**, **138개 기본 제공 프로바이더**(네이티브·엔터프라이즈 18 + 선언형 프리셋 120 + 임의 커스텀 OpenAI 호환), 다중 계정 **`KeyPool`** 로테이션, OpenRouter 수준의 요청별 스마트 라우팅을 Python·Postgres·Prisma 오버헤드 없이 하나로 통합했습니다.

보안, 라우팅, 가드레일, MCP, 시맨틱 캐시, 관측성, 멀티 테넌시까지 **모든 엔터프라이즈 기능이 100% Apache 2.0 오픈소스이며 페이월 없이 영구 무료**입니다.

---

## Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| 항목 | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **배포 및 리소스** | 단일 정적 바이너리 (~25 MB RAM, <20 ms 콜드 스타트) + Docker Compose | Python 런타임 + Postgres + Prisma | 호스팅 SaaS (셀프 호스팅 불가) | 경량 Go 바이너리 |
| **3방향 인바운드 프로토콜** | **OpenAI** (`/v1/chat/completions`, `/v1/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + 일부 Anthropic/Gemini 어댑터 | OpenAI + Anthropic 베타 | OpenAI + Claude + Gemini CLI 중심 |
| **프로바이더 및 `KeyPool`** | **138개 기본 제공**(네이티브·엔터프라이즈 18 + 프리셋 120 + 커스텀, LiteLLM 약 110개 상회) + **`KeyPool`** 429 쿨다운 페일오버 + `GET /v1/providers` | 약 110개 Python SDK 래퍼 / 수동 라우터 구성 | 호스팅 애그리게이터 카탈로그 | 일반 CLI / OAuth 계정 로테이션 |
| **스마트 라우팅 및 헤징** | **`ogem/auto`** 복잡도 라우터, `models`, `provider` (ZDR·가격 상한·정렬), `transforms: ["middle-out"]`, 멀티 리전 헤징 | 기본 모델 폴백 및 태그 | 네이티브 (`openrouter/auto`, `provider`), 사용자 헤징 미지원 | 계정 페일오버만 지원 |
| **MCP 및 안정성 제어** | 내장 **MCP 게이트웨이** (`/v1/mcp`, 키별 도구 허용 목록) + **3단계 서킷 브레이커** + 가드레일 + 스트리밍 SSE PII 마스킹 | 가드레일·PII·MCP 다수 Enterprise 유료 | 기본 모더레이션 | 미지원 |
| **캐시, 관측성, 핫 리로드** | 벡터 시맨틱 캐시 + Valkey HA + OTel `gen_ai.*`, Prometheus `/metrics`, `/v1/generation` + 무중단 `SIGHUP` 핫 리로드 | 외부 Redis + 재시작/DB 동기화 | 프로바이더 프롬프트 캐시 + 호스팅 대시보드 | 기본 로그 |
| **보안 및 라이선스** | **100% Apache 2.0, 페이월 없음** (실패 시 차단 `auth.Gate`, 가상 키, JWT/OAuth2, 소켓 수준 SSRF 방어) | SSO·RBAC·감사 로그 Enterprise 유료 | 매니지드 SaaS 수수료 | 오픈소스 |

---

## 핵심 기능 한눈에 보기

- **3방향 통합 인바운드 프로토콜**: SDK 코드를 수정하지 않고 OpenAI(`/v1/chat/completions`, 상태 유지 `/v1/responses`, `/v1/realtime` WS), Anthropic(`/v1/messages`), Google Gemini(`/v1beta/models/*`) 요청을 모든 백엔드로 라우팅합니다.
- **내장 MCP 게이트웨이**: JSON-RPC 2.0 Streamable HTTP(`/v1/mcp`) 및 REST 카탈로그(`/v1/mcp/tools`)로 업스트림 MCP 서버를 통합하고, 키별 도구 허용 목록과 소켓 수준 SSRF 방어를 적용합니다.
- **138개 기본 프로바이더 & 다중 계정 `KeyPool`**: 네이티브·엔터프라이즈 18종(ElevenLabs, Deepgram, Black Forest Labs FLUX, IBM watsonx.ai 포함)과 선언형 프리셋 120종, 임의 커스텀 OpenAI 호환 엔드포인트를 지원하며(`/v1/models`와 함께 `GET /v1/providers`로 런타임 조회), 다중 키 라운드로빈 로테이션 및 HTTP 429/401/403 자동 쿨다운 페일오버를 수행합니다.
- **OpenRouter 수준 라우팅 & 고가용성**: `ogem/auto` 복잡도 자동 라우터, `zdr`/`max_price`/`sort` 제약, `transforms: ["middle-out"]` 컨텍스트 압축, 멀티 리전 스페큘레이티브 헤징, 엔드포인트별 3단계 서킷 브레이커를 기본 제공합니다.
- **시맨틱 캐시, 관측성 & 무중단 리로드**: 벡터 임베딩 시맨틱 캐시(인메모리 또는 Valkey HA), OpenTelemetry `gen_ai.*`, Prometheus `/metrics`, `/v1/generation` 비용 조회, `SIGHUP` / `POST /admin/api/reload` 원자적 핫 리로드를 지원합니다.
- **제로 트러스트 보안(페이월 없음)**: 실패 시 차단(Fail-Closed) `auth.Gate`, 가상 키 영속화, JWT/OAuth2, 프롬프트 인젝션 가드레일, 스트리밍 SSE PII 마스킹, 소켓 수준 SSRF 방어를 모두 무료로 제공합니다.

---

## 30초 빠른 시작 (Quick Start)

### 1. Docker Compose 스택 (Ogem + Valkey + Prometheus)

[`docker-compose.yml`](../../docker-compose.yml)과 [`.env.template`](../../.env.template)을 사용해 프로덕션 구성을 바로 띄웁니다.

```bash
cp .env.template .env
# .env 파일에 OPEN_GEMINI_API_KEY 및 프로바이더 키(예: OPENAI_API_KEY)를 설정하세요.
docker compose up -d

# 헬스 체크 확인
curl -fsS http://localhost:8080/healthz
```

### 2. 단일 정적 바이너리 빌드 (Go 1.26+)

```bash
go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
OPEN_GEMINI_API_KEY="ogem-master-secret" \
OPENAI_API_KEY="sk-..." \
./ogem
```

### 3. 첫 API 호출 (`curl`)

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "messages": [
      {"role": "user", "content": "Ogem의 멀티 리전 헤징을 한 문장으로 설명해 주세요."}
    ]
  }'
```

### 4. Claude Code & Gemini CLI 즉시 연동

```bash
# Claude Code / Anthropic SDK (/v1/messages → claude-sonnet-5-5 등 모든 백엔드)
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

# Gemini CLI / Google GenAI SDK (/v1beta/models/* → gemini-3.8-flash 등 모든 백엔드)
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"
```

동일한 게이트웨이에서 `"model": "ogem/auto"`를 지정해 요청 복잡도에 따라 자동으로 최적 모델을 선택할 수도 있습니다.

> **로컬 개발 참고:** Ogem은 보안상 기본값이 **실패 시 차단(Fail-Closed)**입니다. 인증 없이 로컬 테스트를 실행하려면 반드시 `ALLOW_UNAUTHENTICATED=true`를 명시적으로 설정하세요(프로덕션 환경에서는 절대 사용하지 마세요).

---

## 상세 문서 (Documentation)

아래 상세 레퍼런스 가이드는 **영문(English)**으로 제공됩니다.

| 가이드 (영문) | 다루는 내용 |
|---|---|
| [Protocols & APIs](../protocols-and-apis.md) | OpenAI 전체 API(`/v1/chat/completions`, `/v1/responses`, `/v1/realtime`, `/v1/models`, `GET /v1/providers`), Anthropic `/v1/messages`(Claude Code), Gemini `/v1beta/models/*`(Gemini CLI), MCP `/v1/mcp`, `/v1/generation` 어트리뷰션 |
| [Supported Providers](../providers.md) | 네이티브·엔터프라이즈 프로바이더 18종, 5개 카테고리 선언형 프리셋 120종, `GET /v1/providers` 조회, 다중 계정 `KeyPool` 로테이션, 커스텀 엔드포인트 등록 |
| [Routing & Reliability](../routing-and-reliability.md) | `ogem/auto` 복잡도 라우터, `provider` 제약(ZDR·가격·정렬), `middle-out` 압축, 멀티 리전 헤징, 3단계 서킷 브레이커, `@batch` 처리 |
| [Security & Operations](../security-and-operations.md) | `auth.Gate`·가상 키·JWT/OAuth2, 가드레일·스트리밍 SSE PII 마스킹, SSRF 방어, 시맨틱 캐시·Valkey HA, OTel·Prometheus·`SIGHUP` 핫 리로드 |
| [Configuration Reference](../configuration.md) | 전체 YAML 스키마, 환경 변수 우선순위, 리로드 및 프로덕션 운영 설정 가이드 |
| [SDKs & Development](../sdks-and-development.md) | 공식 Go·Python·JS/TS SDK, 테스트(`go test -race ./...`), 린트·보안 스캔, 멀티 아키텍처 Docker 빌드 |

**주요 설정 및 배포 파일:**
- [`config.yaml`](../../config.yaml) — 프로바이더, 라우팅, 헤징, 서킷 브레이커, 가드레일, MCP 기본 설정
- [`.env.template`](../../.env.template) — 인증, 보안, 관측성 및 138개 기본 프로바이더 환경 변수 템플릿
- [`docker-compose.yml`](../../docker-compose.yml) — Ogem + Valkey + Prometheus 프로덕션 스택 정의

---

## 라이선스 및 기여

- **라이선스**: [Apache 2.0 License](../../LICENSE) 하에 배포됩니다.
- **기여 안내**: Pull Request를 제출하기 전에 [기여자 라이선스 동의서(CLA)](../../CLA.md)와 [행동 강령(Code of Conduct)](../../CODE_OF_CONDUCT.md)을 확인해 주세요.
