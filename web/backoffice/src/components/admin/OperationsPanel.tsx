import { useCallback, useEffect, useState } from 'react';
import {
  Check,
  CheckCircle2,
  Copy,
  ExternalLink,
  Eye,
  KeyRound,
  Plus,
  Power,
  RefreshCw,
  Shield,
  Sliders,
  ThermometerSnowflake,
  Trash2,
  X,
} from 'lucide-react';
import type { TranslationStrings } from '../../i18n';
import type { ApiClientContext } from '../../lib/api';
import {
  type CooldownSnapshot,
  type DiagnosticsSpoolListResponse,
  type DiagnosticsWireRecord,
  type OAuthDeviceSession,
  type OAuthPKCESession,
  type OAuthPoolStatus,
  type OAuthProviderType,
  type OAuthPublicAccount,
  type PayloadRule,
  type PayloadRulesResponse,
  type RemotePricingStatus,
  clearCooldowns,
  clearDiagnosticsSpool,
  completeOAuthLogin,
  deleteDiagnosticsRecord,
  deleteOAuthAccount,
  fetchCooldowns,
  fetchDiagnosticsRecord,
  fetchDiagnosticsSpool,
  fetchOAuthPoolStatus,
  fetchPayloadRules,
  fetchPricingStatus,
  formatBytes,
  formatRemainingTtl,
  listOAuthAccounts,
  pollOAuthDeviceLogin,
  refreshOAuthAccount,
  startOAuthDeviceLogin,
  startOAuthLogin,
  toggleOAuthAccount,
  triggerPricingSync,
} from '../../lib/adminApi';
import { hasPermission } from '../../lib/auth';
import { formatFullTimestamp, formatLatencyMs, formatNumber, formatTimestamp } from '../../lib/format';
import type { AuthUser } from '../../types';

interface OperationsPanelProps {
  apiCtx: ApiClientContext;
  authUser: AuthUser | null;
  t: TranslationStrings;
}

const OAUTH_PROVIDERS: OAuthProviderType[] = ['claude', 'codex', 'copilot', 'gemini'];

function formatOptionalTime(iso?: string): string {
  if (!iso || iso.startsWith('0001-01-01')) return '—';
  return formatFullTimestamp(iso);
}

