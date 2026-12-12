import { Fragment, useCallback, useEffect, useState } from 'react';
import {
  ChevronDown,
  ChevronRight,
  Database,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
} from 'lucide-react';
import type { TranslationStrings } from '../../i18n';
import type { ApiClientContext } from '../../lib/api';
import {
  type AuditLogEntry,
  type AuditVerifyResponse,
  type SpendAggregateResponse,
  type SpendGroupBy,
  type SpendLogEntry,
  fetchAuditLogs,
  fetchSpendAggregate,
  fetchSpendLogs,
  verifyAuditChain,
} from '../../lib/adminApi';
import { hasPermission } from '../../lib/auth';
import {
  formatCompactNumber,
  formatCostUsd,
  formatFullTimestamp,
  formatLatencyMs,
  formatNumber,
  formatTimestamp,
} from '../../lib/format';
import type { AuthUser } from '../../types';

interface GovernancePanelProps {
  apiCtx: ApiClientContext;
  authUser: AuthUser | null;
  t: TranslationStrings;
}

const GROUP_BY_OPTIONS: SpendGroupBy[] = ['day', 'model', 'provider', 'team', 'org', 'key'];

function prettyJson(raw?: string): string {
  if (!raw || !raw.trim()) return '';
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

function shortHash(hash?: string): string {
  if (!hash) return '-';
  if (hash.length <= 16) return hash;
  return `${hash.slice(0, 10)}…${hash.slice(-6)}`;
}

export function GovernancePanel({ apiCtx, authUser, t }: GovernancePanelProps) {
  const canReadSpend = hasPermission(authUser, 'spend:read');
  const canReadAudit = hasPermission(authUser, 'audit:read');

  // Spend state
  const [groupBy, setGroupBy] = useState<SpendGroupBy>('model');
  const [spendProvider, setSpendProvider] = useState('');
  const [spendModel, setSpendModel] = useState('');
  const [spendAgg, setSpendAgg] = useState<SpendAggregateResponse | null>(null);
  const [spendLogs, setSpendLogs] = useState<SpendLogEntry[]>([]);
  const [spendTotal, setSpendTotal] = useState(0);
  const [spendDurable, setSpendDurable] = useState(true);
  const [spendLoading, setSpendLoading] = useState(false);
  const [spendError, setSpendError] = useState<string | null>(null);

  // Audit state
  const [auditCategory, setAuditCategory] = useState('');
  const [auditAction, setAuditAction] = useState('');
  const [auditResult, setAuditResult] = useState('');
  const [auditLogs, setAuditLogs] = useState<AuditLogEntry[]>([]);
  const [auditTotal, setAuditTotal] = useState(0);
  const [auditDurable, setAuditDurable] = useState(true);
  const [auditLoading, setAuditLoading] = useState(false);
  const [auditError, setAuditError] = useState<string | null>(null);
  const [expandedAuditId, setExpandedAuditId] = useState<string | null>(null);

  const [verifying, setVerifying] = useState(false);
  const [verifyRes, setVerifyRes] = useState<AuditVerifyResponse | null>(null);

  const loadSpend = useCallback(async () => {
    if (!canReadSpend) return;
    setSpendLoading(true);
    setSpendError(null);
    try {
      const filters = {
        provider: spendProvider.trim() || undefined,
        model: spendModel.trim() || undefined,
        limit: 50,
      };
      const [aggRes, logsRes] = await Promise.all([
        fetchSpendAggregate(apiCtx, groupBy, filters),
        fetchSpendLogs(apiCtx, filters),
      ]);
      setSpendAgg(aggRes);
      setSpendLogs(logsRes.data || []);
      setSpendTotal(logsRes.total ?? logsRes.data.length);
      setSpendDurable(aggRes.durable && logsRes.durable);
    } catch (err) {
      setSpendError(err instanceof Error ? err.message : 'Failed to load spend telemetry');
    } finally {
      setSpendLoading(false);
    }
  }, [apiCtx, canReadSpend, groupBy, spendProvider, spendModel]);

  const loadAudit = useCallback(async () => {
    if (!canReadAudit) return;
    setAuditLoading(true);
    setAuditError(null);
    try {
      const res = await fetchAuditLogs(apiCtx, {
        category: auditCategory.trim() || undefined,
        action: auditAction.trim() || undefined,
        result: auditResult || undefined,
        limit: 50,
      });
      setAuditLogs(res.data || []);
      setAuditTotal(res.total ?? res.data.length);
      setAuditDurable(res.durable);
    } catch (err) {
      setAuditError(err instanceof Error ? err.message : 'Failed to load audit logs');
    } finally {
      setAuditLoading(false);
    }
  }, [apiCtx, canReadAudit, auditCategory, auditAction, auditResult]);

  useEffect(() => {
    void loadSpend();
  }, [loadSpend]);

  useEffect(() => {
    void loadAudit();
  }, [loadAudit]);

  const handleVerifyChain = async () => {
    setVerifying(true);
    setAuditError(null);
    try {
      const res = await verifyAuditChain(apiCtx);
      setVerifyRes(res);
    } catch (err) {
      setAuditError(err instanceof Error ? err.message : 'Failed to verify hash chain');
    } finally {
      setVerifying(false);
    }
  };

  const groupLabels: Record<SpendGroupBy, string> = {
    day: t.admin.governance.groupDay,
    model: t.admin.governance.groupModel,
    provider: t.admin.governance.groupProvider,
    team: t.admin.governance.groupTeam,
    org: t.admin.governance.groupOrg,
    key: t.admin.governance.groupKey,
    user: 'User',
  };

  const buckets = spendAgg?.buckets || [];
  const maxBucketCost = Math.max(
    ...buckets.map((b) => b.cost_usd),
    0.000001,
  );
  const maxBucketReqs = Math.max(
    ...buckets.map((b) => b.request_count),
    1,
  );
  const useCostScale = buckets.some((b) => b.cost_usd > 0);
  const cacheHitPct =
    spendAgg && spendAgg.total_requests > 0
      ? ((spendAgg.cache_hits / spendAgg.total_requests) * 100).toFixed(1)
      : '0.0';

  return (
    <div className="admin-panel admin-stack-lg">
      {/* 1. Durable Spend Rollup & Logs */}
      {canReadSpend && (
        <section className="subsection">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title">{t.admin.governance.spendTitle}</h2>
              <p className="params-hint">{t.admin.governance.spendSubtitle}</p>
            </div>
            <button
              type="button"
              className="btn btn--sm"
              disabled={spendLoading}
              onClick={() => void loadSpend()}
            >
              <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.refresh}</span>
            </button>
          </div>

          {!spendDurable && (
            <div className="admin-info-banner mb-sm" role="status">
              <Database size={15} strokeWidth={1.75} aria-hidden="true" />
              <span className="params-hint">{t.admin.governance.inMemoryFallback}</span>
            </div>
          )}

          {spendError && <div className="msg-error mb-sm">{spendError}</div>}

          <div className="admin-toolbar">
            <div className="segmented" role="group" aria-label={t.admin.governance.groupByLabel}>
              {GROUP_BY_OPTIONS.map((opt) => (
                <button
                  key={opt}
                  type="button"
                  className={
                    groupBy === opt ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
                  }
                  onClick={() => setGroupBy(opt)}
                >
                  {groupLabels[opt]}
                </button>
              ))}
            </div>

            <div className="admin-toolbar__filters">
              <input
                type="text"
                className="input trace-search-input admin-inline-input"
                placeholder={t.admin.governance.filterProviderPlaceholder}
                value={spendProvider}
                onChange={(e) => setSpendProvider(e.target.value)}
                aria-label={t.admin.governance.filterProviderPlaceholder}
              />
              <input
                type="text"
                className="input trace-search-input admin-inline-input"
                placeholder={t.admin.governance.filterModelPlaceholder}
                value={spendModel}
                onChange={(e) => setSpendModel(e.target.value)}
                aria-label={t.admin.governance.filterModelPlaceholder}
              />
            </div>
          </div>

          <div className="stat-strip stat-strip--5" role="region" aria-label="Spend KPIs">
            <div className="stat-cell">
              <div className="stat-cell__label">{t.admin.governance.statRequests}</div>
              <div className="stat-cell__value">
                {formatNumber(spendAgg?.total_requests ?? 0)}
              </div>
            </div>
            <div className="stat-cell">
              <div className="stat-cell__label">{t.admin.governance.statSpend}</div>
              <div className="stat-cell__value">
                {formatCostUsd(spendAgg?.total_cost_usd ?? 0)}
              </div>
            </div>
            <div className="stat-cell">
              <div className="stat-cell__label">{t.admin.governance.statTokens}</div>
              <div className="stat-cell__value">
                {formatCompactNumber(spendAgg?.total_tokens ?? 0)}
              </div>
            </div>
            <div className="stat-cell">
              <div className="stat-cell__label">{t.admin.governance.statCacheHit}</div>
              <div className="stat-cell__value">{cacheHitPct}%</div>
            </div>
            <div className="stat-cell">
              <div className="stat-cell__label">{t.admin.governance.statAvgLatency}</div>
              <div className="stat-cell__value">
                {formatLatencyMs(spendAgg?.avg_latency_ms ?? null)}
              </div>
            </div>
          </div>

          {/* Horizontal Bar Breakdown */}
          {buckets.length > 0 && (
            <div className="analytics-card mb-sm">
              <div className="analytics-card__head">
                <h3 className="analytics-card__title">
                  {t.admin.governance.breakdownTitle} ({groupLabels[groupBy]})
                </h3>
                <span className="mono analytics-card__sub">
                  {buckets.length} groups
                </span>
              </div>
              <div className="admin-hbar-list">
                {buckets.slice(0, 12).map((b, idx) => {
                  const pct = useCostScale
                    ? Math.max(2, Math.round((b.cost_usd / maxBucketCost) * 100))
                    : Math.max(2, Math.round((b.request_count / maxBucketReqs) * 100));
                  const seriesClass = `chart-series-${(idx % 5) + 1}`;
                  return (
                    <div key={b.group_key} className="admin-hbar-row">
                      <div className="admin-hbar-row__head">
                        <span className="mono admin-hbar-row__label">{b.group_key}</span>
                        <span className="mono admin-hbar-row__stats">
                          <strong>{formatCostUsd(b.cost_usd)}</strong>
                          <span>·</span>
                          <span>{formatNumber(b.request_count)} req</span>
                          <span>·</span>
                          <span>{formatCompactNumber(b.total_tokens)} tok</span>
                          <span>·</span>
                          <span>{formatLatencyMs(b.avg_latency_ms)}</span>
                        </span>
                      </div>
                      <div className="prov-bar-track">
                        <div
                          className={`prov-bar-fill ${seriesClass}`}
                          style={{ width: `${pct}%` }}
                        />
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          {/* Spend Log Table */}
          <div className="subsection__head">
            <h3 className="subsection__title">
              {t.admin.governance.logsTitle}{' '}
              <span className="mono admin-tab-count">({formatNumber(spendTotal)})</span>
            </h3>
          </div>

          {spendLogs.length === 0 ? (
            <div className="empty-state">
              <p className="empty-state__hint">
                {spendLoading ? t.admin.loading : t.admin.governance.emptySpend}
              </p>
            </div>
          ) : (
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.admin.governance.colTime}</th>
                    <th>{t.admin.governance.colModel}</th>
                    <th>{t.admin.governance.colProvider}</th>
                    <th>{t.admin.governance.colScope}</th>
                    <th className="num-col">{t.admin.governance.colTokens}</th>
                    <th className="num-col">{t.admin.governance.colCost}</th>
                    <th className="num-col">{t.admin.governance.colLatency}</th>
                    <th>{t.admin.governance.colStatus}</th>
                  </tr>
                </thead>
                <tbody>
                  {spendLogs.map((row) => (
                    <tr key={row.id}>
                      <td className="mono admin-cell-muted" title={formatFullTimestamp(row.timestamp)}>
                        {formatTimestamp(row.timestamp)}
                      </td>
                      <td className="mono">{row.model}</td>
                      <td>
                        <span className="tag">{row.provider}</span>
                        {row.region && row.region !== row.provider && (
                          <span className="mono admin-cell-muted"> / {row.region}</span>
                        )}
                      </td>
                      <td>
                        <div className="cap-list">
                          {row.org_id && <span className="tag">{row.org_id}</span>}
                          {row.team_id && <span className="tag tag--accent">{row.team_id}</span>}
                          {row.key_name || row.key_id ? (
                            <span className="tag">{row.key_name || row.key_id}</span>
                          ) : null}
                          {!row.org_id && !row.team_id && !row.key_name && !row.key_id && (
                            <span className="params-hint">-</span>
                          )}
                        </div>
                      </td>
                      <td className="num-col">
                        {formatCompactNumber(row.total_tokens)}
                      </td>
                      <td className="num-col">{formatCostUsd(row.cost_usd)}</td>
                      <td className="num-col">{formatLatencyMs(row.latency_ms)}</td>
                      <td>
                        <div className="cap-list">
                          <span className={row.status_code >= 400 ? 'tag tag--err' : 'tag tag--ok'}>
                            {row.status_code}
                          </span>
                          {row.cache_hit && <span className="tag tag--accent">HIT</span>}
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      )}

      {/* 2. Tamper-Evident Audit Logs */}
      {canReadAudit && (
        <section className="subsection">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title">{t.admin.governance.auditTitle}</h2>
              <p className="params-hint">{t.admin.governance.auditSubtitle}</p>
            </div>
            <div className="row-actions">
              <button
                type="button"
                className="btn btn--sm"
                disabled={auditLoading}
                onClick={() => void loadAudit()}
              >
                <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.admin.refresh}</span>
              </button>
              <button
                type="button"
                className="btn btn--sm btn--primary"
                disabled={verifying}
                onClick={() => void handleVerifyChain()}
              >
                <ShieldCheck size={14} strokeWidth={1.75} aria-hidden="true" />
                <span>
                  {verifying
                    ? t.admin.governance.verifyingChain
                    : t.admin.governance.verifyChainButton}
                </span>
              </button>
            </div>
          </div>

          {!auditDurable && (
            <div className="admin-info-banner admin-info-banner--warn mb-sm" role="status">
              <Database size={15} strokeWidth={1.75} aria-hidden="true" />
              <span className="params-hint">{t.admin.governance.chainNotDurable}</span>
            </div>
          )}

          {auditError && <div className="msg-error mb-sm">{auditError}</div>}

          {verifyRes && (
            <div
              className={
                !verifyRes.durable
                  ? 'admin-info-banner mb-sm'
                  : verifyRes.valid
                    ? 'admin-info-banner admin-info-banner--ok mb-sm'
                    : 'admin-info-banner admin-info-banner--err mb-sm'
              }
              role="status"
              aria-live="polite"
            >
              {verifyRes.valid ? (
                <ShieldCheck size={18} strokeWidth={1.75} aria-hidden="true" />
              ) : (
                <ShieldAlert size={18} strokeWidth={1.75} aria-hidden="true" />
              )}
              <div className="admin-verify-details">
                <strong>
                  {!verifyRes.durable
                    ? t.admin.governance.chainNotDurable
                    : verifyRes.valid
                      ? t.admin.governance.chainVerified
                      : t.admin.governance.chainBroken}
                </strong>
                <div className="admin-verify-meta mono">
                  <span>
                    {t.admin.governance.entriesChecked}: {formatNumber(verifyRes.entries_checked)}
                  </span>
                  {verifyRes.last_hash && (
                    <span title={verifyRes.last_hash}>
                      {t.admin.governance.lastHash}: {shortHash(verifyRes.last_hash)}
                    </span>
                  )}
                  {!verifyRes.valid && (verifyRes.first_broken_seq || verifyRes.first_broken_id) && (
                    <span>
                      {t.admin.governance.brokenAt}: #{verifyRes.first_broken_seq ?? '?'}{' '}
                      {verifyRes.first_broken_id || ''} {verifyRes.reason ? `(${verifyRes.reason})` : ''}
                    </span>
                  )}
                </div>
              </div>
            </div>
          )}

          <div className="admin-toolbar">
            <div className="admin-toolbar__filters">
              <input
                type="text"
                className="input trace-search-input admin-inline-input"
                placeholder={t.admin.governance.filterCategory}
                value={auditCategory}
                onChange={(e) => setAuditCategory(e.target.value)}
                aria-label={t.admin.governance.filterCategory}
              />
              <input
                type="text"
                className="input trace-search-input admin-inline-input"
                placeholder={t.admin.governance.filterAction}
                value={auditAction}
                onChange={(e) => setAuditAction(e.target.value)}
                aria-label={t.admin.governance.filterAction}
              />
              <select
                className="select trace-select"
                value={auditResult}
                onChange={(e) => setAuditResult(e.target.value)}
                aria-label={t.admin.governance.filterResult}
              >
                <option value="">
                  {t.admin.governance.filterResult}: {t.admin.all}
                </option>
                <option value="success">success</option>
                <option value="error">error</option>
                <option value="denied">denied</option>
              </select>
            </div>
            <span className="mono params-hint">{formatNumber(auditTotal)} records</span>
          </div>

          {auditLogs.length === 0 ? (
            <div className="empty-state">
              <p className="empty-state__hint">
                {auditLoading ? t.admin.loading : t.admin.governance.emptyAudit}
              </p>
            </div>
          ) : (
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th aria-label="Expand" />
                    <th className="num-col">{t.admin.governance.colSeq}</th>
                    <th>{t.admin.governance.colTime}</th>
                    <th>{t.admin.governance.colEvent}</th>
                    <th>{t.admin.governance.colActor}</th>
                    <th>{t.admin.governance.colResource}</th>
                    <th>{t.admin.governance.colResult}</th>
                    <th>{t.admin.governance.colHash}</th>
                  </tr>
                </thead>
                <tbody>
                  {auditLogs.map((entry) => {
                    const isExpanded = expandedAuditId === entry.id;
                    const beforeFmt = prettyJson(entry.before_json);
                    const afterFmt = prettyJson(entry.after_json);
                    const detailsFmt = prettyJson(entry.details_json);

                    return (
                      <Fragment key={entry.id}>
                        <tr
                          className={isExpanded ? 'is-clickable is-expanded' : 'is-clickable'}
                          onClick={() =>
                            setExpandedAuditId((prev) => (prev === entry.id ? null : entry.id))
                          }
                        >
                          <td>
                            {isExpanded ? (
                              <ChevronDown size={14} strokeWidth={1.75} aria-hidden="true" />
                            ) : (
                              <ChevronRight size={14} strokeWidth={1.75} aria-hidden="true" />
                            )}
                          </td>
                          <td className="num-col">#{entry.seq}</td>
                          <td
                            className="mono admin-cell-muted"
                            title={formatFullTimestamp(entry.timestamp)}
                          >
                            {formatTimestamp(entry.timestamp)}
                          </td>
                          <td>
                            <div className="cap-list">
                              {entry.category && <span className="tag">{entry.category}</span>}
                              <span className="mono">
                                {entry.action || entry.event_type}
                              </span>
                            </div>
                          </td>
                          <td>
                            <div className="model-cell">
                              <span>{entry.actor_email || entry.actor_id || '-'}</span>
                              {entry.actor_role && (
                                <span className="model-cell__id">{entry.actor_role}</span>
                              )}
                            </div>
                          </td>
                          <td className="mono">
                            {entry.resource_type
                              ? `${entry.resource_type}${entry.resource_id ? `:${entry.resource_id}` : ''}`
                              : '-'}
                          </td>
                          <td>
                            <span
                              className={
                                entry.result === 'success'
                                  ? 'tag tag--ok'
                                  : entry.result === 'error' || entry.result === 'denied'
                                    ? 'tag tag--err'
                                    : 'tag'
                              }
                            >
                              {entry.result || 'recorded'}
                            </span>
                          </td>
                          <td className="mono admin-cell-muted" title={entry.entry_hash}>
                            {shortHash(entry.entry_hash)}
                          </td>
                        </tr>

                        {isExpanded && (
                          <tr className="trace-detail-row">
                            <td colSpan={8}>
                              <div className="audit-diff-wrap">
                                <div className="audit-hash-line mono">
                                  <span>
                                    <strong>{t.admin.governance.prevHash}:</strong>{' '}
                                    {entry.prev_hash || 'GENESIS'}
                                  </span>
                                  <span>
                                    <strong>{t.admin.governance.entryHash}:</strong>{' '}
                                    {entry.entry_hash || '-'}
                                  </span>
                                </div>
                                <div className="audit-json-grid">
                                  {beforeFmt && (
                                    <div className="audit-json-pane">
                                      <div className="metric-pair__label">
                                        {t.admin.governance.diffBefore}
                                      </div>
                                      <pre className="admin-code-pre mono">{beforeFmt}</pre>
                                    </div>
                                  )}
                                  {afterFmt && (
                                    <div className="audit-json-pane">
                                      <div className="metric-pair__label">
                                        {t.admin.governance.diffAfter}
                                      </div>
                                      <pre className="admin-code-pre mono">{afterFmt}</pre>
                                    </div>
                                  )}
                                  {detailsFmt && (
                                    <div className="audit-json-pane">
                                      <div className="metric-pair__label">
                                        {t.admin.governance.diffDetails}
                                      </div>
                                      <pre className="admin-code-pre mono">{detailsFmt}</pre>
                                    </div>
                                  )}
                                </div>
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
          )}
        </section>
      )}
    </div>
  );
}
