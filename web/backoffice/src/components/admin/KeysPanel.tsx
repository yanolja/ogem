import { useCallback, useEffect, useState } from 'react';
import {
  AlertTriangle,
  Ban,
  Check,
  Copy,
  KeyRound,
  Pencil,
  Plus,
  RefreshCw,
  RotateCcw,
  RotateCw,
  Search,
  ShieldCheck,
  Trash2,
  X,
} from 'lucide-react';
import type { TranslationStrings } from '../../i18n';
import type { ApiClientContext } from '../../lib/api';
import {
  type AdminKeyItem,
  type AdminOrganization,
  type AdminTeam,
  blockAdminKey,
  createAdminKey,
  deleteAdminKey,
  formatBudgetDurationLabel,
  listAdminKeys,
  listOrgs,
  listTeams,
  resetAdminKeyBudget,
  rotateAdminKey,
  unblockAdminKey,
  updateAdminKey,
} from '../../lib/adminApi';
import { formatCostUsd, formatFullTimestamp, formatNumber } from '../../lib/format';
import { hasPermission } from '../../lib/auth';
import type { AuthUser } from '../../types';

interface KeysPanelProps {
  apiCtx: ApiClientContext;
  authUser: AuthUser | null;
  t: TranslationStrings;
}

interface SecretRevealState {
  kind: 'created' | 'rotated';
  name: string;
  rawKey: string;
}

function getKeyUsedUsd(k: AdminKeyItem): number {
  if (typeof k.used === 'number' && Number.isFinite(k.used)) return k.used;
  if (k.usage_stats && Number.isFinite(k.usage_stats.total_cost)) return k.usage_stats.total_cost;
  return 0;
}

function getKeyRequests(k: AdminKeyItem): number {
  if (typeof k.requests === 'number' && Number.isFinite(k.requests)) return k.requests;
  if (k.usage_stats && Number.isFinite(k.usage_stats.total_requests)) {
    return k.usage_stats.total_requests;
  }
  return 0;
}

function getKeyLastUsed(k: AdminKeyItem): string | null {
  return k.last_used || k.usage_stats?.last_used || null;
}

