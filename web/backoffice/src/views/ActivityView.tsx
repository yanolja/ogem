import { Fragment, useState } from 'react';
import { ChevronDown, ChevronRight, MessageSquare, RefreshCw, Search } from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type {
  ActivityData,
  ActivityModelRank,
  ActivityRequestRecord,
  CreditsData,
} from '../types';
import {
  formatCompactNumber,
  formatCostUsd,
  formatFullTimestamp,
  formatLatencyMs,
  formatNumber,
  formatOverheadUs,
  formatTimestamp,
} from '../lib/format';
import { canonicalizeProvider } from '../lib/providers';
import {
  MarketShareChart,
  ProviderComparisonChart,
  VolumeTimelineChart,
} from '../components/AnalyticsCharts';
import { ProviderIcon } from '../components/ProviderIcon';

interface ActivityViewProps {
  serverActivity: ActivityData;
  sessionRuns: ActivityRequestRecord[];
  credits: CreditsData | null;
  loading: boolean;
  error: string | null;
  t: TranslationStrings;
  onRefresh: () => void;
  onGoToPlayground: () => void;
}

function buildMergedRankings(
  serverRankings: ActivityModelRank[],
  records: ActivityRequestRecord[],
): ActivityModelRank[] {
  const byModel = new Map<
    string,
    {
      model: string;
      provider: string;
      requests: number;
      totalTokens: number;
      costUsd: number;
      latencySum: number;
      latencyCount: number;
    }
  >();

  for (const r of serverRankings) {
    byModel.set(r.model, {
      model: r.model,
      provider: r.provider,
      requests: r.requests,
      totalTokens: r.totalTokens,
      costUsd: r.costUsd,
      latencySum: r.avgLatencyMs * r.requests,
      latencyCount: r.requests,
    });
  }

  const recordsToFold =
    serverRankings.length > 0 ? records.filter((rec) => rec.source === 'session') : records;

  for (const rec of recordsToFold) {
    const existing = byModel.get(rec.model) ?? {
      model: rec.model,
      provider: rec.provider,
      requests: 0,
      totalTokens: 0,
      costUsd: 0,
      latencySum: 0,
      latencyCount: 0,
    };
    existing.requests += 1;
    existing.totalTokens += rec.totalTokens;
    existing.costUsd += rec.costUsd;
    if (rec.latencyMs > 0) {
      existing.latencySum += rec.latencyMs;
      existing.latencyCount += 1;
    }
    if (!existing.provider && rec.provider) {
      existing.provider = rec.provider;
    }
    byModel.set(rec.model, existing);
  }

  return Array.from(byModel.values())
    .map((entry) => ({
      model: entry.model,
      provider: entry.provider,
      requests: entry.requests,
      totalTokens: entry.totalTokens,
      costUsd: entry.costUsd,
      avgLatencyMs: entry.latencyCount > 0 ? entry.latencySum / entry.latencyCount : 0,
    }))
    .sort((a, b) => b.requests - a.requests || b.totalTokens - a.totalTokens);
}