function prettyPayloadBody(raw?: string): string {
  if (!raw || !raw.trim()) return '—';
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

interface FlattenedPayloadRule {
  id: string;
  phase: string;
  name: string;
  direction: string;
  matchers: string;
  targets: string;
}

function flattenPayloadRules(resp: PayloadRulesResponse | null): {
  counts: { default: number; override: number; replace: number; filter: number };
  items: FlattenedPayloadRule[];
} {
  const counts = { default: 0, override: 0, replace: 0, filter: 0 };
  const items: FlattenedPayloadRule[] = [];
  const cfg = resp?.config;
  if (!cfg) return { counts, items };

  const pushRule = (phase: string, rule: PayloadRule, idx: number) => {
    const p = (rule.type || phase || 'default').toLowerCase();
    if (p === 'default') counts.default += 1;
    else if (p === 'override') counts.override += 1;
    else if (p === 'replace') counts.replace += 1;
    else if (p === 'filter') counts.filter += 1;

    const matcherParts: string[] = [];
    if (rule.models?.length) matcherParts.push(`models: ${rule.models.join(', ')}`);
    if (rule.providers?.length) matcherParts.push(`providers: ${rule.providers.join(', ')}`);
    if (rule.protocols?.length) matcherParts.push(`protocols: ${rule.protocols.join(', ')}`);

    const targetParts: string[] = [];
    if (rule.params && Object.keys(rule.params).length > 0) {
      targetParts.push(Object.keys(rule.params).join(', '));
    }
    if (rule.path) targetParts.push(rule.path);
    if (rule.paths?.length) targetParts.push(...rule.paths);

    items.push({
      id: `${p}-${idx}-${rule.name || 'rule'}`,
      phase: p,
      name: rule.name || `${p}-rule-${idx + 1}`,
      direction: rule.direction || 'request',
      matchers: matcherParts.join(' · ') || '*',
      targets: targetParts.join(', ') || '—',
    });
  };

  cfg.default?.forEach((r, i) => pushRule('default', r, i));
  cfg.override?.forEach((r, i) => pushRule('override', r, i));
  cfg.replace?.forEach((r, i) => pushRule('replace', r, i));
  cfg.filter?.forEach((r, i) => pushRule('filter', r, i));
  cfg.rules?.forEach((r, i) => pushRule(r.type || 'default', r, i));

  return { counts, items };
}

export function OperationsPanel({ apiCtx, authUser, t }: OperationsPanelProps) {
  const canReadProviders = hasPermission(authUser, 'providers:read');
  const canConfigReload = hasPermission(authUser, 'config:reload');
  const canReadDiagnostics = hasPermission(authUser, 'diagnostics:read');
  const canManageOAuth = hasPermission(authUser, 'oauth:manage');

  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

  // Remote Pricing Sync
  const [pricing, setPricing] = useState<RemotePricingStatus | null>(null);
  const [syncingPricing, setSyncingPricing] = useState(false);

  // Active Cooldowns
  const [cooldowns, setCooldowns] = useState<CooldownSnapshot[]>([]);
  const [clearingCooldown, setClearingCooldown] = useState(false);

  // Payload Rules
  const [payloadRules, setPayloadRules] = useState<PayloadRulesResponse | null>(null);

  // Diagnostics Wire Spool
  const [spool, setSpool] = useState<DiagnosticsSpoolListResponse | null>(null);
  const [spoolStatusFilter, setSpoolStatusFilter] = useState<string>('');
  const [inspectedWire, setInspectedWire] = useState<DiagnosticsWireRecord | null>(null);
  const [inspectLoading, setInspectLoading] = useState(false);
  const [confirmClearSpool, setConfirmClearSpool] = useState(false);

  // Consumer OAuth Pool
  const [oauthStatus, setOauthStatus] = useState<OAuthPoolStatus | null>(null);
  const [oauthAccounts, setOauthAccounts] = useState<OAuthPublicAccount[]>([]);
  const [oauthBusyId, setOauthBusyId] = useState<string | null>(null);
  const [confirmRemoveAcct, setConfirmRemoveAcct] = useState<OAuthPublicAccount | null>(null);

  // OAuth Add Account Modal
  const [oauthModalOpen, setOauthModalOpen] = useState(false);
  const [oauthFlow, setOauthFlow] = useState<'pkce' | 'device'>('pkce');
  const [oauthProvider, setOauthProvider] = useState<OAuthProviderType>('claude');
  const [oauthLabel, setOauthLabel] = useState('');
  const [oauthProxy, setOauthProxy] = useState('');
  const [pkceSession, setPkceSession] = useState<OAuthPKCESession | null>(null);
  const [callbackInput, setCallbackInput] = useState('');
  const [deviceSession, setDeviceSession] = useState<OAuthDeviceSession | null>(null);
  const [oauthModalMsg, setOauthModalMsg] = useState<string | null>(null);
  const [oauthModalErr, setOauthModalErr] = useState<string | null>(null);
  const [oauthModalBusy, setOauthModalBusy] = useState(false);
  const [copiedUserCode, setCopiedUserCode] = useState(false);

  const loadAll = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const statusNum = spoolStatusFilter ? Number(spoolStatusFilter) : undefined;
      const [priceRes, cdRes, rulesRes, spoolRes, oauthStatusRes] = await Promise.allSettled([
        canReadProviders ? fetchPricingStatus(apiCtx) : Promise.resolve(null),
        canReadProviders ? fetchCooldowns(apiCtx) : Promise.resolve(null),
        canReadProviders ? fetchPayloadRules(apiCtx) : Promise.resolve(null),
        canReadDiagnostics ? fetchDiagnosticsSpool(apiCtx, 50, statusNum) : Promise.resolve(null),
        canManageOAuth ? fetchOAuthPoolStatus(apiCtx) : Promise.resolve(null),
      ]);

      if (priceRes.status === 'fulfilled' && priceRes.value) setPricing(priceRes.value);
      if (cdRes.status === 'fulfilled' && cdRes.value) setCooldowns(cdRes.value.cooldowns || []);
      if (rulesRes.status === 'fulfilled' && rulesRes.value) setPayloadRules(rulesRes.value);
      if (spoolRes.status === 'fulfilled' && spoolRes.value) setSpool(spoolRes.value);

      if (oauthStatusRes.status === 'fulfilled' && oauthStatusRes.value) {
        setOauthStatus(oauthStatusRes.value);
        if (oauthStatusRes.value.enabled) {
          try {
            const accts = await listOAuthAccounts(apiCtx);
            setOauthAccounts(accts.accounts || []);
          } catch {
            setOauthAccounts([]);
          }
        } else {
          setOauthAccounts([]);
        }
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load operations status');
    } finally {
      setLoading(false);
    }
  }, [apiCtx, canReadProviders, canReadDiagnostics, canManageOAuth, spoolStatusFilter]);

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      setInspectedWire(null);
      setConfirmClearSpool(false);
      setConfirmRemoveAcct(null);
      setOauthModalOpen(false);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  const handleSyncPricing = async () => {
    setSyncingPricing(true);
    setError(null);
    try {
      const updated = await triggerPricingSync(apiCtx);
      setPricing(updated);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Remote pricing sync failed');
      try {
        const refreshed = await fetchPricingStatus(apiCtx);
        setPricing(refreshed);
      } catch {
        // ignore follow-up error
      }
    } finally {
      setSyncingPricing(false);
    }
  };

  const handleClearCooldowns = async (filter?: {
    provider?: string;
    region?: string;
    model?: string;
  }) => {
    setClearingCooldown(true);
    setError(null);
    try {
      await clearCooldowns(apiCtx, filter);
      const next = await fetchCooldowns(apiCtx);
      setCooldowns(next.cooldowns || []);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to clear cooldowns');
    } finally {
      setClearingCooldown(false);
    }
  };

  const handleInspectWire = async (requestId: string) => {
    setInspectLoading(true);
    setError(null);
    try {
      const rec = await fetchDiagnosticsRecord(apiCtx, requestId);
      setInspectedWire(rec);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to read wire capture record');
    } finally {
      setInspectLoading(false);
    }
  };

  const handleDeleteWireRecord = async (requestId: string) => {
    setError(null);
    try {
      await deleteDiagnosticsRecord(apiCtx, requestId);
      if (inspectedWire?.request_id === requestId) {
        setInspectedWire(null);
      }
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to delete wire capture record');
    }
  };

  const handleClearSpool = async () => {
    setError(null);
    try {
      await clearDiagnosticsSpool(apiCtx);
      setConfirmClearSpool(false);
      setInspectedWire(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to clear spool');
    }
  };

  const openOAuthAddModal = () => {
    setOauthFlow('pkce');
    setOauthProvider('claude');
    setOauthLabel('');
    setOauthProxy('');
    setPkceSession(null);
    setCallbackInput('');
    setDeviceSession(null);
    setOauthModalMsg(null);
    setOauthModalErr(null);
    setCopiedUserCode(false);
    setOauthModalOpen(true);
  };

  const handleStartOAuth = async () => {
    setOauthModalBusy(true);
    setOauthModalErr(null);
    setOauthModalMsg(null);
    try {
      const opts = {
        label: oauthLabel.trim() || undefined,
        proxy_url: oauthProxy.trim() || undefined,
      };
      if (oauthFlow === 'pkce') {
        const sess = await startOAuthLogin(apiCtx, oauthProvider, opts);
        setPkceSession(sess);
        setDeviceSession(null);
      } else {
        const sess = await startOAuthDeviceLogin(apiCtx, oauthProvider, opts);
        setDeviceSession(sess);
        setPkceSession(null);
      }
    } catch (err) {
      setOauthModalErr(err instanceof Error ? err.message : 'Failed to start OAuth login');
    } finally {
      setOauthModalBusy(false);
    }
  };

  const handleCompletePkce = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!pkceSession || !callbackInput.trim()) return;
    setOauthModalBusy(true);
    setOauthModalErr(null);
    try {
      const res = await completeOAuthLogin(apiCtx, {
        session_id: pkceSession.session_id,
        code: callbackInput.trim(),
        state: pkceSession.state,
      });
      if (res.status === 'completed') {
        setOauthModalMsg(t.admin.ops.oauthCompletedMsg);
        setPkceSession(null);
        setCallbackInput('');
        await loadAll();
      }
    } catch (err) {
      setOauthModalErr(err instanceof Error ? err.message : 'Failed to complete login');
    } finally {
      setOauthModalBusy(false);
    }
  };

  const handlePollDevice = async () => {
    if (!deviceSession) return;
    setOauthModalBusy(true);
    setOauthModalErr(null);
    setOauthModalMsg(null);
    try {
      const res = await pollOAuthDeviceLogin(apiCtx, oauthProvider, deviceSession.session_id);
      if (res.status === 'completed') {
        setOauthModalMsg(t.admin.ops.oauthCompletedMsg);
        setDeviceSession(null);
        await loadAll();
      } else {
        setOauthModalMsg(t.admin.ops.oauthPendingMsg);
      }
    } catch (err) {
      setOauthModalErr(err instanceof Error ? err.message : 'Device poll failed');
    } finally {
      setOauthModalBusy(false);
    }
  };

  const handleRefreshAccount = async (id: string) => {
    setOauthBusyId(id);
    setError(null);
    try {
      await refreshOAuthAccount(apiCtx, id);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to refresh OAuth account');
    } finally {
      setOauthBusyId(null);
    }
  };

  const handleToggleAccount = async (acct: OAuthPublicAccount) => {
    setOauthBusyId(acct.id);
    setError(null);
    try {
      await toggleOAuthAccount(apiCtx, acct.id, { enabled: !acct.enabled });
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update OAuth account');
    } finally {
      setOauthBusyId(null);
    }
  };

  const handleRemoveAccount = async () => {
    if (!confirmRemoveAcct) return;
    setOauthBusyId(confirmRemoveAcct.id);
    setError(null);
    try {
      await deleteOAuthAccount(apiCtx, confirmRemoveAcct.id);
      setConfirmRemoveAcct(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to remove OAuth account');
    } finally {
      setOauthBusyId(null);
    }
  };

  const { counts: phaseCounts, items: flatRules } = flattenPayloadRules(payloadRules);

  const oauthStatusBadge = (status: string) => {
    if (status === 'active') return 'tag tag--ok';
    if (status === 'cooling_down' || status === 'expired') return 'tag tag--warn';
    if (status === 'error') return 'tag tag--err';
    return 'tag';
  };

  return (
    <div className="admin-panel admin-stack-lg">
      {error && <div className="msg-error">{error}</div>}

      {/* 1. Remote Pricing Sync */}
      {canReadProviders && (
        <section className="admin-ops-card">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title">{t.admin.ops.pricingTitle}</h2>
              <p className="params-hint">{t.admin.ops.pricingSubtitle}</p>
            </div>
            <div className="row-actions">
              <span className={pricing?.enabled ? 'tag tag--ok' : 'tag'}>
                {pricing?.enabled ? t.admin.enabled : t.admin.disabled}
              </span>
              {canConfigReload && pricing?.enabled && (
                <button
                  type="button"
                  className="btn btn--sm btn--primary"
                  disabled={syncingPricing}
                  onClick={() => void handleSyncPricing()}
                >
                  <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
                  <span>{syncingPricing ? t.admin.ops.syncing : t.admin.ops.syncNow}</span>
                </button>
              )}
            </div>
          </div>

          {!pricing?.enabled ? (
            <p className="params-hint">{t.admin.ops.pricingDisabled}</p>
          ) : (
            <>
              <div className="stat-strip" role="region" aria-label={t.admin.ops.pricingTitle}>
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.pricingModels}</div>
                  <div className="stat-cell__value">{formatNumber(pricing.model_count)}</div>
                </div>
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.pricingCatalogModels}</div>
                  <div className="stat-cell__value">{formatNumber(pricing.catalog_model_count)}</div>
                </div>
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.pricingEtag}</div>
                  <div className="stat-cell__value stat-cell__value--mono mono" title={pricing.etag}>
                    {pricing.etag || '—'}
                  </div>
                </div>
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.pricingLastSync}</div>
                  <div className="stat-cell__value stat-cell__value--mono mono">
                    {formatOptionalTime(pricing.last_sync_time)}
                  </div>
                  <div className="stat-cell__sub">
                    {t.admin.ops.pricingSyncCount}: {formatNumber(pricing.sync_count)}
                  </div>
                </div>
              </div>
              {pricing.last_error && <div className="msg-error">{pricing.last_error}</div>}
            </>
          )}
        </section>
      )}

      {/* 2. Active Cooldowns */}
      {canReadProviders && (
        <section className="admin-ops-card">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title inline-icon-label">
                <ThermometerSnowflake size={15} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.admin.ops.cooldownsTitle}</span>
                <span className="tag">{cooldowns.length}</span>
              </h2>
              <p className="params-hint">{t.admin.ops.cooldownsSubtitle}</p>
            </div>
            <div className="row-actions">
              <button
                type="button"
                className="btn btn--sm"
                disabled={loading}
                onClick={() => void loadAll()}
              >
                <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.admin.refresh}</span>
              </button>
              {canConfigReload && cooldowns.length > 0 && (
                <button
                  type="button"
                  className="btn btn--sm btn--danger"
                  disabled={clearingCooldown}
                  onClick={() => void handleClearCooldowns()}
                >
                  {t.admin.ops.clearAllCooldowns}
                </button>
              )}
            </div>
          </div>

          {cooldowns.length === 0 ? (
            <p className="params-hint">{t.admin.ops.emptyCooldowns}</p>
          ) : (
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.admin.ops.colScope}</th>
                    <th>{t.admin.ops.colProvider}</th>
                    <th>{t.admin.ops.colTarget}</th>
                    <th className="num-col">{t.admin.ops.colRemaining}</th>
                    <th className="num-col">{t.admin.ops.colFailures}</th>
                    <th>{t.admin.ops.colReason}</th>
                    {canConfigReload && <th aria-label="Actions" />}
                  </tr>
                </thead>
                <tbody>
                  {cooldowns.map((cd, i) => (
                    <tr key={`${cd.scope}-${cd.provider}-${cd.region}-${cd.model || cd.account_id}-${i}`}>
                      <td>
                        <span className={cd.scope === 'account' ? 'tag tag--warn' : 'tag tag--accent'}>
                          {cd.scope}
                        </span>
                      </td>
                      <td className="mono">
                        {cd.provider}
                        {cd.region ? ` / ${cd.region}` : ''}
                      </td>
                      <td className="mono">{cd.model || cd.account_id || '*'}</td>
                      <td className="num-col">{formatRemainingTtl(cd.remaining, cd.until)}</td>
                      <td className="num-col">{cd.consecutive_failures}</td>
                      <td>{cd.reason || '—'}</td>
                      {canConfigReload && (
                        <td>
                          <button
                            type="button"
                            className="btn btn--sm btn--ghost"
                            disabled={clearingCooldown}
                            onClick={() =>
                              void handleClearCooldowns({
                                provider: cd.provider,
                                region: cd.region,
                                model: cd.model,
                              })
                            }
                          >
                            {t.admin.ops.clearCooldown}
                          </button>
                        </td>
                      )}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      )}

      {/* 3. Payload Rules */}
      {canReadProviders && (
        <section className="admin-ops-card">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title inline-icon-label">
                <Sliders size={15} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.admin.ops.payloadTitle}</span>
              </h2>
              <p className="params-hint">{t.admin.ops.payloadSubtitle}</p>
            </div>
            <div className="cap-list">
              <span className={payloadRules?.enabled ? 'tag tag--ok' : 'tag'}>
                {t.admin.ops.payloadRuleCount}: {payloadRules?.rule_count ?? 0}
              </span>
              <span className="tag">{t.admin.ops.phaseDefault}: {phaseCounts.default}</span>
              <span className="tag">{t.admin.ops.phaseOverride}: {phaseCounts.override}</span>
              <span className="tag">{t.admin.ops.phaseReplace}: {phaseCounts.replace}</span>
              <span className="tag">{t.admin.ops.phaseFilter}: {phaseCounts.filter}</span>
            </div>
          </div>

          {flatRules.length === 0 ? (
            <p className="params-hint">{t.admin.ops.emptyPayloadRules}</p>
          ) : (
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{t.admin.ops.colRuleName}</th>
                    <th>{t.admin.ops.colRulePhase}</th>
                    <th>{t.admin.ops.colRuleDirection}</th>
                    <th>{t.admin.ops.colRuleMatchers}</th>
                    <th>{t.admin.ops.colRuleTargets}</th>
                  </tr>
                </thead>
                <tbody>
                  {flatRules.map((r) => (
                    <tr key={r.id}>
                      <td className="mono">{r.name}</td>
                      <td>
                        <span className="tag tag--accent">{r.phase}</span>
                      </td>
                      <td>
                        <span className="tag">{r.direction}</span>
                      </td>
                      <td className="mono admin-cell-muted">{r.matchers}</td>
                      <td className="mono">{r.targets}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      )}

      {/* 4. Diagnostics Error Wire Spool */}
      {canReadDiagnostics && (
        <section className="admin-ops-card">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title">{t.admin.ops.spoolTitle}</h2>
              <p className="params-hint">{t.admin.ops.spoolSubtitle}</p>
            </div>
            <div className="row-actions">
              {spool?.enabled && (
                <select
                  className="select trace-select"
                  value={spoolStatusFilter}
                  onChange={(e) => setSpoolStatusFilter(e.target.value)}
                  aria-label={t.admin.ops.spoolFilterStatus}
                >
                  <option value="">{t.admin.ops.spoolStatusAll}</option>
                  <option value="400">400</option>
                  <option value="401">401</option>
                  <option value="403">403</option>
                  <option value="429">429</option>
                  <option value="500">500</option>
                  <option value="502">502</option>
                  <option value="503">503</option>
                </select>
              )}
              {canConfigReload && spool?.enabled && spool.data.length > 0 && (
                <button
                  type="button"
                  className="btn btn--sm btn--danger"
                  onClick={() => setConfirmClearSpool(true)}
                >
                  {t.admin.ops.spoolClearAll}
                </button>
              )}
            </div>
          </div>

          {!spool?.enabled ? (
            <p className="params-hint">{t.admin.ops.spoolDisabled}</p>
          ) : (
            <>
              <div className="stat-strip stat-strip--3">
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.spoolEntries}</div>
                  <div className="stat-cell__value">
                    {formatNumber(spool.stats.entries)} / {formatNumber(spool.stats.max_entries)}
                  </div>
                </div>
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.spoolDiskUsage}</div>
                  <div className="stat-cell__value">
                    {formatBytes(spool.stats.disk_bytes)} / {formatBytes(spool.stats.max_disk_bytes)}
                  </div>
                </div>
                <div className="stat-cell">
                  <div className="stat-cell__label">{t.admin.ops.spoolMode}</div>
                  <div className="stat-cell__value stat-cell__value--mono">
                    {spool.stats.capture_all
                      ? t.admin.ops.spoolModeAll
                      : t.admin.ops.spoolModeErrors}
                  </div>
                </div>
              </div>

              {spool.data.length === 0 ? (
                <p className="params-hint">{t.admin.ops.emptySpool}</p>
              ) : (
                <div className="table-scroll">
                  <table className="spec-table">
                    <thead>
                      <tr>
                        <th>{t.admin.governance.colTime}</th>
                        <th>Request ID</th>
                        <th>Endpoint</th>
                        <th>{t.admin.governance.colProvider} / {t.admin.governance.colModel}</th>
                        <th>{t.admin.governance.colStatus}</th>
                        <th className="num-col">{t.admin.governance.colLatency}</th>
                        <th aria-label="Actions" />
                      </tr>
                    </thead>
                    <tbody>
                      {spool.data.map((item) => (
                        <tr
                          key={item.request_id}
                          className="is-clickable"
                          onClick={() => void handleInspectWire(item.request_id)}
                        >
                          <td className="mono admin-cell-muted">
                            {formatTimestamp(item.timestamp)}
                          </td>
                          <td className="mono">{item.request_id}</td>
                          <td className="mono">
                            <span className="tag">{item.method}</span> {item.path}
                          </td>
                          <td className="mono">
                            {item.provider || '—'}
                            {item.model ? ` / ${item.model}` : ''}
                          </td>
                          <td>
                            <span
                              className={item.status_code >= 400 ? 'tag tag--err' : 'tag tag--ok'}
                            >
                              {item.status_code}
                            </span>
                          </td>
                          <td className="num-col">{formatLatencyMs(item.latency_ms)}</td>
                          <td>
                            <div
                              className="row-actions"
                              onClick={(e) => e.stopPropagation()}
                            >
                              <button
                                type="button"
                                className="btn btn--ghost btn--icon-sm"
                                title={t.admin.ops.spoolInspect}
                                aria-label={t.admin.ops.spoolInspect}
                                disabled={inspectLoading}
                                onClick={() => void handleInspectWire(item.request_id)}
                              >
                                <Eye size={13} strokeWidth={1.75} aria-hidden="true" />
                              </button>
                              {canConfigReload && (
                                <button
                                  type="button"
                                  className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                                  title={t.admin.delete}
                                  aria-label={t.admin.delete}
                                  onClick={() => void handleDeleteWireRecord(item.request_id)}
                                >
                                  <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                                </button>
                              )}
                            </div>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </>
          )}
        </section>
      )}

      {/* 5. Consumer OAuth Pool (Opt-In) */}
      {canManageOAuth && (
        <section className="admin-ops-card">
          <div className="subsection__head">
            <div>
              <h2 className="subsection__title inline-icon-label">
                <Shield size={15} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.admin.ops.oauthTitle}</span>
              </h2>
              <p className="params-hint">{t.admin.ops.oauthSubtitle}</p>
            </div>
            <div className="row-actions">
              {!oauthStatus?.enabled ? (
                <span className="tag">{t.admin.ops.oauthDisabledBadge}</span>
              ) : (
                <button
                  type="button"
                  className="btn btn--sm btn--primary"
                  onClick={openOAuthAddModal}
                >
                  <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.admin.ops.oauthAddAccount}</span>
                </button>
              )}
            </div>
          </div>

          {!oauthStatus?.enabled ? (
            <div className="admin-info-banner">
              <KeyRound size={15} strokeWidth={1.75} aria-hidden="true" />
              <span className="params-hint">{t.admin.ops.oauthDisabledHint}</span>
            </div>
          ) : (
            <>
              <div className="oauth-provider-grid mb-sm">
                {OAUTH_PROVIDERS.map((prov) => {
                  const health = oauthStatus.providers?.[prov];
                  return (
                    <div key={prov} className="oauth-provider-card">
                      <div className="oauth-provider-card__top">
                        <strong className="mono">{prov}</strong>
                        <span className={health && health.active > 0 ? 'tag tag--ok' : 'tag'}>
                          {health?.active ?? 0} / {health?.total ?? 0} {t.admin.active}
                        </span>
                      </div>
                      <div className="oauth-provider-card__meta mono">
                        <span>cd: {health?.cooling_down ?? 0}</span>
                        <span>exp: {health?.expired ?? 0}</span>
                        <span>err: {health?.error ?? 0}</span>
                      </div>
                    </div>
                  );
                })}
              </div>

              {oauthAccounts.length === 0 ? (
                <p className="params-hint">{t.admin.ops.emptyOauthAccounts}</p>
              ) : (
                <div className="table-scroll">
                  <table className="spec-table">
                    <thead>
                      <tr>
                        <th>{t.admin.ops.colAccount}</th>
                        <th>{t.admin.ops.colProviderCol}</th>
                        <th>{t.admin.ops.colOauthStatus}</th>
                        <th className="num-col">{t.admin.ops.colPriority}</th>
                        <th>{t.admin.ops.colExpires}</th>
                        <th>{t.admin.ops.colRefreshed}</th>
                        <th>{t.admin.ops.colOauthActions}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {oauthAccounts.map((acct) => (
                        <tr key={acct.id}>
                          <td>
                            <div className="model-cell">
                              <span className="model-cell__name">
                                {acct.label || acct.email || acct.id}
                              </span>
                              <span className="model-cell__id">
                                {acct.email && acct.label ? `${acct.email} · ` : ''}
                                {acct.id}
                              </span>
                            </div>
                          </td>
                          <td>
                            <span className="tag tag--accent">{acct.provider}</span>
                          </td>
                          <td>
                            <span
                              className={oauthStatusBadge(acct.status)}
                              title={acct.last_error || undefined}
                            >
                              {acct.status}
                            </span>
                          </td>
                          <td className="num-col">
                            P{acct.priority} / W{acct.weight}
                          </td>
                          <td className="mono admin-cell-muted">
                            {formatOptionalTime(acct.expires_at)}
                          </td>
                          <td className="mono admin-cell-muted">
                            {formatOptionalTime(acct.last_refreshed_at)}
                          </td>
                          <td>
                            <div className="row-actions">
                              <button
                                type="button"
                                className="btn btn--ghost btn--icon-sm"
                                title={t.admin.ops.actionRefreshToken}
                                aria-label={t.admin.ops.actionRefreshToken}
                                disabled={oauthBusyId === acct.id}
                                onClick={() => void handleRefreshAccount(acct.id)}
                              >
                                <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
                              </button>
                              <button
                                type="button"
                                className="btn btn--ghost btn--icon-sm"
                                title={
                                  acct.enabled
                                    ? t.admin.ops.actionDisable
                                    : t.admin.ops.actionEnable
                                }
                                aria-label={
                                  acct.enabled
                                    ? t.admin.ops.actionDisable
                                    : t.admin.ops.actionEnable
                                }
                                disabled={oauthBusyId === acct.id}
                                onClick={() => void handleToggleAccount(acct)}
                              >
                                <Power size={13} strokeWidth={1.75} aria-hidden="true" />
                              </button>
                              <button
                                type="button"
                                className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                                title={t.admin.ops.actionRemove}
                                aria-label={t.admin.ops.actionRemove}
                                disabled={oauthBusyId === acct.id}
                                onClick={() => setConfirmRemoveAcct(acct)}
                              >
                                <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                              </button>
                            </div>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </>
          )}
        </section>
      )}

      {/* Diagnostics Wire Capture Detail Drawer */}
      {inspectedWire && (
        <div
          className="drawer-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setInspectedWire(null);
          }}
        >
          <div
            className="drawer-panel"
            role="dialog"
            aria-modal="true"
            aria-labelledby="wire-drawer-title"
          >
            <div className="drawer-panel__head">
              <div>
                <h3 id="wire-drawer-title" className="modal-dialog__title">
                  {t.admin.ops.spoolDrawerTitle}
                </h3>
                <p className="modal-dialog__subtitle mono">
                  {inspectedWire.method} {inspectedWire.path} · {inspectedWire.request_id}
                </p>
              </div>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setInspectedWire(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="drawer-panel__body">
              <div className="cap-list">
                <span className={inspectedWire.status_code >= 400 ? 'tag tag--err' : 'tag tag--ok'}>
                  HTTP {inspectedWire.status_code}
                </span>
                {inspectedWire.provider && <span className="tag">{inspectedWire.provider}</span>}
                {inspectedWire.model && <span className="tag tag--accent">{inspectedWire.model}</span>}
                <span className="tag">{formatLatencyMs(inspectedWire.latency_ms)}</span>
              </div>

              {inspectedWire.error && <div className="msg-error">{inspectedWire.error}</div>}
              {inspectedWire.truncated && (
                <div className="admin-info-banner admin-info-banner--warn">
                  <span className="params-hint">{t.admin.ops.spoolTruncated}</span>
                </div>
              )}

              <div>
                <div className="drawer-section-title">{t.admin.ops.spoolRequestHeaders}</div>
                <pre className="admin-code-pre mono">
                  {JSON.stringify(inspectedWire.request_headers || {}, null, 2)}
                </pre>
              </div>

              <div>
                <div className="drawer-section-title">{t.admin.ops.spoolRequestBody}</div>
                <pre className="admin-code-pre mono">
                  {prettyPayloadBody(inspectedWire.request_body)}
                </pre>
              </div>

              <div>
                <div className="drawer-section-title">{t.admin.ops.spoolResponseHeaders}</div>
                <pre className="admin-code-pre mono">
                  {JSON.stringify(inspectedWire.response_headers || {}, null, 2)}
                </pre>
              </div>

              <div>
                <div className="drawer-section-title">{t.admin.ops.spoolResponseBody}</div>
                <pre className="admin-code-pre mono">
                  {prettyPayloadBody(inspectedWire.response_body)}
                </pre>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* OAuth Add Account Modal (PKCE + Device Code) */}
      {oauthModalOpen && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setOauthModalOpen(false);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="oauth-add-title"
          >
            <div className="modal-dialog__head">
              <h3 id="oauth-add-title" className="modal-dialog__title">
                {t.admin.ops.oauthModalTitle}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setOauthModalOpen(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>

            <div className="modal-dialog__body">
              <div className="segmented" role="tablist">
                <button
                  type="button"
                  role="tab"
                  aria-selected={oauthFlow === 'pkce'}
                  className={
                    oauthFlow === 'pkce' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
                  }
                  onClick={() => {
                    setOauthFlow('pkce');
                    setDeviceSession(null);
                    setOauthModalErr(null);
                    setOauthModalMsg(null);
                  }}
                >
                  {t.admin.ops.oauthFlowPkce}
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={oauthFlow === 'device'}
                  className={
                    oauthFlow === 'device'
                      ? 'segmented__btn segmented__btn--active'
                      : 'segmented__btn'
                  }
                  onClick={() => {
                    setOauthFlow('device');
                    setPkceSession(null);
                    if (oauthProvider === 'claude' || oauthProvider === 'gemini') {
                      setOauthProvider('copilot');
                    }
                    setOauthModalErr(null);
                    setOauthModalMsg(null);
                  }}
                >
                  {t.admin.ops.oauthFlowDevice}
                </button>
              </div>

              {oauthModalErr && <div className="msg-error">{oauthModalErr}</div>}
              {oauthModalMsg && (
                <div className="admin-info-banner admin-info-banner--ok">
                  <CheckCircle2 size={15} strokeWidth={1.75} aria-hidden="true" />
                  <span>{oauthModalMsg}</span>
                </div>
              )}

              <div className="admin-form-grid">
                <div className="params-group">
                  <label htmlFor="oa-prov" className="params-label">
                    {t.admin.ops.oauthProviderLabel}
                  </label>
                  <select
                    id="oa-prov"
                    className="select"
                    value={oauthProvider}
                    onChange={(e) => {
                      setOauthProvider(e.target.value as OAuthProviderType);
                      setPkceSession(null);
                      setDeviceSession(null);
                    }}
                  >
                    {(oauthFlow === 'device'
                      ? (['copilot', 'codex'] as OAuthProviderType[])
                      : OAUTH_PROVIDERS
                    ).map((p) => (
                      <option key={p} value={p}>
                        {p}
                      </option>
                    ))}
                  </select>
                </div>
                <div className="params-group">
                  <label htmlFor="oa-label" className="params-label">
                    {t.admin.ops.oauthAccountLabel}
                  </label>
                  <input
                    id="oa-label"
                    type="text"
                    className="input"
                    value={oauthLabel}
                    onChange={(e) => setOauthLabel(e.target.value)}
                    placeholder={t.admin.ops.oauthAccountLabelPlaceholder}
                  />
                </div>
              </div>

              <div className="params-group">
                <label htmlFor="oa-proxy" className="params-label">
                  {t.admin.ops.oauthProxyUrl}
                </label>
                <input
                  id="oa-proxy"
                  type="url"
                  className="input mono"
                  value={oauthProxy}
                  onChange={(e) => setOauthProxy(e.target.value)}
                  placeholder="http://proxy.internal:8080"
                />
              </div>

              {!pkceSession && !deviceSession && (
                <div>
                  <button
                    type="button"
                    className="btn btn--primary"
                    disabled={oauthModalBusy}
                    onClick={() => void handleStartOAuth()}
                  >
                    {oauthFlow === 'pkce'
                      ? t.admin.ops.oauthStartPkce
                      : t.admin.ops.oauthStartDevice}
                  </button>
                </div>
              )}

              {/* PKCE Step 2 */}
              {pkceSession && (
                <form className="admin-oauth-step" onSubmit={(e) => void handleCompletePkce(e)}>
                  <p className="params-hint">{t.admin.ops.oauthAuthorizeStep}</p>
                  <div className="row-actions">
                    <a
                      href={pkceSession.authorize_url}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="btn btn--sm btn--primary"
                    >
                      <ExternalLink size={13} strokeWidth={1.75} aria-hidden="true" />
                      <span>{t.admin.ops.oauthOpenAuthorizeUrl}</span>
                    </a>
                  </div>
                  <div className="params-group">
                    <label htmlFor="oa-callback" className="params-label">
                      {t.admin.ops.oauthCallbackLabel}
                    </label>
                    <input
                      id="oa-callback"
                      type="text"
                      className="input mono"
                      value={callbackInput}
                      onChange={(e) => setCallbackInput(e.target.value)}
                      placeholder={t.admin.ops.oauthCallbackPlaceholder}
                      required
                    />
                  </div>
                  <div>
                    <button
                      type="submit"
                      className="btn btn--primary"
                      disabled={oauthModalBusy || !callbackInput.trim()}
                    >
                      {t.admin.ops.oauthCompletePkce}
                    </button>
                  </div>
                </form>
              )}

              {/* Device Code Step 2 */}
              {deviceSession && (
                <div className="admin-oauth-step">
                  <div className="params-group">
                    <span className="params-label">{t.admin.ops.oauthDeviceCodeLabel}</span>
                    <div className="device-code-box">
                      <code className="device-code-box__code mono">{deviceSession.user_code}</code>
                      <button
                        type="button"
                        className="btn btn--sm"
                        onClick={() => {
                          void navigator.clipboard
                            .writeText(deviceSession.user_code)
                            .then(() => {
                              setCopiedUserCode(true);
                              window.setTimeout(() => setCopiedUserCode(false), 2000);
                            })
                            .catch(() => {});
                        }}
                      >
                        {copiedUserCode ? (
                          <Check size={13} strokeWidth={1.75} aria-hidden="true" />
                        ) : (
                          <Copy size={13} strokeWidth={1.75} aria-hidden="true" />
                        )}
                        <span>{copiedUserCode ? t.admin.copied : t.admin.copy}</span>
                      </button>
                    </div>
                  </div>
                  <div className="row-actions">
                    <a
                      href={deviceSession.verification_uri_complete || deviceSession.verification_uri}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="btn btn--sm"
                    >
                      <ExternalLink size={13} strokeWidth={1.75} aria-hidden="true" />
                      <span>{t.admin.ops.oauthOpenVerifyUrl}</span>
                    </a>
                    <button
                      type="button"
                      className="btn btn--sm btn--primary"
                      disabled={oauthModalBusy}
                      onClick={() => void handlePollDevice()}
                    >
                      {oauthModalBusy ? t.admin.ops.oauthPolling : t.admin.ops.oauthPollDevice}
                    </button>
                  </div>
                </div>
              )}
            </div>

            <div className="modal-dialog__footer">
              <button
                type="button"
                className="btn"
                onClick={() => setOauthModalOpen(false)}
              >
                {t.admin.close}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Confirm Clear Spool Modal */}
      {confirmClearSpool && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setConfirmClearSpool(false);
          }}
        >
          <div className="modal-dialog" role="dialog" aria-modal="true" aria-labelledby="clear-spool-title">
            <div className="modal-dialog__head">
              <h3 id="clear-spool-title" className="modal-dialog__title">
                {t.admin.ops.spoolClearAll}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setConfirmClearSpool(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="modal-dialog__body">
              <p className="params-hint">{t.admin.ops.spoolClearConfirm}</p>
            </div>
            <div className="modal-dialog__footer">
              <button type="button" className="btn" onClick={() => setConfirmClearSpool(false)}>
                {t.admin.cancel}
              </button>
              <button
                type="button"
                className="btn btn--danger"
                onClick={() => void handleClearSpool()}
              >
                {t.admin.ops.spoolClearAll}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Confirm Remove OAuth Account Modal */}
      {confirmRemoveAcct && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setConfirmRemoveAcct(null);
          }}
        >
          <div className="modal-dialog" role="dialog" aria-modal="true" aria-labelledby="rm-oauth-title">
            <div className="modal-dialog__head">
              <h3 id="rm-oauth-title" className="modal-dialog__title">
                {t.admin.ops.actionRemove}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setConfirmRemoveAcct(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="modal-dialog__body">
              <p className="params-hint">{t.admin.ops.removeAccountConfirm}</p>
              <div className="mono admin-confirm-target">
                {confirmRemoveAcct.provider} · {confirmRemoveAcct.label || confirmRemoveAcct.email || confirmRemoveAcct.id}
              </div>
            </div>
            <div className="modal-dialog__footer">
              <button type="button" className="btn" onClick={() => setConfirmRemoveAcct(null)}>
                {t.admin.cancel}
              </button>
              <button
                type="button"
                className="btn btn--danger"
                onClick={() => void handleRemoveAccount()}
              >
                {t.admin.ops.actionRemove}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