function parseModelsCsv(raw: string): string[] {
  return raw
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

export function KeysPanel({ apiCtx, authUser, t }: KeysPanelProps) {
  const canWrite = hasPermission(authUser, 'keys:write');
  const canReadOrgs = hasPermission(authUser, 'orgs:read');
  const canReadTeams = hasPermission(authUser, 'teams:read');

  const [keys, setKeys] = useState<AdminKeyItem[]>([]);
  const [orgs, setOrgs] = useState<AdminOrganization[]>([]);
  const [teams, setTeams] = useState<AdminTeam[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const [search, setSearch] = useState('');
  const [orgFilter, setOrgFilter] = useState('');
  const [teamFilter, setTeamFilter] = useState('');
  const [statusFilter, setStatusFilter] = useState<'all' | 'active' | 'blocked' | 'inactive'>('all');

  const [secretBanner, setSecretBanner] = useState<SecretRevealState | null>(null);
  const [copiedSecret, setCopiedSecret] = useState(false);

  // Create modal
  const [createOpen, setCreateOpen] = useState(false);
  const [createName, setCreateName] = useState('');
  const [createDesc, setCreateDesc] = useState('');
  const [createOrgId, setCreateOrgId] = useState('');
  const [createTeamId, setCreateTeamId] = useState('');
  const [createModels, setCreateModels] = useState('');
  const [createBudget, setCreateBudget] = useState('');
  const [createDuration, setCreateDuration] = useState('');
  const [createMaxRpm, setCreateMaxRpm] = useState('');
  const [createMaxTpm, setCreateMaxTpm] = useState('');
  const [createExpires, setCreateExpires] = useState('');
  const [submitting, setSubmitting] = useState(false);

  // Edit modal
  const [editingKey, setEditingKey] = useState<AdminKeyItem | null>(null);
  const [editName, setEditName] = useState('');
  const [editDesc, setEditDesc] = useState('');
  const [editModels, setEditModels] = useState('');
  const [editBudget, setEditBudget] = useState('');
  const [editDuration, setEditDuration] = useState('');
  const [editActive, setEditActive] = useState(true);

  // Rotate modal
  const [rotatingKey, setRotatingKey] = useState<AdminKeyItem | null>(null);
  const [graceSeconds, setGraceSeconds] = useState<number>(3600);

  // Block modal
  const [blockingKey, setBlockingKey] = useState<AdminKeyItem | null>(null);
  const [blockReason, setBlockReason] = useState('');

  // Confirmation modal (reset budget or delete)
  const [confirmAction, setConfirmAction] = useState<{
    kind: 'delete' | 'reset';
    key: AdminKeyItem;
  } | null>(null);

  const loadData = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [keysRes, orgsRes, teamsRes] = await Promise.allSettled([
        listAdminKeys(apiCtx),
        canReadOrgs ? listOrgs(apiCtx, { limit: 200 }) : Promise.resolve(null),
        canReadTeams ? listTeams(apiCtx, { limit: 200 }) : Promise.resolve(null),
      ]);
      if (keysRes.status === 'fulfilled') {
        setKeys(keysRes.value);
      } else {
        setKeys([]);
        setError(keysRes.reason instanceof Error ? keysRes.reason.message : 'Failed to load keys');
      }
      if (orgsRes.status === 'fulfilled' && orgsRes.value) {
        setOrgs(orgsRes.value.data);
      }
      if (teamsRes.status === 'fulfilled' && teamsRes.value) {
        setTeams(teamsRes.value.data);
      }
    } finally {
      setLoading(false);
    }
  }, [apiCtx, canReadOrgs, canReadTeams]);

  useEffect(() => {
    void loadData();
  }, [loadData]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      setCreateOpen(false);
      setEditingKey(null);
      setRotatingKey(null);
      setBlockingKey(null);
      setConfirmAction(null);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  const orgNameById = new Map<string, string>();
  for (const o of orgs) orgNameById.set(o.id, o.name);
  const teamNameById = new Map<string, string>();
  for (const tm of teams) teamNameById.set(tm.id, tm.name);

  const uniqueOrgIds = Array.from(
    new Set([...orgs.map((o) => o.id), ...keys.map((k) => k.org_id || '').filter(Boolean)]),
  );
  const uniqueTeamIds = Array.from(
    new Set([...teams.map((tm) => tm.id), ...keys.map((k) => k.team_id || '').filter(Boolean)]),
  );

  const filteredTeamsForCreate = createOrgId
    ? teams.filter((tm) => !tm.org_id || tm.org_id === createOrgId)
    : teams;

  const q = search.trim().toLowerCase();
  const filteredKeys = keys.filter((k) => {
    if (orgFilter && (k.org_id || '') !== orgFilter) return false;
    if (teamFilter && (k.team_id || '') !== teamFilter) return false;
    if (statusFilter === 'active' && (!k.is_active || k.blocked)) return false;
    if (statusFilter === 'blocked' && !k.blocked) return false;
    if (statusFilter === 'inactive' && (k.is_active || k.blocked)) return false;
    if (!q) return true;
    return (
      k.name.toLowerCase().includes(q) ||
      k.id.toLowerCase().includes(q) ||
      (k.key_prefix || k.key || '').toLowerCase().includes(q) ||
      (k.org_id || '').toLowerCase().includes(q) ||
      (k.team_id || '').toLowerCase().includes(q) ||
      (k.description || '').toLowerCase().includes(q)
    );
  });

  const activeCount = keys.filter((k) => k.is_active && !k.blocked).length;
  const blockedCount = keys.filter((k) => k.blocked).length;
  const totalSpend = keys.reduce((sum, k) => sum + getKeyUsedUsd(k), 0);

  const openCreateModal = () => {
    setCreateName('');
    setCreateDesc('');
    setCreateOrgId('');
    setCreateTeamId('');
    setCreateModels('');
    setCreateBudget('');
    setCreateDuration('');
    setCreateMaxRpm('');
    setCreateMaxTpm('');
    setCreateExpires('');
    setCreateOpen(true);
  };

  const handleCreateSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!createName.trim()) return;
    setSubmitting(true);
    setError(null);
    try {
      const budgetNum = createBudget.trim() !== '' ? Number(createBudget) : undefined;
      const rpmNum = createMaxRpm.trim() !== '' ? Number(createMaxRpm) : undefined;
      const tpmNum = createMaxTpm.trim() !== '' ? Number(createMaxTpm) : undefined;
      const expiresIso = createExpires.trim()
        ? new Date(createExpires).toISOString()
        : undefined;

      const created = await createAdminKey(apiCtx, {
        name: createName.trim(),
        description: createDesc.trim() || undefined,
        org_id: createOrgId.trim() || undefined,
        team_id: createTeamId.trim() || undefined,
        models: parseModelsCsv(createModels),
        budget: budgetNum !== undefined && Number.isFinite(budgetNum) ? budgetNum : undefined,
        budget_duration: createDuration || undefined,
        max_rpm: rpmNum !== undefined && Number.isFinite(rpmNum) ? rpmNum : undefined,
        max_tpm: tpmNum !== undefined && Number.isFinite(tpmNum) ? tpmNum : undefined,
        expires_at: expiresIso,
      });
      setCreateOpen(false);
      if (created.key) {
        setSecretBanner({ kind: 'created', name: created.name, rawKey: created.key });
        setCopiedSecret(false);
      }
      await loadData();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to create key');
    } finally {
      setSubmitting(false);
    }
  };

  const openEditModal = (k: AdminKeyItem) => {
    setEditingKey(k);
    setEditName(k.name);
    setEditDesc(k.description || '');
    setEditModels((k.models || []).join(', '));
    setEditBudget(k.budget !== null && k.budget !== undefined ? String(k.budget) : '');
    setEditDuration(formatBudgetDurationLabel(k.budget_duration));
    setEditActive(k.is_active);
  };

  const handleEditSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!editingKey) return;
    setSubmitting(true);
    setError(null);
    try {
      const budgetVal = editBudget.trim() === '' ? null : Number(editBudget);
      await updateAdminKey(apiCtx, editingKey.id, {
        name: editName.trim() || editingKey.name,
        description: editDesc.trim(),
        models: parseModelsCsv(editModels),
        budget: budgetVal !== null && Number.isFinite(budgetVal) ? budgetVal : null,
        budget_duration: editDuration || 'none',
        is_active: editActive,
      });
      setEditingKey(null);
      await loadData();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update key');
    } finally {
      setSubmitting(false);
    }
  };

  const handleRotateSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!rotatingKey) return;
    setSubmitting(true);
    setError(null);
    try {
      const rotated = await rotateAdminKey(apiCtx, rotatingKey.id, graceSeconds);
      setRotatingKey(null);
      if (rotated.key) {
        setSecretBanner({ kind: 'rotated', name: rotated.name, rawKey: rotated.key });
        setCopiedSecret(false);
      }
      await loadData();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to rotate key');
    } finally {
      setSubmitting(false);
    }
  };

  const handleBlockSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!blockingKey) return;
    setSubmitting(true);
    setError(null);
    try {
      await blockAdminKey(apiCtx, blockingKey.id, blockReason);
      setBlockingKey(null);
      setBlockReason('');
      await loadData();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to block key');
    } finally {
      setSubmitting(false);
    }
  };

  const handleUnblock = async (k: AdminKeyItem) => {
    setError(null);
    try {
      await unblockAdminKey(apiCtx, k.id);
      await loadData();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to unblock key');
    }
  };

  const handleConfirmExecute = async () => {
    if (!confirmAction) return;
    setSubmitting(true);
    setError(null);
    try {
      if (confirmAction.kind === 'delete') {
        await deleteAdminKey(apiCtx, confirmAction.key.id);
      } else {
        await resetAdminKeyBudget(apiCtx, confirmAction.key.id);
      }
      setConfirmAction(null);
      await loadData();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Operation failed');
    } finally {
      setSubmitting(false);
    }
  };

  const handleCopySecret = async () => {
    if (!secretBanner) return;
    try {
      await navigator.clipboard.writeText(secretBanner.rawKey);
      setCopiedSecret(true);
      window.setTimeout(() => setCopiedSecret(false), 2500);
    } catch {
      // Clipboard may be unavailable in insecure contexts
    }
  };

  return (
    <div className="admin-panel">
      <div className="subsection__head">
        <div>
          <h2 className="subsection__title">{t.admin.keys.title}</h2>
          <p className="params-hint">{t.admin.keys.subtitle}</p>
        </div>
        <div className="row-actions">
          <button
            type="button"
            className="btn btn--sm"
            disabled={loading}
            onClick={() => void loadData()}
          >
            <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.admin.refresh}</span>
          </button>
          {canWrite && (
            <button type="button" className="btn btn--sm btn--primary" onClick={openCreateModal}>
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.keys.createButton}</span>
            </button>
          )}
        </div>
      </div>

      {error && <div className="msg-error mb-sm">{error}</div>}

      {secretBanner && (
        <div className="secret-banner mb-sm" role="status" aria-live="polite">
          <div className="secret-banner__head">
            <div className="inline-icon-label">
              <KeyRound size={15} strokeWidth={1.75} aria-hidden="true" />
              <strong>
                {secretBanner.kind === 'rotated'
                  ? t.admin.keys.secretBannerRotatedTitle
                  : t.admin.keys.secretBannerTitle}
              </strong>
              <span className="tag">{secretBanner.name}</span>
            </div>
            <button
              type="button"
              className="btn btn--sm btn--ghost"
              onClick={() => setSecretBanner(null)}
            >
              {t.admin.keys.dismissBanner}
            </button>
          </div>
          <p className="secret-banner__warn">
            <AlertTriangle size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.admin.keys.secretBannerWarn}</span>
          </p>
          <div className="secret-banner__code-row">
            <code className="secret-banner__key mono">{secretBanner.rawKey}</code>
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={() => void handleCopySecret()}
            >
              {copiedSecret ? (
                <Check size={13} strokeWidth={1.75} aria-hidden="true" />
              ) : (
                <Copy size={13} strokeWidth={1.75} aria-hidden="true" />
              )}
              <span>{copiedSecret ? t.admin.copied : t.admin.copy}</span>
            </button>
          </div>
        </div>
      )}

      <div className="stat-strip" role="region" aria-label={t.admin.keys.title}>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.admin.keys.statTotal}</div>
          <div className="stat-cell__value">{formatNumber(keys.length)}</div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.admin.keys.statActive}</div>
          <div className="stat-cell__value">{formatNumber(activeCount)}</div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.admin.keys.statBlocked}</div>
          <div className="stat-cell__value">{formatNumber(blockedCount)}</div>
        </div>
        <div className="stat-cell">
          <div className="stat-cell__label">{t.admin.keys.statSpend}</div>
          <div className="stat-cell__value">{formatCostUsd(totalSpend)}</div>
        </div>
      </div>

      <div className="admin-toolbar">
        <div className="filter-search">
          <Search size={14} strokeWidth={1.75} className="filter-search__icon" aria-hidden="true" />
          <input
            type="text"
            className="input filter-search__input"
            placeholder={t.admin.keys.searchPlaceholder}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            aria-label={t.admin.keys.searchPlaceholder}
          />
        </div>
        <div className="admin-toolbar__filters">
          {uniqueOrgIds.length > 0 && (
            <select
              className="select trace-select"
              value={orgFilter}
              onChange={(e) => setOrgFilter(e.target.value)}
              aria-label={t.admin.keys.filterOrg}
            >
              <option value="">
                {t.admin.keys.filterOrg}: {t.admin.all}
              </option>
              {uniqueOrgIds.map((id) => (
                <option key={id} value={id}>
                  {orgNameById.get(id) || id}
                </option>
              ))}
            </select>
          )}
          {uniqueTeamIds.length > 0 && (
            <select
              className="select trace-select"
              value={teamFilter}
              onChange={(e) => setTeamFilter(e.target.value)}
              aria-label={t.admin.keys.filterTeam}
            >
              <option value="">
                {t.admin.keys.filterTeam}: {t.admin.all}
              </option>
              {uniqueTeamIds.map((id) => (
                <option key={id} value={id}>
                  {teamNameById.get(id) || id}
                </option>
              ))}
            </select>
          )}
          <select
            className="select trace-select"
            value={statusFilter}
            onChange={(e) =>
              setStatusFilter(e.target.value as 'all' | 'active' | 'blocked' | 'inactive')
            }
            aria-label={t.admin.keys.filterStatus}
          >
            <option value="all">
              {t.admin.keys.filterStatus}: {t.admin.all}
            </option>
            <option value="active">{t.admin.active}</option>
            <option value="blocked">{t.admin.blocked}</option>
            <option value="inactive">{t.admin.inactive}</option>
          </select>
        </div>
      </div>

      {loading && keys.length === 0 ? (
        <div className="empty-state">
          <p className="params-hint mono">{t.admin.loading}</p>
        </div>
      ) : filteredKeys.length === 0 ? (
        <div className="empty-state">
          <div className="empty-state__title">{t.admin.keys.emptyTitle}</div>
          <p className="empty-state__hint">{t.admin.keys.emptyHint}</p>
          {canWrite && (
            <button type="button" className="btn btn--primary" onClick={openCreateModal}>
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.keys.createButton}</span>
            </button>
          )}
        </div>
      ) : (
        <div className="table-scroll">
          <table className="spec-table">
            <thead>
              <tr>
                <th>{t.admin.keys.colName}</th>
                <th>{t.admin.keys.colKey}</th>
                <th>{t.admin.keys.colScope}</th>
                <th>{t.admin.keys.colModels}</th>
                <th>{t.admin.keys.colBudget}</th>
                <th>{t.admin.keys.colStatus}</th>
                <th className="num-col">{t.admin.keys.colRequests}</th>
                <th>{t.admin.keys.colLastUsed}</th>
                {canWrite && <th>{t.admin.keys.colActions}</th>}
              </tr>
            </thead>
            <tbody>
              {filteredKeys.map((k) => {
                const used = getKeyUsedUsd(k);
                const reqs = getKeyRequests(k);
                const lastUsed = getKeyLastUsed(k);
                const budget = k.budget ?? null;
                const pct =
                  budget && budget > 0 ? Math.min(100, Math.round((used / budget) * 100)) : 0;
                const durLabel = formatBudgetDurationLabel(k.budget_duration);
                const statusTone = k.blocked
                  ? 'tag--err'
                  : k.is_active
                    ? 'tag--ok'
                    : '';
                const statusLabel = k.blocked
                  ? t.admin.blocked
                  : k.is_active
                    ? t.admin.active
                    : t.admin.inactive;

                return (
                  <tr key={k.id}>
                    <td>
                      <div className="model-cell">
                        <span className="model-cell__name">{k.name}</span>
                        {k.description && (
                          <span className="model-cell__id">{k.description}</span>
                        )}
                      </div>
                    </td>
                    <td>
                      <div className="model-cell">
                        <code className="mono">{k.key || k.virtual_key || k.key_prefix || '—'}</code>
                        <span className="model-cell__id">{k.id}</span>
                      </div>
                    </td>
                    <td>
                      <div className="cap-list">
                        {k.org_id && (
                          <span className="tag" title={k.org_id}>
                            {orgNameById.get(k.org_id) || k.org_id}
                          </span>
                        )}
                        {k.team_id && (
                          <span className="tag tag--accent" title={k.team_id}>
                            {teamNameById.get(k.team_id) || k.team_id}
                          </span>
                        )}
                        {!k.org_id && !k.team_id && <span className="params-hint">—</span>}
                      </div>
                    </td>
                    <td>
                      {k.models && k.models.length > 0 ? (
                        <div className="cap-list">
                          {k.models.slice(0, 2).map((m) => (
                            <span key={m} className="tag">
                              {m}
                            </span>
                          ))}
                          {k.models.length > 2 && (
                            <span className="tag">+{k.models.length - 2}</span>
                          )}
                        </div>
                      ) : (
                        <span className="params-hint">{t.admin.keys.allModels}</span>
                      )}
                    </td>
                    <td>
                      <div className="budget-cell">
                        <div className="budget-cell__top mono">
                          <span>
                            {formatCostUsd(used)} /{' '}
                            {budget !== null ? formatCostUsd(budget) : t.admin.unlimited}
                          </span>
                          {durLabel && <span className="tag">{durLabel}</span>}
                        </div>
                        {budget !== null && budget > 0 && (
                          <div className="budget-bar-track" aria-hidden="true">
                            <div
                              className={
                                pct >= 90
                                  ? 'budget-bar-fill budget-bar-fill--err'
                                  : pct >= 70
                                    ? 'budget-bar-fill budget-bar-fill--warn'
                                    : 'budget-bar-fill'
                              }
                              style={{ width: `${pct}%` }}
                            />
                          </div>
                        )}
                      </div>
                    </td>
                    <td>
                      <span
                        className={`tag ${statusTone}`}
                        title={k.blocked_reason || undefined}
                      >
                        {statusLabel}
                      </span>
                    </td>
                    <td className="num-col">{formatNumber(reqs)}</td>
                    <td className="mono admin-cell-muted">
                      {lastUsed ? formatFullTimestamp(lastUsed) : t.admin.keys.neverUsed}
                    </td>
                    {canWrite && (
                      <td>
                        <div className="row-actions">
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm"
                            title={t.admin.keys.actionEdit}
                            aria-label={t.admin.keys.actionEdit}
                            onClick={() => openEditModal(k)}
                          >
                            <Pencil size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm"
                            title={t.admin.keys.actionRotate}
                            aria-label={t.admin.keys.actionRotate}
                            onClick={() => {
                              setGraceSeconds(3600);
                              setRotatingKey(k);
                            }}
                          >
                            <RotateCw size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                          {k.blocked ? (
                            <button
                              type="button"
                              className="btn btn--ghost btn--icon-sm"
                              title={t.admin.keys.actionUnblock}
                              aria-label={t.admin.keys.actionUnblock}
                              onClick={() => void handleUnblock(k)}
                            >
                              <ShieldCheck size={13} strokeWidth={1.75} aria-hidden="true" />
                            </button>
                          ) : (
                            <button
                              type="button"
                              className="btn btn--ghost btn--icon-sm"
                              title={t.admin.keys.actionBlock}
                              aria-label={t.admin.keys.actionBlock}
                              onClick={() => {
                                setBlockReason('');
                                setBlockingKey(k);
                              }}
                            >
                              <Ban size={13} strokeWidth={1.75} aria-hidden="true" />
                            </button>
                          )}
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm"
                            title={t.admin.keys.actionResetBudget}
                            aria-label={t.admin.keys.actionResetBudget}
                            onClick={() => setConfirmAction({ kind: 'reset', key: k })}
                          >
                            <RotateCcw size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                            title={t.admin.keys.actionDelete}
                            aria-label={t.admin.keys.actionDelete}
                            onClick={() => setConfirmAction({ kind: 'delete', key: k })}
                          >
                            <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                        </div>
                      </td>
                    )}
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {/* Create Key Modal */}
      {createOpen && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setCreateOpen(false);
          }}
        >
          <div
            className="modal-dialog modal-dialog--wide"
            role="dialog"
            aria-modal="true"
            aria-labelledby="create-key-title"
          >
            <div className="modal-dialog__head">
              <h3 id="create-key-title" className="modal-dialog__title">
                {t.admin.keys.createModalTitle}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setCreateOpen(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleCreateSubmit(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="ck-name" className="params-label">
                      {t.admin.keys.fieldName} *
                    </label>
                    <input
                      id="ck-name"
                      type="text"
                      className="input"
                      value={createName}
                      onChange={(e) => setCreateName(e.target.value)}
                      placeholder={t.admin.keys.fieldNamePlaceholder}
                      required
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-desc" className="params-label">
                      {t.admin.keys.fieldDescription}
                    </label>
                    <input
                      id="ck-desc"
                      type="text"
                      className="input"
                      value={createDesc}
                      onChange={(e) => setCreateDesc(e.target.value)}
                      placeholder={t.admin.keys.fieldDescriptionPlaceholder}
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-org" className="params-label">
                      {t.admin.keys.fieldOrg}
                    </label>
                    {orgs.length > 0 ? (
                      <select
                        id="ck-org"
                        className="select"
                        value={createOrgId}
                        onChange={(e) => {
                          setCreateOrgId(e.target.value);
                          setCreateTeamId('');
                        }}
                      >
                        <option value="">{t.admin.none}</option>
                        {orgs.map((o) => (
                          <option key={o.id} value={o.id}>
                            {o.name} ({o.slug})
                          </option>
                        ))}
                      </select>
                    ) : (
                      <input
                        id="ck-org"
                        type="text"
                        className="input mono"
                        value={createOrgId}
                        onChange={(e) => setCreateOrgId(e.target.value)}
                        placeholder="org_..."
                      />
                    )}
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-team" className="params-label">
                      {t.admin.keys.fieldTeam}
                    </label>
                    {filteredTeamsForCreate.length > 0 ? (
                      <select
                        id="ck-team"
                        className="select"
                        value={createTeamId}
                        onChange={(e) => setCreateTeamId(e.target.value)}
                      >
                        <option value="">{t.admin.none}</option>
                        {filteredTeamsForCreate.map((tm) => (
                          <option key={tm.id} value={tm.id}>
                            {tm.name}
                          </option>
                        ))}
                      </select>
                    ) : (
                      <input
                        id="ck-team"
                        type="text"
                        className="input mono"
                        value={createTeamId}
                        onChange={(e) => setCreateTeamId(e.target.value)}
                        placeholder="team_..."
                      />
                    )}
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-budget" className="params-label">
                      {t.admin.keys.fieldBudget}
                    </label>
                    <input
                      id="ck-budget"
                      type="number"
                      min="0"
                      step="0.01"
                      className="input mono"
                      value={createBudget}
                      onChange={(e) => setCreateBudget(e.target.value)}
                      placeholder="100.00"
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-duration" className="params-label">
                      {t.admin.keys.fieldBudgetDuration}
                    </label>
                    <select
                      id="ck-duration"
                      className="select"
                      value={createDuration}
                      onChange={(e) => setCreateDuration(e.target.value)}
                    >
                      <option value="">{t.admin.keys.durationNone}</option>
                      <option value="daily">{t.admin.keys.durationDaily}</option>
                      <option value="weekly">{t.admin.keys.durationWeekly}</option>
                      <option value="monthly">{t.admin.keys.durationMonthly}</option>
                      <option value="24h">{t.admin.keys.duration24h}</option>
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-rpm" className="params-label">
                      {t.admin.keys.fieldMaxRpm}
                    </label>
                    <input
                      id="ck-rpm"
                      type="number"
                      min="0"
                      className="input mono"
                      value={createMaxRpm}
                      onChange={(e) => setCreateMaxRpm(e.target.value)}
                      placeholder="60"
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="ck-tpm" className="params-label">
                      {t.admin.keys.fieldMaxTpm}
                    </label>
                    <input
                      id="ck-tpm"
                      type="number"
                      min="0"
                      className="input mono"
                      value={createMaxTpm}
                      onChange={(e) => setCreateMaxTpm(e.target.value)}
                      placeholder="100000"
                    />
                  </div>
                </div>

                <div className="params-group">
                  <label htmlFor="ck-models" className="params-label">
                    {t.admin.keys.fieldModels}
                  </label>
                  <input
                    id="ck-models"
                    type="text"
                    className="input mono"
                    value={createModels}
                    onChange={(e) => setCreateModels(e.target.value)}
                    placeholder={t.admin.keys.fieldModelsPlaceholder}
                  />
                </div>

                <div className="params-group">
                  <label htmlFor="ck-expires" className="params-label">
                    {t.admin.keys.fieldExpiresAt}
                  </label>
                  <input
                    id="ck-expires"
                    type="datetime-local"
                    className="input mono"
                    value={createExpires}
                    onChange={(e) => setCreateExpires(e.target.value)}
                  />
                </div>
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setCreateOpen(false)}>
                  {t.admin.cancel}
                </button>
                <button type="submit" className="btn btn--primary" disabled={submitting}>
                  {t.admin.create}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Edit Key Modal */}
      {editingKey && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setEditingKey(null);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="edit-key-title"
          >
            <div className="modal-dialog__head">
              <div>
                <h3 id="edit-key-title" className="modal-dialog__title">
                  {t.admin.keys.editModalTitle}
                </h3>
                <p className="modal-dialog__subtitle mono">{editingKey.id}</p>
              </div>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setEditingKey(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleEditSubmit(e)}>
              <div className="modal-dialog__body">
                <div className="params-group">
                  <label htmlFor="ek-name" className="params-label">
                    {t.admin.keys.fieldName}
                  </label>
                  <input
                    id="ek-name"
                    type="text"
                    className="input"
                    value={editName}
                    onChange={(e) => setEditName(e.target.value)}
                    required
                  />
                </div>
                <div className="params-group">
                  <label htmlFor="ek-desc" className="params-label">
                    {t.admin.keys.fieldDescription}
                  </label>
                  <input
                    id="ek-desc"
                    type="text"
                    className="input"
                    value={editDesc}
                    onChange={(e) => setEditDesc(e.target.value)}
                  />
                </div>
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="ek-budget" className="params-label">
                      {t.admin.keys.fieldBudget}
                    </label>
                    <input
                      id="ek-budget"
                      type="number"
                      min="0"
                      step="0.01"
                      className="input mono"
                      value={editBudget}
                      onChange={(e) => setEditBudget(e.target.value)}
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="ek-dur" className="params-label">
                      {t.admin.keys.fieldBudgetDuration}
                    </label>
                    <select
                      id="ek-dur"
                      className="select"
                      value={editDuration}
                      onChange={(e) => setEditDuration(e.target.value)}
                    >
                      <option value="">{t.admin.keys.durationNone}</option>
                      <option value="daily">{t.admin.keys.durationDaily}</option>
                      <option value="weekly">{t.admin.keys.durationWeekly}</option>
                      <option value="monthly">{t.admin.keys.durationMonthly}</option>
                      <option value="24h">{t.admin.keys.duration24h}</option>
                    </select>
                  </div>
                </div>
                <div className="params-group">
                  <label htmlFor="ek-models" className="params-label">
                    {t.admin.keys.fieldModels}
                  </label>
                  <input
                    id="ek-models"
                    type="text"
                    className="input mono"
                    value={editModels}
                    onChange={(e) => setEditModels(e.target.value)}
                    placeholder={t.admin.keys.fieldModelsPlaceholder}
                  />
                </div>
                <label className="admin-checkbox-row">
                  <input
                    type="checkbox"
                    checked={editActive}
                    onChange={(e) => setEditActive(e.target.checked)}
                  />
                  <span>{t.admin.keys.fieldActive}</span>
                </label>
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setEditingKey(null)}>
                  {t.admin.cancel}
                </button>
                <button type="submit" className="btn btn--primary" disabled={submitting}>
                  {t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Rotate Key Modal */}
      {rotatingKey && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setRotatingKey(null);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="rotate-key-title"
          >
            <div className="modal-dialog__head">
              <div>
                <h3 id="rotate-key-title" className="modal-dialog__title">
                  {t.admin.keys.rotateModalTitle}
                </h3>
                <p className="modal-dialog__subtitle">{rotatingKey.name}</p>
              </div>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setRotatingKey(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleRotateSubmit(e)}>
              <div className="modal-dialog__body">
                <p className="params-hint">{t.admin.keys.rotateModalHint}</p>
                <div className="params-group">
                  <label htmlFor="rk-grace" className="params-label">
                    {t.admin.keys.gracePeriodLabel}
                  </label>
                  <select
                    id="rk-grace"
                    className="select"
                    value={graceSeconds}
                    onChange={(e) => setGraceSeconds(Number(e.target.value))}
                  >
                    <option value={0}>{t.admin.keys.graceNone}</option>
                    <option value={3600}>{t.admin.keys.grace1h}</option>
                    <option value={86400}>{t.admin.keys.grace24h}</option>
                    <option value={604800}>{t.admin.keys.grace7d}</option>
                  </select>
                </div>
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setRotatingKey(null)}>
                  {t.admin.cancel}
                </button>
                <button type="submit" className="btn btn--primary" disabled={submitting}>
                  <RotateCw size={13} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.admin.keys.actionRotate}</span>
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Block Key Modal */}
      {blockingKey && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setBlockingKey(null);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="block-key-title"
          >
            <div className="modal-dialog__head">
              <div>
                <h3 id="block-key-title" className="modal-dialog__title">
                  {t.admin.keys.blockModalTitle}
                </h3>
                <p className="modal-dialog__subtitle">{blockingKey.name}</p>
              </div>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setBlockingKey(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleBlockSubmit(e)}>
              <div className="modal-dialog__body">
                <div className="params-group">
                  <label htmlFor="bk-reason" className="params-label">
                    {t.admin.keys.blockReasonLabel}
                  </label>
                  <input
                    id="bk-reason"
                    type="text"
                    className="input"
                    value={blockReason}
                    onChange={(e) => setBlockReason(e.target.value)}
                    placeholder={t.admin.keys.blockReasonPlaceholder}
                  />
                </div>
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setBlockingKey(null)}>
                  {t.admin.cancel}
                </button>
                <button type="submit" className="btn btn--danger" disabled={submitting}>
                  <Ban size={13} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.admin.keys.actionBlock}</span>
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Confirm Reset Budget / Delete Modal */}
      {confirmAction && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setConfirmAction(null);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="confirm-key-title"
          >
            <div className="modal-dialog__head">
              <h3 id="confirm-key-title" className="modal-dialog__title">
                {confirmAction.kind === 'delete'
                  ? t.admin.keys.actionDelete
                  : t.admin.keys.actionResetBudget}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setConfirmAction(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="modal-dialog__body">
              <p className="params-hint">
                {confirmAction.kind === 'delete'
                  ? t.admin.keys.deleteConfirm
                  : t.admin.keys.resetBudgetConfirm}
              </p>
              <div className="mono admin-confirm-target">
                {confirmAction.key.name} ({confirmAction.key.id})
              </div>
            </div>
            <div className="modal-dialog__footer">
              <button type="button" className="btn" onClick={() => setConfirmAction(null)}>
                {t.admin.cancel}
              </button>
              <button
                type="button"
                className={confirmAction.kind === 'delete' ? 'btn btn--danger' : 'btn btn--primary'}
                disabled={submitting}
                onClick={() => void handleConfirmExecute()}
              >
                {confirmAction.kind === 'delete' ? t.admin.delete : t.admin.keys.actionResetBudget}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