export function ActivityView({
  serverActivity,
  sessionRuns,
  credits,
  loading,
  error,
  t,
  onRefresh,
  onGoToPlayground,
}: ActivityViewProps) {
  const [searchLogs, setSearchLogs] = useState('');
  const [modelFilter, setModelFilter] = useState('all');
  const [providerFilter, setProviderFilter] = useState('all');
  const [statusFilter, setStatusFilter] = useState<'all' | 'ok' | 'err'>('all');
  const [highlightedModel, setHighlightedModel] = useState<string | null>(null);
  const [expandedTraceId, setExpandedTraceId] = useState<string | null>(null);

  const mergedRecords = [...sessionRuns, ...serverActivity.records];
  const rankings = buildMergedRankings(serverActivity.rankings, mergedRecords);

  const sessionRequests = sessionRuns.length;
  const sessionTokens = sessionRuns.reduce((sum, r) => sum + r.totalTokens, 0);
  const sessionSpend = sessionRuns.reduce((sum, r) => sum + r.costUsd, 0);

  const totalRequests = serverActivity.totalRequests + sessionRequests;
  const totalTokens = serverActivity.totalTokens + sessionTokens;
  const totalSpendUsd = Math.max(
    serverActivity.totalSpendUsd + sessionSpend,
    credits?.totalUsage ?? 0,
  );

  const latencySamples = mergedRecords.filter((r) => r.latencyMs > 0);
  const avgLatencyMs =
    latencySamples.length > 0
      ? latencySamples.reduce((sum, r) => sum + r.latencyMs, 0) / latencySamples.length
      : serverActivity.avgLatencyMs;

  const uniqueModels = Array.from(new Set(mergedRecords.map((r) => r.model))).sort();
  const uniqueProviders = Array.from(new Set(mergedRecords.map((r) => r.provider))).sort();

  const logQuery = searchLogs.trim().toLowerCase();
  const filteredRecords = mergedRecords.filter((rec) => {
    if (modelFilter !== 'all' && rec.model !== modelFilter) return false;
    if (providerFilter !== 'all' && rec.provider !== providerFilter) return false;
    if (statusFilter === 'ok' && rec.status >= 400) return false;
    if (statusFilter === 'err' && rec.status < 400) return false;
    if (logQuery) {
      return (
        rec.model.toLowerCase().includes(logQuery) ||
        rec.provider.toLowerCase().includes(logQuery) ||
        rec.region.toLowerCase().includes(logQuery) ||
        rec.id.toLowerCase().includes(logQuery)
      );
    }
    return true;
  });

  const totalRankedRequests = rankings.reduce((sum, r) => sum + r.requests, 0) || 1;

  return (
    <div className="view-container">
      <div className="section-head">
        <div className="section-head__titles">
          <h1 className="section-head__title">{t.activity.title}</h1>
          <p className="section-head__subtitle">{t.activity.subtitle}</p>
        </div>
        <div className="section-head__actions">
          <button type="button" className="btn btn--sm" disabled={loading} onClick={onRefresh}>
            <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.activity.refresh}</span>
          </button>
        </div>
      </div>

      {error && <div className="msg-error mb-sm">{error}</div>}

      <div className="stat-strip" role="region" aria-label="Usage metrics">
        <div className="stat-cell">
          <div className="stat-cell__label">{t.activity.statRequests}</div>
          <div className="stat-cell__value">
            {totalRequests > 0 ? formatNumber(totalRequests) : '0'}
          </div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.activity.statTokens}</div>
          <div className="stat-cell__value">
            {totalTokens > 0 ? formatCompactNumber(totalTokens) : '0'}
          </div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.activity.statSpend}</div>
          <div className="stat-cell__value">{formatCostUsd(totalSpendUsd)}</div>
          {credits && (
            <div className="stat-cell__sub">
              {t.activity.creditsLabel}:{' '}
              {credits.unlimited ? t.activity.unlimited : formatCostUsd(credits.totalCredits)}
            </div>
          )}
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.activity.statAvgLatency}</div>
          <div className="stat-cell__value">{formatLatencyMs(avgLatencyMs)}</div>
        </div>
      </div>

      {mergedRecords.length === 0 && rankings.length === 0 ? (
        <div className="empty-state">
          <div className="empty-state__title">{t.activity.emptyTitle}</div>
          <p className="empty-state__hint">{t.activity.emptyHint}</p>
          <button type="button" className="btn btn--primary" onClick={onGoToPlayground}>
            <MessageSquare size={14} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.activity.emptyCta}</span>
          </button>
        </div>
      ) : (
        <>
          {/* Interactive SVG Analytics Grid */}
          <div className="analytics-grid">
            <VolumeTimelineChart records={mergedRecords} t={t} />
            <div className="analytics-grid__side">
              <MarketShareChart
                rankings={rankings}
                highlightedModel={highlightedModel}
                onHighlightModel={setHighlightedModel}
                t={t}
              />
              <ProviderComparisonChart records={mergedRecords} rankings={rankings} t={t} />
            </div>
          </div>

          {/* Ranked Model Leaderboard */}
          <section className="subsection">
            <div className="subsection__head">
              <h2 className="subsection__title">{t.activity.rankingsTitle}</h2>
            </div>

            {rankings.length === 0 ? (
              <p className="params-hint">{t.activity.rankingsEmpty}</p>
            ) : (
              <div className="table-scroll">
                <table className="spec-table">
                  <thead>
                    <tr>
                      <th className="num-col">{t.activity.colRank}</th>
                      <th>{t.activity.colRankModel}</th>
                      <th>{t.activity.colRankShare}</th>
                      <th className="num-col">{t.activity.colRankRequests}</th>
                      <th className="num-col">{t.activity.colRankTokens}</th>
                      <th className="num-col">{t.activity.colRankCost}</th>
                      <th className="num-col">{t.activity.colRankLatency}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {rankings.map((rank, idx) => {
                      const sharePct = (rank.requests / totalRankedRequests) * 100;
                      const isActive = highlightedModel === rank.model;
                      const provIcon = canonicalizeProvider(
                        rank.model.includes('/')
                          ? rank.model.split('/')[0]
                          : rank.provider || rank.model,
                      );
                      return (
                        <tr
                          key={rank.model}
                          className={isActive ? 'is-highlighted' : undefined}
                          onMouseEnter={() => setHighlightedModel(rank.model)}
                          onMouseLeave={() => setHighlightedModel(null)}
                        >
                          <td className="num-col mono">{idx + 1}</td>
                          <td>
                            <div className="inline-icon-label">
                              <ProviderIcon provider={provIcon} size={16} />
                              <div className="model-cell">
                                <span className="model-cell__name mono">{rank.model}</span>
                                {rank.provider && (
                                  <span className="model-cell__id">{rank.provider}</span>
                                )}
                              </div>
                            </div>
                          </td>
                          <td>
                            <div className="rank-share-cell">
                              <div className="rank-bar-track" aria-hidden="true">
                                <div
                                  className="rank-bar-fill"
                                  style={{ width: `${Math.max(4, Math.round(sharePct))}%` }}
                                />
                              </div>
                              <span className="mono tabular rank-share-pct">
                                {sharePct.toFixed(1)}%
                              </span>
                            </div>
                          </td>
                          <td className="num-col">{formatNumber(rank.requests)}</td>
                          <td className="num-col">
                            {rank.totalTokens > 0 ? formatCompactNumber(rank.totalTokens) : '—'}
                          </td>
                          <td className="num-col">{formatCostUsd(rank.costUsd)}</td>
                          <td className="num-col">
                            {rank.avgLatencyMs > 0 ? formatLatencyMs(rank.avgLatencyMs) : '—'}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </section>

          {/* Filterable Request Trace Log with Expandable Detail */}
          <section className="subsection">
            <div className="subsection__head">
              <h2 className="subsection__title">
                {t.activity.logsTitle} ({filteredRecords.length})
              </h2>
              <div className="trace-filters">
                <div className="filter-search trace-filters__search">
                  <Search
                    size={13}
                    strokeWidth={1.75}
                    className="filter-search__icon"
                    aria-hidden="true"
                  />
                  <input
                    type="text"
                    className="input filter-search__input trace-search-input"
                    placeholder={t.activity.searchLogsPlaceholder}
                    value={searchLogs}
                    onChange={(e) => setSearchLogs(e.target.value)}
                  />
                </div>

                <select
                  aria-label={t.activity.filterModel}
                  className="select trace-select"
                  value={modelFilter}
                  onChange={(e) => setModelFilter(e.target.value)}
                >
                  <option value="all">{t.activity.allModels}</option>
                  {uniqueModels.map((m) => (
                    <option key={m} value={m}>
                      {m}
                    </option>
                  ))}
                </select>

                <select
                  aria-label={t.activity.filterProvider}
                  className="select trace-select"
                  value={providerFilter}
                  onChange={(e) => setProviderFilter(e.target.value)}
                >
                  <option value="all">{t.activity.allProviders}</option>
                  {uniqueProviders.map((p) => (
                    <option key={p} value={p}>
                      {p}
                    </option>
                  ))}
                </select>

                <select
                  aria-label={t.activity.filterStatus}
                  className="select trace-select"
                  value={statusFilter}
                  onChange={(e) => setStatusFilter(e.target.value as 'all' | 'ok' | 'err')}
                >
                  <option value="all">{t.activity.statusAll}</option>
                  <option value="ok">{t.activity.statusOk}</option>
                  <option value="err">{t.activity.statusErr}</option>
                </select>
              </div>
            </div>

            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.activity.colStatus}</th>
                    <th>{t.activity.colTime}</th>
                    <th>{t.activity.colModel}</th>
                    <th>{t.activity.colProviderRegion}</th>
                    <th className="num-col">{t.activity.colTokens}</th>
                    <th className="num-col">{t.activity.colLatency}</th>
                    <th className="num-col">{t.activity.colCost}</th>
                  </tr>
                </thead>
                <tbody>
                  {filteredRecords.map((rec) => {
                    const overheadText = formatOverheadUs(rec.overheadUs);
                    const isExpanded = expandedTraceId === rec.id;
                    const provIcon = canonicalizeProvider(
                      rec.model.includes('/')
                        ? rec.model.split('/')[0]
                        : rec.provider || rec.model,
                    );
                    const promptRatio =
                      rec.totalTokens > 0
                        ? Math.round((rec.promptTokens / rec.totalTokens) * 100)
                        : 50;

                    return (
                      <Fragment key={rec.id}>
                        <tr
                          className={isExpanded ? 'is-clickable is-expanded' : 'is-clickable'}
                          onClick={() =>
                            setExpandedTraceId((prev) => (prev === rec.id ? null : rec.id))
                          }
                        >
                          <td>
                            <span className="inline-icon-label">
                              {isExpanded ? (
                                <ChevronDown size={13} strokeWidth={1.75} aria-hidden="true" />
                              ) : (
                                <ChevronRight size={13} strokeWidth={1.75} aria-hidden="true" />
                              )}
                              <span
                                className={
                                  rec.status >= 400
                                    ? 'health-dot health-dot--err'
                                    : 'health-dot health-dot--ok'
                                }
                              />
                              <span className="mono">{rec.status}</span>
                            </span>
                          </td>
                          <td className="mono">{formatTimestamp(rec.timestamp)}</td>
                          <td className="mono">
                            <span className="inline-icon-label">
                              <ProviderIcon provider={provIcon} size={14} />
                              <span>{rec.model}</span>
                              {rec.source === 'session' && (
                                <span className="tag tag--accent">{t.activity.sessionBadge}</span>
                              )}
                            </span>
                          </td>
                          <td className="mono">
                            {rec.region && rec.region !== rec.provider
                              ? `${rec.provider}/${rec.region}`
                              : rec.provider}
                          </td>
                          <td className="num-col">
                            {rec.totalTokens > 0
                              ? `${formatNumber(rec.promptTokens)} / ${formatNumber(rec.completionTokens)}`
                              : '—'}
                          </td>
                          <td className="num-col">
                            {formatLatencyMs(rec.latencyMs)}
                            {overheadText ? ` · ${overheadText}` : ''}
                          </td>
                          <td className="num-col">{formatCostUsd(rec.costUsd)}</td>
                        </tr>

                        {isExpanded && (
                          <tr className="trace-detail-row">
                            <td colSpan={7}>
                              <div className="trace-detail-grid">
                                <div>
                                  <div className="metric-pair__label">{t.activity.traceId}</div>
                                  <div className="metric-pair__value mono">{rec.id}</div>
                                </div>
                                <div>
                                  <div className="metric-pair__label">
                                    {t.activity.traceTimestamp}
                                  </div>
                                  <div className="metric-pair__value mono">
                                    {formatFullTimestamp(rec.timestamp)}
                                  </div>
                                </div>
                                <div>
                                  <div className="metric-pair__label">
                                    {t.activity.traceGatewayOverhead}
                                  </div>
                                  <div className="metric-pair__value mono">
                                    {overheadText || '—'}
                                  </div>
                                </div>
                                <div>
                                  <div className="metric-pair__label">{t.activity.traceCache}</div>
                                  <div className="metric-pair__value mono">
                                    {rec.cache || 'BYPASS'}
                                  </div>
                                </div>
                                {rec.totalTokens > 0 && (
                                  <div className="trace-token-split">
                                    <div className="metric-pair__label">
                                      {t.activity.tracePromptTokens} ({formatNumber(rec.promptTokens)}) ·{' '}
                                      {t.activity.traceCompletionTokens} (
                                      {formatNumber(rec.completionTokens)})
                                    </div>
                                    <div className="trace-split-bar" aria-hidden="true">
                                      <div
                                        className="trace-split-bar__in"
                                        style={{ width: `${promptRatio}%` }}
                                      />
                                      <div
                                        className="trace-split-bar__out"
                                        style={{ width: `${100 - promptRatio}%` }}
                                      />
                                    </div>
                                  </div>
                                )}
                              </div>
                            </td>
                          </tr>
                        )}
                      </Fragment>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </section>
        </>
      )}
    </div>
  );
}
