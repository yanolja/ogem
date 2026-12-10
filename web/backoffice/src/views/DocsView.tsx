import { useState } from 'react';
import { Check, Copy } from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { ChatParameters, Locale, NormalizedModel } from '../types';
import { type CodeSnippetLang, generateCodeSnippet } from '../lib/format';
import { DEFAULT_NEXTHUB_API_URL, DEFAULT_OGEM_BASE_URL, SERVICE_NAME } from '../lib/nexthub';
import { HighlightedCode } from '../components/CodeBlock';

interface DocsViewProps {
  activeBaseUrl: string;
  models: NormalizedModel[];
  params: ChatParameters;
  locale: Locale;
  t: TranslationStrings;
}

const DOC_TABS: Array<{ id: CodeSnippetLang; label: string }> = [
  { id: 'python', label: 'OpenAI Python' },
  { id: 'typescript', label: 'OpenAI TypeScript' },
  { id: 'anthropic', label: 'Anthropic SDK' },
  { id: 'curl', label: 'cURL' },
  { id: 'claudecode', label: 'Claude Code' },
];

export function DocsView({ activeBaseUrl, models, params, locale, t }: DocsViewProps) {
  const [endpointMode, setEndpointMode] = useState<'gateway' | 'direct'>(
    DEFAULT_NEXTHUB_API_URL ? 'gateway' : 'direct',
  );
  const [activeTab, setActiveTab] = useState<CodeSnippetLang>('python');
  const [copied, setCopied] = useState(false);

  const gatewayUrl = DEFAULT_NEXTHUB_API_URL
    ? `${DEFAULT_NEXTHUB_API_URL}/services/${SERVICE_NAME}`
    : DEFAULT_OGEM_BASE_URL;
  const directUrl = activeBaseUrl || DEFAULT_OGEM_BASE_URL;
  const selectedUrl = endpointMode === 'gateway' ? gatewayUrl : directUrl;
  const sampleModel = models[0]?.id || 'anthropic/claude-sonnet-4';

  const snippet = generateCodeSnippet(activeTab, {
    baseUrl: selectedUrl,
    modelId: sampleModel,
    messages: [
      {
        role: 'user',
        content:
          locale === 'ko'
            ? 'Ogem 멀티 프로바이더 라우팅의 핵심 장점을 3줄로 요약해 주세요.'
            : 'Summarize the core benefits of multi-provider routing in 3 bullets.',
      },
    ],
    params: { ...params, variant: '', regionTag: '', sessionAffinity: false },
  });

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(snippet);
      setCopied(true);
      setTimeout(() => setCopied(false), 1600);
    } catch {
      // Clipboard unavailable
    }
  };

  const variants =
    locale === 'ko'
      ? [
          {
            suffix: ':fast',
            desc: 'TTFT(첫 토큰 지연)가 가장 낮은 업스트림 엔드포인트 우선 라우팅',
            example: `${sampleModel}:fast`,
          },
          {
            suffix: ':nitro',
            desc: '최고 처리량(tokens/sec) 추론 엔드포인트 우선 선택',
            example: `${sampleModel}:nitro`,
          },
          {
            suffix: ':floor',
            desc: '동일 모델 중 토큰 단가가 가장 낮은 엔드포인트 우선 라우팅',
            example: `${sampleModel}:floor`,
          },
          {
            suffix: ':free',
            desc: '무료 티어 또는 비용 0 엔드포인트로 제한 라우팅',
            example: `${sampleModel}:free`,
          },
          {
            suffix: ':thinking',
            desc: '확장 추론(Reasoning / Extended Thinking) 모드 활성화',
            example: `${sampleModel}:thinking`,
          },
          {
            suffix: ':online',
            desc: '실시간 웹 검색 보강이 지원되는 엔드포인트로 라우팅',
            example: `${sampleModel}:online`,
          },
        ]
      : [
          {
            suffix: ':fast',
            desc: 'Prefer the upstream endpoint with lowest time-to-first-token (TTFT).',
            example: `${sampleModel}:fast`,
          },
          {
            suffix: ':nitro',
            desc: 'Prefer highest token generation throughput (tokens/sec).',
            example: `${sampleModel}:nitro`,
          },
          {
            suffix: ':floor',
            desc: 'Route to the lowest-cost endpoint serving the requested model.',
            example: `${sampleModel}:floor`,
          },
          {
            suffix: ':free',
            desc: 'Restrict routing to zero-cost / free-tier endpoints.',
            example: `${sampleModel}:free`,
          },
          {
            suffix: ':thinking',
            desc: 'Enable extended reasoning / thinking output where supported.',
            example: `${sampleModel}:thinking`,
          },
          {
            suffix: ':online',
            desc: 'Route through web-grounded / online-augmented endpoints.',
            example: `${sampleModel}:online`,
          },
        ];

  const headers =
    locale === 'ko'
      ? [
          {
            name: 'Authorization / API-KEY',
            purpose: 'Bearer 토큰 또는 Virtual Key 인증',
            value: 'Bearer <key>',
          },
          {
            name: 'X-Ogem-Tags',
            purpose: '리전·컴플라이언스 태그 기반 업스트림 필터링',
            value: 'asia, tokyo, singapore, us',
          },
          {
            name: 'X-Session-ID',
            purpose: '대화 세션 어피니티 고정 (프롬프트 캐시 적중률 향상)',
            value: 'sess_8f42a91c',
          },
          {
            name: 'X-Ogem-Provider / Region',
            purpose: '응답 헤더: 실제 실행된 프로바이더 및 리전',
            value: 'vertex / asia-northeast1',
          },
          {
            name: 'X-Ogem-Cost-USD',
            purpose: '응답 헤더: 요청당 USD 비용 (스트리밍은 마지막 청크의 usage.cost)',
            value: '0.000412',
          },
          {
            name: 'X-Ogem-Overhead-Us',
            purpose: '응답 헤더: Ogem 게이트웨이 자체 처리 시간 (µs)',
            value: '240',
          },
        ]
      : [
          {
            name: 'Authorization / API-KEY',
            purpose: 'Authenticate with a Bearer token or Ogem Virtual Key.',
            value: 'Bearer <key>',
          },
          {
            name: 'X-Ogem-Tags',
            purpose: 'Filter candidate upstreams by residency or deployment tags.',
            value: 'asia, tokyo, singapore, us',
          },
          {
            name: 'X-Session-ID',
            purpose: 'Pin consecutive turns to one upstream for prompt cache hits.',
            value: 'sess_8f42a91c',
          },
          {
            name: 'X-Ogem-Provider / Region',
            purpose: 'Response header reporting selected provider & region.',
            value: 'vertex / asia-northeast1',
          },
          {
            name: 'X-Ogem-Cost-USD',
            purpose: 'Response header with the request cost in USD (streamed answers: usage.cost in the last chunk).',
            value: '0.000412',
          },
          {
            name: 'X-Ogem-Overhead-Us',
            purpose: 'Response header reporting gateway overhead in microseconds.',
            value: '240',
          },
        ];

  // Through NEXT Hub only the operations registered for the service answer (/v1/*);
  // the /api/v1/* paths are the runtime's own.
  const gatewayEndpoints =
    locale === 'ko'
      ? [
          { method: 'POST', path: '/v1/chat/completions', summary: 'OpenAI 호환 채팅 완성 및 SSE 스트리밍' },
          { method: 'POST', path: '/v1/messages', summary: 'Anthropic Messages API 네이티브 호환 (Claude Code 지원)' },
          { method: 'POST', path: '/v1/responses', summary: 'OpenAI Responses API 호환' },
          { method: 'POST', path: '/v1/embeddings', summary: '임베딩 생성' },
          { method: 'GET', path: '/v1/models', summary: '호출할 수 있는 모델 목록' },
        ]
      : [
          { method: 'POST', path: '/v1/chat/completions', summary: 'OpenAI-compatible chat completions with SSE streaming.' },
          { method: 'POST', path: '/v1/messages', summary: 'Native Anthropic Messages API (compatible with Claude Code).' },
          { method: 'POST', path: '/v1/responses', summary: 'OpenAI Responses API endpoint.' },
          { method: 'POST', path: '/v1/embeddings', summary: 'Create embeddings.' },
          { method: 'GET', path: '/v1/models', summary: 'Models you can call.' },
        ];

  const directEndpoints =
    locale === 'ko'
      ? [
          {
            method: 'POST',
            path: '/api/v1/chat/completions',
            summary: 'OpenAI / OpenRouter 호환 채팅 완성 및 SSE 스트리밍',
          },
          {
            method: 'POST',
            path: '/v1/messages',
            summary: 'Anthropic Messages API 네이티브 호환 (Claude Code 지원)',
          },
          {
            method: 'POST',
            path: '/v1/responses',
            summary: 'OpenAI Responses API 호환',
          },
          {
            method: 'GET',
            path: '/api/v1/models',
            summary: '가격·컨텍스트·지원 파라미터가 포함된 모델 카탈로그',
          },
          {
            method: 'GET',
            path: '/api/v1/models/{id}/endpoints',
            summary: '특정 모델의 프로바이더·리전별 라이브 엔드포인트 조회',
          },
          {
            method: 'GET',
            path: '/api/v1/providers',
            summary: '활성 및 내장 프로바이더 카탈로그 조회',
          },
          {
            method: 'GET',
            path: '/api/v1/gateway/health',
            summary: '게이트웨이 라우팅 헬스·서킷 브레이커 상태 조회',
          },
          {
            method: 'GET',
            path: '/api/v1/activity',
            summary: '요청 사용량 집계 및 모델 랭킹 조회',
          },
          {
            method: 'GET',
            path: '/api/v1/credits',
            summary: '현재 키의 예산 및 누적 사용 금액 조회',
          },
        ]
      : [
          {
            method: 'POST',
            path: '/api/v1/chat/completions',
            summary: 'OpenAI & OpenRouter drop-in chat completions with SSE streaming.',
          },
          {
            method: 'POST',
            path: '/v1/messages',
            summary: 'Native Anthropic Messages API (compatible with Claude Code).',
          },
          {
            method: 'POST',
            path: '/v1/responses',
            summary: 'OpenAI Responses API endpoint.',
          },
          {
            method: 'GET',
            path: '/api/v1/models',
            summary: 'Normalized model catalog with pricing, context, and capabilities.',
          },
          {
            method: 'GET',
            path: '/api/v1/models/{id}/endpoints',
            summary: 'Live provider & region endpoints serving a model.',
          },
          {
            method: 'GET',
            path: '/api/v1/providers',
            summary: 'Configured and built-in provider catalog.',
          },
          {
            method: 'GET',
            path: '/api/v1/gateway/health',
            summary: 'Gateway routing health, active endpoints, and circuit breakers.',
          },
          {
            method: 'GET',
            path: '/api/v1/activity',
            summary: 'Aggregated request logs, latency, and model rankings.',
          },
          {
            method: 'GET',
            path: '/api/v1/credits',
            summary: 'Budget limit and cumulative spend for the active caller.',
          },
        ];
  const endpoints = endpointMode === 'gateway' ? gatewayEndpoints : directEndpoints;

  return (
    <div>
      <div className="view-container view-container--tight-bottom">
        <div className="section-head section-head--flush">
          <div className="section-head__titles">
            <h1 className="section-head__title">{t.docs.title}</h1>
            <p className="section-head__subtitle">{t.docs.subtitle}</p>
          </div>
        </div>
      </div>

      {/* Cobalt Signature High-Contrast Showcase Band */}
      <section className="graphite-band" data-surface="dark" aria-label={t.docs.bandEyebrow}>
        <div className="graphite-band__inner">
          <div>
            <div className="graphite-band__eyebrow">{t.docs.bandEyebrow}</div>
            <h2 className="graphite-band__title">{t.docs.bandTitle}</h2>
            <p className="graphite-band__desc">{t.docs.bandDesc}</p>

            <div className="graphite-endpoint-switch" role="group" aria-label={t.docs.endpointLabel}>
              <button
                type="button"
                className={
                  endpointMode === 'gateway'
                    ? 'graphite-endpoint-btn graphite-endpoint-btn--active'
                    : 'graphite-endpoint-btn'
                }
                onClick={() => setEndpointMode('gateway')}
              >
                {t.docs.endpointModeGateway}
              </button>
              <button
                type="button"
                className={
                  endpointMode === 'direct'
                    ? 'graphite-endpoint-btn graphite-endpoint-btn--active'
                    : 'graphite-endpoint-btn'
                }
                onClick={() => setEndpointMode('direct')}
              >
                {t.docs.endpointModeDirect}
              </button>
            </div>

            <div className="graphite-url-box" title={selectedUrl}>
              {selectedUrl}
            </div>
          </div>

          <div className="graphite-code-panel">
            <div className="graphite-code-tabs">
              <div className="graphite-tabs-list" role="tablist">
                {DOC_TABS.map((tab) => (
                  <button
                    key={tab.id}
                    type="button"
                    role="tab"
                    aria-selected={activeTab === tab.id}
                    className={
                      activeTab === tab.id ? 'graphite-tab graphite-tab--active' : 'graphite-tab'
                    }
                    onClick={() => {
                      setActiveTab(tab.id);
                      setCopied(false);
                    }}
                  >
                    {tab.label}
                  </button>
                ))}
              </div>
              <button type="button" className="code-block__copy" onClick={handleCopy}>
                {copied ? (
                  <Check size={12} strokeWidth={1.75} aria-hidden="true" />
                ) : (
                  <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
                )}
                <span>{copied ? t.docs.copied : t.docs.copyCode}</span>
              </button>
            </div>
            <pre className="graphite-pre">
              <HighlightedCode code={snippet} lang={activeTab} />
            </pre>
          </div>
        </div>
      </section>

      <div className="view-container view-container--flush-top">
        <div className="docs-tables-grid">
          <section>
            <div className="subsection__head">
              <div>
                <h2 className="subsection__title">{t.docs.variantsTitle}</h2>
                <p className="params-hint">{t.docs.variantsDesc}</p>
              </div>
            </div>
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.docs.colVariant}</th>
                    <th>{t.docs.colBehavior}</th>
                    <th>{t.docs.colExample}</th>
                  </tr>
                </thead>
                <tbody>
                  {variants.map((row) => (
                    <tr key={row.suffix}>
                      <td>
                        <span className="tag tag--accent">{row.suffix}</span>
                      </td>
                      <td>{row.desc}</td>
                      <td className="mono">{row.example}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </section>

          <section>
            <div className="subsection__head">
              <div>
                <h2 className="subsection__title">{t.docs.headersTitle}</h2>
                <p className="params-hint">{t.docs.headersDesc}</p>
              </div>
            </div>
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.docs.colHeader}</th>
                    <th>{t.docs.colPurpose}</th>
                    <th>{t.docs.colValue}</th>
                  </tr>
                </thead>
                <tbody>
                  {headers.map((row) => (
                    <tr key={row.name}>
                      <td className="mono">{row.name}</td>
                      <td>{row.purpose}</td>
                      <td className="mono">{row.value}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </section>

          <section>
            <div className="subsection__head">
              <div>
                <h2 className="subsection__title">{t.docs.endpointsTitle}</h2>
                <p className="params-hint">{endpointMode === 'gateway' ? t.docs.endpointsDescGateway : t.docs.endpointsDesc}</p>
              </div>
            </div>
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.docs.colMethod}</th>
                    <th>{t.docs.colPath}</th>
                    <th>{t.docs.colSummary}</th>
                  </tr>
                </thead>
                <tbody>
                  {endpoints.map((row) => (
                    <tr key={row.path}>
                      <td>
                        <span className={row.method === 'POST' ? 'tag tag--accent' : 'tag'}>
                          {row.method}
                        </span>
                      </td>
                      <td className="mono">{row.path}</td>
                      <td>{row.summary}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </section>
        </div>
      </div>
    </div>
  );
}
