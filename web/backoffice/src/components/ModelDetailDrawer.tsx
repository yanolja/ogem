import { useEffect, useState } from 'react';
import { Calculator, Check, Columns2, Copy, MessageSquare, X } from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { ChatParameters, ModelEndpointDescriptor, NormalizedModel } from '../types';
import { type ApiClientContext, fetchModelEndpoints } from '../lib/api';
import {
  formatCompactNumber,
  formatContext,
  formatDollarSummary,
  formatNumber,
  formatPricePer1M,
  isChatModel,
} from '../lib/format';
import { type CodeSnippetLang, generateCodeSnippet } from '../lib/snippets';
import { getProviderDisplayName } from '../lib/providers';
import { HighlightedCode } from './CodeBlock';
import { ProviderIcon } from './ProviderIcon';

interface ModelDetailDrawerProps {
  model: NormalizedModel | null;
  onClose: () => void;
  apiCtx: ApiClientContext;
  baseUrl: string;
  defaultParams: ChatParameters;
  t: TranslationStrings;
  onOpenInChat: (modelId: string) => void;
  onAddToCompare: (modelId: string) => void;
}

const SNIPPET_TABS: Array<{ id: CodeSnippetLang; label: string }> = [
  { id: 'python', label: 'Python' },
  { id: 'typescript', label: 'TypeScript' },
  { id: 'curl', label: 'cURL' },
  { id: 'anthropic', label: 'Anthropic' },
];

