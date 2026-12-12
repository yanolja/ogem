import { useState } from 'react';
import { RefreshCw, Search } from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { GatewayHealth, NormalizedModel, ProviderEntry } from '../types';
import { formatUptime } from '../lib/format';
import { ProviderIcon } from '../components/ProviderIcon';

interface ProvidersViewProps {
  providers: ProviderEntry[];
  models: NormalizedModel[];
  health: GatewayHealth;
  loading: boolean;
  error: string | null;
  t: TranslationStrings;
  onRefresh: () => void;
}

const CATEGORIES = ['all', 'enterprise', 'inference', 'aggregator', 'regional', 'local'] as const;

export function ProvidersView({
  providers,
  models,
  health,
  loading,
  error,
  t,
  onRefresh,
}: ProvidersViewProps) {
  const [category, setCategory] = useState<string>('all');
  const [search, setSearch] = useState('');

  const modelCountsByProvider = new Map<string, number>();
  // By the provider each model is routed to (openrouter for anthropic/claude-sonnet-5-5),
  // under the gateway's slug (vertex) and the canonical one (google).
  for (const m of models) {
    const keys = new Set([m.routeProviderSlug.toLowerCase(), m.routeProvider.toLowerCase()]);
    for (const key of keys) modelCountsByProvider.set(key, (modelCountsByProvider.get(key) ?? 0) + 1);
  }

  const healthByProvider = new Map<
    string,
    { regions: Set<string>; endpoints: number; circuit: string; models: number }
  >();
  for (const detail of health.providers) {
    const key = detail.provider.toLowerCase();
    const entry = healthByProvider.get(key) ?? {
      regions: new Set<string>(),
      endpoints: 0,
      circuit: detail.circuitState || detail.status || '',
      models: 0,
    };
    if (detail.region) entry.regions.add(detail.region);
    entry.endpoints += detail.endpoints ?? 1;
    if (detail.models) entry.models += detail.models;
    if (detail.circuitState && detail.circuitState !== 'closed') {
      entry.circuit = detail.circuitState;
    }
    healthByProvider.set(key, entry);
  }

  const activeProviders = providers.filter((p) => p.configured);
  const activeProvidersStat =
    health.activeProviders !== null
      ? String(health.activeProviders)
      : providers.length > 0
        ? String(activeProviders.length)
        : '-';

  const routableEndpointsStat =
    health.routableEndpoints !== null ? String(health.routableEndpoints) : '-';

  const trimmed = search.trim().toLowerCase();
  const catalogFiltered = providers.filter((p) => {
    if (category !== 'all' && p.category.toLowerCase() !== category) return false;
    if (trimmed) {
      return (
        p.name.toLowerCase().includes(trimmed) ||
        p.slug.toLowerCase().includes(trimmed) ||
        p.description.toLowerCase().includes(trimmed)
      );
    }
    return true;
  });

  const categoryLabels: Record<string, string> = {
    all: t.providers.allCategories,
    enterprise: t.providers.catEnterprise,
    inference: t.providers.catInference,
    aggregator: t.providers.catAggregator,
    regional: t.providers.catRegional,
    local: t.providers.catLocal,
  };

  const renderCircuitBadge = (rawCircuit: string) => {
    const normalized = rawCircuit.toLowerCase();
    if (!rawCircuit || normalized === 'closed' || normalized === 'healthy') {
      return <span className="tag tag--ok">{t.providers.circuitClosed}</span>;
    }
    if (normalized === 'half_open' || normalized === 'half-open') {
      return <span className="tag tag--warn">{rawCircuit}</span>;
    }
    return <span className="tag tag--err">{rawCircuit}</span>;
  };

  const renderCaps = (p: ProviderEntry) => {
    const labels: string[] = [];
    if (p.capabilities.chat) labels.push('Chat');
    if (p.capabilities.embeddings) labels.push('Embed');
    if (p.capabilities.images) labels.push('Image');
    if (p.capabilities.audio) labels.push('Audio');
    if (p.capabilities.rerank) labels.push('Rerank');
    if (labels.length === 0) return '-';
    return (
      <span className="cap-list">
        {labels.map((cap) => (
          <span key={cap} className="tag">
            {cap}
          </span>
        ))}
      </span>
    );
  };

  return (
    <div className="view-container">
      <div className="section-head">
        <div className="section-head__titles">
          <h1 className="section-head__title">{t.providers.title}</h1>
          <p className="section-head__subtitle">{t.providers.subtitle}</p>
        </div>
        <div className="section-head__actions">
          <button type="button" className="btn btn--sm" disabled={loading} onClick={onRefresh}>
            <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.providers.refresh}</span>
          </button>
        </div>
      </div>

      {error && <div className="msg-error mb-sm">{error}</div>}

      <div className="stat-strip" role="region" aria-label="Gateway health summary">
        <div className="stat-cell">
          <div className="stat-cell__label">{t.providers.statEndpoints}</div>
          <div className="stat-cell__value">{routableEndpointsStat}</div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.providers.statActiveProviders}</div>
          <div className="stat-cell__value">{activeProvidersStat}</div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.providers.statStrategy}</div>
          <div className="stat-cell__value stat-cell__value--mono mono">
            {health.routingStrategy || '-'}
          </div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.providers.statUptime}</div>
          <div className="stat-cell__value">
            {formatUptime(health.uptimeSeconds, health.uptimeText)}
          </div>
        </div>
      </div>

      {/* Section 1: Active Configured Providers */}
      {activeProviders.length > 0 && (
        <section className="subsection">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title">
                {t.providers.activeSectionTitle} ({activeProviders.length})
              </h2>
              <p className="params-hint">{t.providers.activeSectionDesc}</p>
            </div>
          </div>

          <div className="active-providers-grid">
            {activeProviders.map((p) => {
              const hDetail = healthByProvider.get(p.slug.toLowerCase());
              const regionsList =
                p.regions.length > 0
                  ? p.regions
                  : hDetail
                    ? Array.from(hDetail.regions)
                    : [];
              const modelCount =
                p.modelCount ||
                hDetail?.models ||
                modelCountsByProvider.get(p.slug.toLowerCase()) ||
                modelCountsByProvider.get(p.canonicalSlug.toLowerCase()) ||
                0;
              const rawCircuit = p.circuitState || hDetail?.circuit || '';

              return (
                <article key={p.slug} className="provider-live-card">
                  <div className="provider-live-card__head">
                    <div className="provider-live-card__identity">
                      <span className="provider-badge-frame">
                        <ProviderIcon provider={p.canonicalSlug} size={18} />
                      </span>
                      <div className="provider-live-card__titles">
                        <div className="model-cell__name">{p.name}</div>
                        <div className="model-cell__id">
                          {p.slug} · {categoryLabels[p.category] || p.category}
                        </div>
                      </div>
                    </div>
                    <span className="tag tag--ok">{t.providers.statusLive}</span>
                  </div>

                  <div className="provider-live-card__metrics">
                    <div>
                      <div className="metric-pair__label">{t.providers.colCircuit}</div>
                      <div className="provider-live-card__val">{renderCircuitBadge(rawCircuit)}</div>
                    </div>
                    <div>
                      <div className="metric-pair__label">{t.providers.colModels}</div>
                      <div className="metric-pair__value">{modelCount > 0 ? modelCount : '-'}</div>
                    </div>
                    <div>
                      <div className="metric-pair__label">{t.providers.colRegions}</div>
                      <div className="metric-pair__value">
                        {regionsList.length > 0
                          ? regionsList.length
                          : p.endpointCount || hDetail?.endpoints || '-'}
                      </div>
                    </div>
                  </div>

                  {regionsList.length > 0 && (
                    <div className="provider-live-card__regions">
                      {regionsList.slice(0, 6).map((reg) => (
                        <span key={reg} className="tag">
                          {reg}
                        </span>
                      ))}
                      {regionsList.length > 6 && (
                        <span className="tag">+{regionsList.length - 6}</span>
                      )}
                      {p.zdr && <span className="tag tag--accent">ZDR</span>}
                    </div>
                  )}
                </article>
              );
            })}
          </div>
        </section>
      )}

      {/* Section 2: Full Built-in Provider Catalog */}
      <section className="subsection">
        <div className="subsection__head">
          <div>
            <h2 className="subsection__title">
              {t.providers.catalogSectionTitle} ({providers.length})
            </h2>
            <p className="params-hint">{t.providers.catalogSectionDesc}</p>
          </div>
        </div>

        <div className="filter-bar">
          <div className="filter-row">
            <div className="filter-search">
              <Search
                size={14}
                strokeWidth={1.75}
                className="filter-search__icon"
                aria-hidden="true"
              />
              <input
                type="text"
                className="input filter-search__input"
                placeholder={t.providers.searchPlaceholder}
                value={search}
                onChange={(e) => setSearch(e.target.value)}
              />
            </div>

            <div className="filter-chips">
              {CATEGORIES.map((cat) => (
                <button
                  key={cat}
                  type="button"
                  className={category === cat ? 'filter-chip filter-chip--active' : 'filter-chip'}
                  onClick={() => setCategory(cat)}
                >
                  {categoryLabels[cat] || cat}
                </button>
              ))}
            </div>
          </div>
        </div>

        {catalogFiltered.length === 0 ? (
          <div className="empty-state">
            <div className="empty-state__title">{t.providers.emptyTitle}</div>
            <p className="empty-state__hint">{t.providers.emptyHint}</p>
          </div>
        ) : (
          <div className="table-scroll">
            <table className="spec-table">
              <thead>
                <tr>
                  <th>{t.providers.colProvider}</th>
                  <th>{t.providers.colCategory}</th>
                  <th>{t.providers.colStatus}</th>
                  <th>{t.providers.colRegions}</th>
                  <th>{t.providers.colCapabilities}</th>
                  <th className="num-col">{t.providers.colModels}</th>
                </tr>
              </thead>
              <tbody>
                {catalogFiltered.map((p) => {
                  const hDetail = healthByProvider.get(p.slug.toLowerCase());
                  const regionsList =
                    p.regions.length > 0
                      ? p.regions
                      : hDetail
                        ? Array.from(hDetail.regions)
                        : [];
                  const endpointCount = p.endpointCount || hDetail?.endpoints || 0;
                  const modelCount =
                    p.modelCount ||
                    hDetail?.models ||
                    modelCountsByProvider.get(p.slug.toLowerCase()) ||
                    0;

                  return (
                    <tr key={p.slug}>
                      <td>
                        <div className="inline-icon-label">
                          <ProviderIcon provider={p.canonicalSlug} size={16} />
                          <div className="model-cell">
                            <span className="model-cell__name">{p.name}</span>
                            <span className="model-cell__id">
                              {p.slug} · {p.type}
                              {p.zdr ? ' · ZDR' : ''}
                            </span>
                          </div>
                        </div>
                      </td>
                      <td>
                        <span className="tag">{categoryLabels[p.category] || p.category}</span>
                      </td>
                      <td>
                        {p.configured ? (
                          <span className="tag tag--ok">{t.providers.statusLive}</span>
                        ) : (
                          <span className="tag">{t.providers.statusAvailable}</span>
                        )}
                      </td>
                      <td className="mono">
                        {regionsList.length > 0
                          ? regionsList.join(', ')
                          : endpointCount > 0
                            ? `${endpointCount} ep`
                            : '-'}
                      </td>
                      <td>{renderCaps(p)}</td>
                      <td className="num-col">{modelCount > 0 ? modelCount : '-'}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}