export function ModelDetailDrawer({
  model,
  onClose,
  apiCtx,
  baseUrl,
  defaultParams,
  t,
  onOpenInChat,
  onAddToCompare,
}: ModelDetailDrawerProps) {
  const [endpoints, setEndpoints] = useState<ModelEndpointDescriptor[]>([]);
  const [loadingEndpoints, setLoadingEndpoints] = useState(false);
  const [endpointError, setEndpointError] = useState<string | null>(null);
  const [snippetLang, setSnippetLang] = useState<CodeSnippetLang>('python');
  const [copiedId, setCopiedId] = useState(false);
  const [copiedCode, setCopiedCode] = useState(false);

  // Interactive Monthly Cost Estimator state
  const [dailyReqs, setDailyReqs] = useState(1000);
  const [avgInputTok, setAvgInputTok] = useState(1500);
  const [avgOutputTok, setAvgOutputTok] = useState(600);

  const modelId = model?.id ?? '';

  useEffect(() => {
    if (!modelId) return;
    let cancelled = false;
    setLoadingEndpoints(true);
    setEndpointError(null);
    setEndpoints([]);

    fetchModelEndpoints(apiCtx, modelId)
      .then((list) => {
        if (!cancelled) {
          setEndpoints(list);
          setLoadingEndpoints(false);
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setEndpointError(err instanceof Error ? err.message : t.models.drawerEndpointsError);
          setLoadingEndpoints(false);
        }
      });

    return () => {
      cancelled = true;
    };
  }, [
    modelId,
    apiCtx.mode,
    apiCtx.standaloneConfig.baseUrl,
    apiCtx.standaloneConfig.apiKey,
    t.models.drawerEndpointsError,
  ]);

  useEffect(() => {
    if (!model) return;
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', handleKey);
    return () => window.removeEventListener('keydown', handleKey);
  }, [model, onClose]);

  if (!model) return null;

  const snippet = generateCodeSnippet(snippetLang, {
    baseUrl,
    modelId: model.id,
    messages: [{ role: 'user', content: 'Explain prompt caching in two sentences.' }],
    params: { ...defaultParams, variant: '', regionTag: '', sessionAffinity: false },
  });

  const handleCopyModelId = async () => {
    try {
      await navigator.clipboard.writeText(model.id);
      setCopiedId(true);
      setTimeout(() => setCopiedId(false), 1500);
    } catch {
      // Ignore clipboard failure
    }
  };

  const handleCopySnippet = async () => {
    try {
      await navigator.clipboard.writeText(snippet);
      setCopiedCode(true);
      setTimeout(() => setCopiedCode(false), 1500);
    } catch {
      // Ignore clipboard failure
    }
  };

  const dailyInputTokens = dailyReqs * avgInputTok;
  const dailyOutputTokens = dailyReqs * avgOutputTok;
  const dailySpend =
    (dailyInputTokens / 1_000_000) * model.inputPricePer1M +
    (dailyOutputTokens / 1_000_000) * model.outputPricePer1M;
  const monthlySpend = dailySpend * 30;
  const monthlyTokens = (dailyInputTokens + dailyOutputTokens) * 30;

  return (
    <div
      className="drawer-scrim"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <aside
        className="drawer-panel"
        role="dialog"
        aria-modal="true"
        aria-labelledby="model-drawer-title"
      >
        <div className="drawer-panel__head">
          <div className="drawer-head-identity">
            <span className="provider-badge-frame provider-badge-frame--lg">
              <ProviderIcon provider={model.canonicalProvider} size={22} />
            </span>
            <div className="drawer-head-identity__text">
              <h2 id="model-drawer-title" className="modal-dialog__title">
                {model.name}
              </h2>
              <div className="model-cell__id-row">
                <span className="model-cell__id">{model.id}</span>
                <button
                  type="button"
                  className="inline-copy-btn"
                  onClick={handleCopyModelId}
                  aria-label={t.chat.copy}
                >
                  {copiedId ? (
                    <Check size={12} strokeWidth={1.75} aria-hidden="true" />
                  ) : (
                    <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
                  )}
                </button>
                <span className="tag">{getProviderDisplayName(model.canonicalProvider)}</span>
              </div>
            </div>
          </div>

          <button
            type="button"
            className="btn btn--ghost btn--icon-sm drawer-close-btn"
            onClick={onClose}
            aria-label={t.viewCode.close}
          >
            <X size={16} strokeWidth={1.75} aria-hidden="true" />
          </button>
        </div>

        <div className="drawer-panel__body">
          <div className="drawer-actions">
            <button
              type="button"
              className="btn btn--primary"
              disabled={!isChatModel(model)}
              title={isChatModel(model) ? undefined : t.models.notChatModel}
              onClick={() => {
                onOpenInChat(model.id);
                onClose();
              }}
            >
              <MessageSquare size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.models.drawerOpenChat}</span>
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => {
                onAddToCompare(model.id);
                onClose();
              }}
            >
              <Columns2 size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.models.drawerAddCompare}</span>
            </button>
          </div>

          <div>
            <h3 className="drawer-section-title">{t.models.drawerSpecs}</h3>
            <div className="drawer-specs-grid">
              <div className="drawer-spec-cell">
                <div className="metric-pair__label">{t.models.drawerContext}</div>
                <div className="metric-pair__value">{formatContext(model.contextLength)}</div>
              </div>
              <div className="drawer-spec-cell">
                <div className="metric-pair__label">{t.models.drawerMaxOutput}</div>
                <div className="metric-pair__value">{formatContext(model.maxCompletionTokens)}</div>
              </div>
              <div className="drawer-spec-cell">
                <div className="metric-pair__label">{t.models.drawerLiveEndpoints}</div>
                <div className="metric-pair__value">
                  {loadingEndpoints ? '…' : endpoints.length > 0 ? endpoints.length : '-'}
                </div>
              </div>
              <div className="drawer-spec-cell">
                <div className="metric-pair__label">{t.models.drawerInputPrice}</div>
                <div className="metric-pair__value">
                  {formatPricePer1M(model.inputPricePer1M, t.models.freeLabel, model.hasPricing)}
                </div>
              </div>
              <div className="drawer-spec-cell">
                <div className="metric-pair__label">{t.models.drawerOutputPrice}</div>
                <div className="metric-pair__value">
                  {formatPricePer1M(model.outputPricePer1M, t.models.freeLabel, model.hasPricing)}
                </div>
              </div>
              <div className="drawer-spec-cell">
                <div className="metric-pair__label">{t.models.drawerCachePrice}</div>
                <div className="metric-pair__value">
                  {model.cachedReadPer1M > 0
                    ? formatPricePer1M(model.cachedReadPer1M, t.models.freeLabel, true)
                    : '-'}
                </div>
              </div>
            </div>
          </div>

          {/* Interactive Monthly Cost Estimator */}
          <div className="estimator-card">
            <div className="estimator-card__head">
              <span className="estimator-card__title">
                <Calculator size={14} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.models.drawerEstimator}</span>
              </span>
              <span className="tag mono">{model.modality}</span>
            </div>

            {!model.hasPricing ? (
              <p className="params-hint">{t.models.drawerEstimatorUnavailable}</p>
            ) : (
              <>
                <div className="estimator-sliders">
                  <div className="params-group">
                    <div className="params-label-row">
                      <label htmlFor="est-reqs" className="params-label">
                        {t.models.estimatorDailyReqs}
                      </label>
                      <span className="params-val">{formatNumber(dailyReqs)} / day</span>
                    </div>
                    <input
                      id="est-reqs"
                      type="range"
                      min="50"
                      max="50000"
                      step="50"
                      className="params-slider"
                      value={dailyReqs}
                      onChange={(e) => setDailyReqs(Number(e.target.value))}
                    />
                  </div>

                  <div className="estimator-slider-pair">
                    <div className="params-group">
                      <div className="params-label-row">
                        <label htmlFor="est-in" className="params-label">
                          {t.models.estimatorAvgInput}
                        </label>
                        <span className="params-val">{formatNumber(avgInputTok)}</span>
                      </div>
                      <input
                        id="est-in"
                        type="range"
                        min="100"
                        max="32000"
                        step="100"
                        className="params-slider"
                        value={avgInputTok}
                        onChange={(e) => setAvgInputTok(Number(e.target.value))}
                      />
                    </div>

                    <div className="params-group">
                      <div className="params-label-row">
                        <label htmlFor="est-out" className="params-label">
                          {t.models.estimatorAvgOutput}
                        </label>
                        <span className="params-val">{formatNumber(avgOutputTok)}</span>
                      </div>
                      <input
                        id="est-out"
                        type="range"
                        min="50"
                        max="8000"
                        step="50"
                        className="params-slider"
                        value={avgOutputTok}
                        onChange={(e) => setAvgOutputTok(Number(e.target.value))}
                      />
                    </div>
                  </div>
                </div>

                <div className="estimator-results">
                  <div className="estimator-metric">
                    <div className="metric-pair__label">{t.models.estimatorDailySpend}</div>
                    <div className="estimator-metric__val">{formatDollarSummary(dailySpend)}</div>
                  </div>
                  <div className="estimator-metric estimator-metric--highlight">
                    <div className="metric-pair__label">{t.models.estimatorMonthlySpend}</div>
                    <div className="estimator-metric__val estimator-metric__val--accent">
                      {formatDollarSummary(monthlySpend)}
                    </div>
                  </div>
                  <div className="estimator-metric">
                    <div className="metric-pair__label">{t.models.estimatorMonthlyTokens}</div>
                    <div className="estimator-metric__val">{formatCompactNumber(monthlyTokens)}</div>
                  </div>
                </div>

                {model.cachedReadPer1M > 0 && (
                  <p className="params-hint mono">
                    {t.models.estimatorCacheNote}:{' '}
                    {formatPricePer1M(model.cachedReadPer1M, t.models.freeLabel, true)} / 1M
                  </p>
                )}
              </>
            )}
          </div>

          {model.supportedParameters.length > 0 && (
            <div>
              <h3 className="drawer-section-title">{t.models.drawerParams}</h3>
              <div className="cap-list">
                {model.supportedParameters.map((param) => (
                  <span key={param} className="tag">
                    {param}
                  </span>
                ))}
              </div>
            </div>
          )}

          <div>
            <h3 className="drawer-section-title">{t.models.drawerEndpoints}</h3>
            {loadingEndpoints ? (
              <p className="params-hint">{t.models.drawerEndpointsLoading}</p>
            ) : endpointError ? (
              <div className="msg-error">{endpointError}</div>
            ) : endpoints.length === 0 ? (
              <p className="params-hint">{t.models.drawerEndpointsEmpty}</p>
            ) : (
              <div className="table-scroll">
                <table className="spec-table">
                  <thead>
                    <tr>
                      <th>{t.models.epProvider}</th>
                      <th>{t.models.epRegion}</th>
                      <th>{t.models.epStatus}</th>
                      <th className="num-col">{t.models.epContext}</th>
                      <th className="num-col">{t.models.epPricing}</th>
                      <th>{t.models.epLimits}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {endpoints.map((ep, idx) => (
                      <tr key={`${ep.providerName}-${ep.tag}-${idx}`}>
                        <td>
                          <span className="inline-icon-label mono">
                            <ProviderIcon provider={ep.providerName} size={14} />
                            <span>{ep.providerName}</span>
                          </span>
                        </td>
                        <td className="mono">{ep.region}</td>
                        <td>
                          <span className={ep.status === 'online' ? 'tag tag--ok' : 'tag tag--warn'}>
                            {ep.status}
                          </span>
                        </td>
                        <td className="num-col">{formatContext(ep.contextLength)}</td>
                        <td className="num-col">
                          {ep.hasPricing
                            ? `${formatPricePer1M(ep.inputPricePer1M, t.models.freeLabel, true)} / ${formatPricePer1M(ep.outputPricePer1M, t.models.freeLabel, true)}`
                            : '-'}
                        </td>
                        <td>
                          <div className="cap-list">
                            {ep.rpmLimit ? <span className="tag">{ep.rpmLimit} RPM</span> : null}
                            {ep.tpmLimit ? <span className="tag">{ep.tpmLimit} TPM</span> : null}
                            {ep.zdr ? <span className="tag tag--accent">{t.models.epZdr}</span> : null}
                            {!ep.rpmLimit && !ep.tpmLimit && !ep.zdr ? '-' : null}
                          </div>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>

          <div>
            <h3 className="drawer-section-title">{t.models.drawerSnippets}</h3>
            <div className="graphite-code-panel">
              <div className="graphite-code-tabs">
                <div className="graphite-tabs-list" role="tablist">
                  {SNIPPET_TABS.map((tab) => (
                    <button
                      key={tab.id}
                      type="button"
                      role="tab"
                      aria-selected={snippetLang === tab.id}
                      className={
                        snippetLang === tab.id ? 'graphite-tab graphite-tab--active' : 'graphite-tab'
                      }
                      onClick={() => {
                        setSnippetLang(tab.id);
                        setCopiedCode(false);
                      }}
                    >
                      {tab.label}
                    </button>
                  ))}
                </div>
                <button type="button" className="code-block__copy" onClick={handleCopySnippet}>
                  {copiedCode ? (
                    <Check size={12} strokeWidth={1.75} aria-hidden="true" />
                  ) : (
                    <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
                  )}
                  <span>{copiedCode ? t.chat.copied : t.chat.copy}</span>
                </button>
              </div>
              <pre className="graphite-pre">
                <HighlightedCode code={snippet} lang={snippetLang} />
              </pre>
            </div>
          </div>
        </div>
      </aside>
    </div>
  );
}
