import { useCallback, useEffect, useState } from 'react';
import {
  Building2,
  Database,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  Trash2,
  User as UserIcon,
  Users,
  X,
} from 'lucide-react';
import type { TranslationStrings } from '../../i18n';
import type { ApiClientContext } from '../../lib/api';
import {
  type AdminOrganization,
  type AdminTeam,
  type AdminUser,
  createOrg,
  createTeam,
  createUser,
  deleteOrg,
  deleteTeam,
  deleteUser,
  listOrgs,
  listTeams,
  listUsers,
  updateOrg,
  updateTeam,
  updateUser,
} from '../../lib/adminApi';
import { hasPermission } from '../../lib/auth';
import { formatCompactNumber, formatCostUsd } from '../../lib/format';
import type { AuthUser } from '../../types';

interface OrgTeamPanelProps {
  apiCtx: ApiClientContext;
  authUser: AuthUser | null;
  t: TranslationStrings;
}

type EntitySection = 'orgs' | 'teams' | 'users';

const RBAC_ROLES = [
  'platform_admin',
  'org_admin',
  'team_admin',
  'viewer',
  'service_account',
] as const;

function parseModelsCsv(raw: string): string[] {
  return raw
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function BudgetMeter({
  spent,
  budget,
  duration,
  unlimitedLabel,
}: {
  spent: number;
  budget?: number | null;
  duration?: string;
  unlimitedLabel: string;
}) {
  const hasBudget = budget !== null && budget !== undefined;
  const pct = hasBudget && budget > 0 ? Math.min(100, Math.round((spent / budget) * 100)) : 0;
  return (
    <div className="budget-cell">
      <div className="budget-cell__top mono">
        <span>
          {formatCostUsd(spent)} / {hasBudget ? formatCostUsd(budget) : unlimitedLabel}
        </span>
        {duration && <span className="tag">{duration}</span>}
      </div>
      {hasBudget && budget > 0 && (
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
  );
}

export function OrgTeamPanel({ apiCtx, authUser, t }: OrgTeamPanelProps) {
  const canReadOrgs = hasPermission(authUser, 'orgs:read');
  const canWriteOrgs = hasPermission(authUser, 'orgs:write');
  const canReadTeams = hasPermission(authUser, 'teams:read');
  const canWriteTeams = hasPermission(authUser, 'teams:write');
  const canReadUsers = hasPermission(authUser, 'users:read');
  const canWriteUsers = hasPermission(authUser, 'users:write');

  const availableSections: EntitySection[] = [];
  if (canReadOrgs) availableSections.push('orgs');
  if (canReadTeams) availableSections.push('teams');
  if (canReadUsers) availableSections.push('users');

  const [section, setSection] = useState<EntitySection>(availableSections[0] ?? 'orgs');
  const activeSection: EntitySection = availableSections.includes(section)
    ? section
    : (availableSections[0] ?? 'orgs');

  const [durable, setDurable] = useState(true);
  const [orgs, setOrgs] = useState<AdminOrganization[]>([]);
  const [teams, setTeams] = useState<AdminTeam[]>([]);
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState('');

  // Modal state
  const [orgModal, setOrgModal] = useState<{ mode: 'create' | 'edit'; item?: AdminOrganization } | null>(null);
  const [teamModal, setTeamModal] = useState<{ mode: 'create' | 'edit'; item?: AdminTeam } | null>(null);
  const [userModal, setUserModal] = useState<{ mode: 'create' | 'edit'; item?: AdminUser } | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<{
    kind: EntitySection;
    id: string;
    label: string;
  } | null>(null);

  // Shared form fields
  const [fName, setFName] = useState('');
  const [fSlug, setFSlug] = useState('');
  const [fDesc, setFDesc] = useState('');
  const [fOrgId, setFOrgId] = useState('');
  const [fTeamId, setFTeamId] = useState('');
  const [fEmail, setFEmail] = useState('');
  const [fRole, setFRole] = useState('viewer');
  const [fSsoSub, setFSsoSub] = useState('');
  const [fBudget, setFBudget] = useState('');
  const [fDuration, setFDuration] = useState('');
  const [fMaxRpm, setFMaxRpm] = useState('');
  const [fMaxTpm, setFMaxTpm] = useState('');
  const [fModels, setFModels] = useState('');
  const [fStatus, setFStatus] = useState('active');
  const [submitting, setSubmitting] = useState(false);

  const loadAll = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [oRes, tRes, uRes] = await Promise.allSettled([
        canReadOrgs ? listOrgs(apiCtx, { limit: 200 }) : Promise.resolve(null),
        canReadTeams ? listTeams(apiCtx, { limit: 200 }) : Promise.resolve(null),
        canReadUsers ? listUsers(apiCtx, { limit: 200 }) : Promise.resolve(null),
      ]);
      let sawDurable = true;
      if (oRes.status === 'fulfilled' && oRes.value) {
        setOrgs(oRes.value.data);
        if (!oRes.value.durable) sawDurable = false;
      } else if (oRes.status === 'rejected') {
        setError(oRes.reason instanceof Error ? oRes.reason.message : 'Failed to load organizations');
      }
      if (tRes.status === 'fulfilled' && tRes.value) {
        setTeams(tRes.value.data);
        if (!tRes.value.durable) sawDurable = false;
      } else if (tRes.status === 'rejected') {
        setError(tRes.reason instanceof Error ? tRes.reason.message : 'Failed to load teams');
      }
      if (uRes.status === 'fulfilled' && uRes.value) {
        setUsers(uRes.value.data);
        if (!uRes.value.durable) sawDurable = false;
      } else if (uRes.status === 'rejected') {
        setError(uRes.reason instanceof Error ? uRes.reason.message : 'Failed to load users');
      }
      setDurable(sawDurable);
    } finally {
      setLoading(false);
    }
  }, [apiCtx, canReadOrgs, canReadTeams, canReadUsers]);

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      setOrgModal(null);
      setTeamModal(null);
      setUserModal(null);
      setConfirmDelete(null);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  const orgNameMap = new Map<string, string>();
  for (const o of orgs) orgNameMap.set(o.id, o.name);
  const teamNameMap = new Map<string, string>();
  for (const tm of teams) teamNameMap.set(tm.id, tm.name);

  const openOrgForm = (mode: 'create' | 'edit', item?: AdminOrganization) => {
    setFName(item?.name || '');
    setFSlug(item?.slug || '');
    setFDesc(item?.description || '');
    setFBudget(item?.budget_usd !== null && item?.budget_usd !== undefined ? String(item.budget_usd) : '');
    setFDuration(item?.budget_duration || '');
    setFModels((item?.allowed_models || []).join(', '));
    setFStatus(item?.status || 'active');
    setOrgModal({ mode, item });
  };

  const openTeamForm = (mode: 'create' | 'edit', item?: AdminTeam) => {
    setFOrgId(item?.org_id || '');
    setFName(item?.name || '');
    setFDesc(item?.description || '');
    setFBudget(item?.budget_usd !== null && item?.budget_usd !== undefined ? String(item.budget_usd) : '');
    setFDuration(item?.budget_duration || '');
    setFMaxRpm(item?.max_rpm !== null && item?.max_rpm !== undefined ? String(item.max_rpm) : '');
    setFMaxTpm(item?.max_tpm !== null && item?.max_tpm !== undefined ? String(item.max_tpm) : '');
    setFModels((item?.allowed_models || []).join(', '));
    setFStatus(item?.status || 'active');
    setTeamModal({ mode, item });
  };

  const openUserForm = (mode: 'create' | 'edit', item?: AdminUser) => {
    setFOrgId(item?.org_id || '');
    setFTeamId(item?.team_id || '');
    setFEmail(item?.email || '');
    setFName(item?.name || '');
    setFRole(item?.role || 'viewer');
    setFSsoSub(item?.sso_sub || '');
    setFBudget(item?.budget_usd !== null && item?.budget_usd !== undefined ? String(item.budget_usd) : '');
    setFDuration(item?.budget_duration || '');
    setFStatus(item?.status || 'active');
    setUserModal({ mode, item });
  };

  const handleSaveOrg = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!orgModal || !fName.trim()) return;
    setSubmitting(true);
    setError(null);
    try {
      const budgetNum = fBudget.trim() !== '' ? Number(fBudget) : undefined;
      const payload = {
        name: fName.trim(),
        slug: fSlug.trim() || undefined,
        description: fDesc.trim() || undefined,
        budget_usd: budgetNum !== undefined && Number.isFinite(budgetNum) ? budgetNum : undefined,
        budget_duration: fDuration || undefined,
        allowed_models: parseModelsCsv(fModels),
        status: fStatus,
      };
      if (orgModal.mode === 'create') {
        await createOrg(apiCtx, payload);
      } else if (orgModal.item) {
        await updateOrg(apiCtx, orgModal.item.id, payload);
      }
      setOrgModal(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save organization');
    } finally {
      setSubmitting(false);
    }
  };

  const handleSaveTeam = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!teamModal || !fName.trim()) return;
    setSubmitting(true);
    setError(null);
    try {
      const budgetNum = fBudget.trim() !== '' ? Number(fBudget) : undefined;
      const rpmNum = fMaxRpm.trim() !== '' ? Number(fMaxRpm) : undefined;
      const tpmNum = fMaxTpm.trim() !== '' ? Number(fMaxTpm) : undefined;
      const payload = {
        org_id: fOrgId.trim() || undefined,
        name: fName.trim(),
        description: fDesc.trim() || undefined,
        budget_usd: budgetNum !== undefined && Number.isFinite(budgetNum) ? budgetNum : undefined,
        budget_duration: fDuration || undefined,
        max_rpm: rpmNum !== undefined && Number.isFinite(rpmNum) ? Math.round(rpmNum) : undefined,
        max_tpm: tpmNum !== undefined && Number.isFinite(tpmNum) ? Math.round(tpmNum) : undefined,
        allowed_models: parseModelsCsv(fModels),
        status: fStatus,
      };
      if (teamModal.mode === 'create') {
        await createTeam(apiCtx, payload);
      } else if (teamModal.item) {
        await updateTeam(apiCtx, teamModal.item.id, payload);
      }
      setTeamModal(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save team');
    } finally {
      setSubmitting(false);
    }
  };

  const handleSaveUser = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!userModal || !fEmail.trim()) return;
    setSubmitting(true);
    setError(null);
    try {
      const budgetNum = fBudget.trim() !== '' ? Number(fBudget) : undefined;
      const payload = {
        org_id: fOrgId.trim() || undefined,
        team_id: fTeamId.trim() || undefined,
        email: fEmail.trim(),
        name: fName.trim() || undefined,
        role: fRole,
        sso_sub: fSsoSub.trim() || undefined,
        budget_usd: budgetNum !== undefined && Number.isFinite(budgetNum) ? budgetNum : undefined,
        budget_duration: fDuration || undefined,
        status: fStatus,
      };
      if (userModal.mode === 'create') {
        await createUser(apiCtx, payload);
      } else if (userModal.item) {
        await updateUser(apiCtx, userModal.item.id, payload);
      }
      setUserModal(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save user');
    } finally {
      setSubmitting(false);
    }
  };

  const handleConfirmDelete = async () => {
    if (!confirmDelete) return;
    setSubmitting(true);
    setError(null);
    try {
      if (confirmDelete.kind === 'orgs') {
        await deleteOrg(apiCtx, confirmDelete.id);
      } else if (confirmDelete.kind === 'teams') {
        await deleteTeam(apiCtx, confirmDelete.id);
      } else {
        await deleteUser(apiCtx, confirmDelete.id);
      }
      setConfirmDelete(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Delete failed');
    } finally {
      setSubmitting(false);
    }
  };

  const q = search.trim().toLowerCase();
  const filteredOrgs = orgs.filter(
    (o) =>
      !q ||
      o.name.toLowerCase().includes(q) ||
      o.slug.toLowerCase().includes(q) ||
      o.id.toLowerCase().includes(q),
  );
  const filteredTeams = teams.filter(
    (tm) =>
      !q ||
      tm.name.toLowerCase().includes(q) ||
      tm.id.toLowerCase().includes(q) ||
      (tm.org_id || '').toLowerCase().includes(q),
  );
  const filteredUsers = users.filter(
    (u) =>
      !q ||
      u.email.toLowerCase().includes(q) ||
      (u.name || '').toLowerCase().includes(q) ||
      u.role.toLowerCase().includes(q) ||
      u.id.toLowerCase().includes(q),
  );

  const roleLabel = (role: string): string => {
    const map = t.nav.roles as Record<string, string>;
    return map[role] || role;
  };

  const roleTagClass = (role: string): string => {
    if (role === 'platform_admin') return 'tag tag--accent';
    if (role === 'org_admin' || role === 'team_admin') return 'tag tag--ok';
    return 'tag';
  };

  return (
    <div className="admin-panel">
      {!durable && (
        <div className="admin-info-banner admin-info-banner--warn mb-sm" role="status">
          <Database size={16} strokeWidth={1.75} aria-hidden="true" />
          <div>
            <strong>{t.admin.durableNoticeTitle}</strong>
            <p className="params-hint">{t.admin.durableNoticeBody}</p>
          </div>
        </div>
      )}

      {error && <div className="msg-error mb-sm">{error}</div>}

      <div className="admin-toolbar">
        <div className="segmented" role="tablist" aria-label={t.admin.tabs.orgs}>
          {canReadOrgs && (
            <button
              type="button"
              role="tab"
              aria-selected={activeSection === 'orgs'}
              className={
                activeSection === 'orgs' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
              }
              onClick={() => setSection('orgs')}
            >
              <Building2 size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.orgTeam.orgsTab}</span>
              <span className="mono admin-tab-count">{orgs.length}</span>
            </button>
          )}
          {canReadTeams && (
            <button
              type="button"
              role="tab"
              aria-selected={activeSection === 'teams'}
              className={
                activeSection === 'teams' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
              }
              onClick={() => setSection('teams')}
            >
              <Users size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.orgTeam.teamsTab}</span>
              <span className="mono admin-tab-count">{teams.length}</span>
            </button>
          )}
          {canReadUsers && (
            <button
              type="button"
              role="tab"
              aria-selected={activeSection === 'users'}
              className={
                activeSection === 'users' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
              }
              onClick={() => setSection('users')}
            >
              <UserIcon size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.orgTeam.usersTab}</span>
              <span className="mono admin-tab-count">{users.length}</span>
            </button>
          )}
        </div>

        <div className="admin-toolbar__filters">
          <div className="filter-search trace-filters__search">
            <Search size={14} strokeWidth={1.75} className="filter-search__icon" aria-hidden="true" />
            <input
              type="text"
              className="input filter-search__input trace-search-input"
              placeholder={t.admin.orgTeam.searchPlaceholder}
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              aria-label={t.admin.orgTeam.searchPlaceholder}
            />
          </div>
          <button
            type="button"
            className="btn btn--sm"
            disabled={loading}
            onClick={() => void loadAll()}
          >
            <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.admin.refresh}</span>
          </button>
          {activeSection === 'orgs' && canWriteOrgs && durable && (
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={() => openOrgForm('create')}
            >
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.orgTeam.newOrg}</span>
            </button>
          )}
          {activeSection === 'teams' && canWriteTeams && durable && (
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={() => openTeamForm('create')}
            >
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.orgTeam.newTeam}</span>
            </button>
          )}
          {activeSection === 'users' && canWriteUsers && durable && (
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={() => openUserForm('create')}
            >
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.orgTeam.newUser}</span>
            </button>
          )}
        </div>
      </div>

      {/* Organizations Table */}
      {activeSection === 'orgs' && (
        filteredOrgs.length === 0 ? (
          <div className="empty-state">
            <p className="empty-state__hint">{loading ? t.admin.loading : t.admin.orgTeam.emptyOrgs}</p>
          </div>
        ) : (
          <div className="table-scroll">
            <table className="spec-table">
              <thead>
                <tr>
                  <th>{t.admin.orgTeam.colName}</th>
                  <th>{t.admin.orgTeam.colSlug}</th>
                  <th>{t.admin.orgTeam.colBudget}</th>
                  <th>{t.admin.orgTeam.colModels}</th>
                  <th>{t.admin.orgTeam.colStatus}</th>
                  {canWriteOrgs && <th>{t.admin.orgTeam.colActions}</th>}
                </tr>
              </thead>
              <tbody>
                {filteredOrgs.map((o) => (
                  <tr key={o.id}>
                    <td>
                      <div className="model-cell">
                        <span className="model-cell__name">{o.name}</span>
                        {o.description && <span className="model-cell__id">{o.description}</span>}
                      </div>
                    </td>
                    <td>
                      <div className="model-cell">
                        <code className="mono">{o.slug}</code>
                        <span className="model-cell__id">{o.id}</span>
                      </div>
                    </td>
                    <td>
                      <BudgetMeter
                        spent={o.spent_usd}
                        budget={o.budget_usd}
                        duration={o.budget_duration}
                        unlimitedLabel={t.admin.unlimited}
                      />
                    </td>
                    <td>
                      {o.allowed_models && o.allowed_models.length > 0 ? (
                        <div className="cap-list">
                          {o.allowed_models.slice(0, 2).map((m) => (
                            <span key={m} className="tag">
                              {m}
                            </span>
                          ))}
                          {o.allowed_models.length > 2 && (
                            <span className="tag">+{o.allowed_models.length - 2}</span>
                          )}
                        </div>
                      ) : (
                        <span className="params-hint">{t.admin.all}</span>
                      )}
                    </td>
                    <td>
                      <span className={o.status === 'active' ? 'tag tag--ok' : 'tag tag--warn'}>
                        {o.status || 'active'}
                      </span>
                    </td>
                    {canWriteOrgs && (
                      <td>
                        <div className="row-actions">
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm"
                            title={t.admin.edit}
                            aria-label={t.admin.edit}
                            onClick={() => openOrgForm('edit', o)}
                          >
                            <Pencil size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                            title={t.admin.delete}
                            aria-label={t.admin.delete}
                            onClick={() =>
                              setConfirmDelete({ kind: 'orgs', id: o.id, label: o.name })
                            }
                          >
                            <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                        </div>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )
      )}

      {/* Teams Table */}
      {activeSection === 'teams' && (
        filteredTeams.length === 0 ? (
          <div className="empty-state">
            <p className="empty-state__hint">{loading ? t.admin.loading : t.admin.orgTeam.emptyTeams}</p>
          </div>
        ) : (
          <div className="table-scroll">
            <table className="spec-table">
              <thead>
                <tr>
                  <th>{t.admin.orgTeam.colName}</th>
                  <th>{t.admin.orgTeam.colOrg}</th>
                  <th>{t.admin.orgTeam.colBudget}</th>
                  <th>{t.admin.orgTeam.colLimits}</th>
                  <th>{t.admin.orgTeam.colModels}</th>
                  <th>{t.admin.orgTeam.colStatus}</th>
                  {canWriteTeams && <th>{t.admin.orgTeam.colActions}</th>}
                </tr>
              </thead>
              <tbody>
                {filteredTeams.map((tm) => (
                  <tr key={tm.id}>
                    <td>
                      <div className="model-cell">
                        <span className="model-cell__name">{tm.name}</span>
                        <span className="model-cell__id">{tm.description || tm.id}</span>
                      </div>
                    </td>
                    <td>
                      {tm.org_id ? (
                        <span className="tag">{orgNameMap.get(tm.org_id) || tm.org_id}</span>
                      ) : (
                        <span className="params-hint">-</span>
                      )}
                    </td>
                    <td>
                      <BudgetMeter
                        spent={tm.spent_usd}
                        budget={tm.budget_usd}
                        duration={tm.budget_duration}
                        unlimitedLabel={t.admin.unlimited}
                      />
                    </td>
                    <td className="mono admin-cell-muted">
                      {tm.max_rpm || tm.max_tpm
                        ? `${tm.max_rpm ? `${formatCompactNumber(tm.max_rpm)} RPM` : '∞'} · ${tm.max_tpm ? `${formatCompactNumber(tm.max_tpm)} TPM` : '∞'}`
                        : '-'}
                    </td>
                    <td>
                      {tm.allowed_models && tm.allowed_models.length > 0 ? (
                        <div className="cap-list">
                          {tm.allowed_models.slice(0, 2).map((m) => (
                            <span key={m} className="tag">
                              {m}
                            </span>
                          ))}
                          {tm.allowed_models.length > 2 && (
                            <span className="tag">+{tm.allowed_models.length - 2}</span>
                          )}
                        </div>
                      ) : (
                        <span className="params-hint">{t.admin.all}</span>
                      )}
                    </td>
                    <td>
                      <span className={tm.status === 'active' ? 'tag tag--ok' : 'tag tag--warn'}>
                        {tm.status || 'active'}
                      </span>
                    </td>
                    {canWriteTeams && (
                      <td>
                        <div className="row-actions">
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm"
                            title={t.admin.edit}
                            aria-label={t.admin.edit}
                            onClick={() => openTeamForm('edit', tm)}
                          >
                            <Pencil size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                            title={t.admin.delete}
                            aria-label={t.admin.delete}
                            onClick={() =>
                              setConfirmDelete({ kind: 'teams', id: tm.id, label: tm.name })
                            }
                          >
                            <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                        </div>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )
      )}

      {/* Users Table */}
      {activeSection === 'users' && (
        filteredUsers.length === 0 ? (
          <div className="empty-state">
            <p className="empty-state__hint">{loading ? t.admin.loading : t.admin.orgTeam.emptyUsers}</p>
          </div>
        ) : (
          <div className="table-scroll">
            <table className="spec-table">
              <thead>
                <tr>
                  <th>{t.admin.orgTeam.colEmail}</th>
                  <th>{t.admin.orgTeam.colRole}</th>
                  <th>{t.admin.orgTeam.colOrg} / {t.admin.orgTeam.colTeam}</th>
                  <th>{t.admin.orgTeam.colBudget}</th>
                  <th>{t.admin.orgTeam.colStatus}</th>
                  {canWriteUsers && <th>{t.admin.orgTeam.colActions}</th>}
                </tr>
              </thead>
              <tbody>
                {filteredUsers.map((u) => (
                  <tr key={u.id}>
                    <td>
                      <div className="model-cell">
                        <span className="model-cell__name">{u.name || u.email}</span>
                        <span className="model-cell__id">{u.email}</span>
                      </div>
                    </td>
                    <td>
                      <span className={roleTagClass(u.role)}>{roleLabel(u.role)}</span>
                    </td>
                    <td>
                      <div className="cap-list">
                        {u.org_id && (
                          <span className="tag">{orgNameMap.get(u.org_id) || u.org_id}</span>
                        )}
                        {u.team_id && (
                          <span className="tag tag--accent">
                            {teamNameMap.get(u.team_id) || u.team_id}
                          </span>
                        )}
                        {!u.org_id && !u.team_id && <span className="params-hint">-</span>}
                      </div>
                    </td>
                    <td>
                      <BudgetMeter
                        spent={u.spent_usd}
                        budget={u.budget_usd}
                        duration={u.budget_duration}
                        unlimitedLabel={t.admin.unlimited}
                      />
                    </td>
                    <td>
                      <span className={u.status === 'active' ? 'tag tag--ok' : 'tag tag--warn'}>
                        {u.status || 'active'}
                      </span>
                    </td>
                    {canWriteUsers && (
                      <td>
                        <div className="row-actions">
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm"
                            title={t.admin.edit}
                            aria-label={t.admin.edit}
                            onClick={() => openUserForm('edit', u)}
                          >
                            <Pencil size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                          <button
                            type="button"
                            className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                            title={t.admin.delete}
                            aria-label={t.admin.delete}
                            onClick={() =>
                              setConfirmDelete({ kind: 'users', id: u.id, label: u.email })
                            }
                          >
                            <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                          </button>
                        </div>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )
      )}

      {/* Org Modal */}
      {orgModal && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setOrgModal(null);
          }}
        >
          <div className="modal-dialog" role="dialog" aria-modal="true" aria-labelledby="org-modal-title">
            <div className="modal-dialog__head">
              <h3 id="org-modal-title" className="modal-dialog__title">
                {orgModal.mode === 'create' ? t.admin.orgTeam.newOrg : t.admin.orgTeam.editOrg}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setOrgModal(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleSaveOrg(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="org-name" className="params-label">{t.admin.orgTeam.fieldName} *</label>
                    <input id="org-name" type="text" className="input" value={fName} onChange={(e) => setFName(e.target.value)} required />
                  </div>
                  <div className="params-group">
                    <label htmlFor="org-slug" className="params-label">{t.admin.orgTeam.fieldSlug}</label>
                    <input id="org-slug" type="text" className="input mono" value={fSlug} onChange={(e) => setFSlug(e.target.value)} placeholder="acme-ai" />
                  </div>
                </div>
                <div className="params-group">
                  <label htmlFor="org-desc" className="params-label">{t.admin.orgTeam.fieldDescription}</label>
                  <input id="org-desc" type="text" className="input" value={fDesc} onChange={(e) => setFDesc(e.target.value)} />
                </div>
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="org-budget" className="params-label">{t.admin.orgTeam.fieldBudgetUsd}</label>
                    <input id="org-budget" type="number" min="0" step="0.01" className="input mono" value={fBudget} onChange={(e) => setFBudget(e.target.value)} />
                  </div>
                  <div className="params-group">
                    <label htmlFor="org-dur" className="params-label">{t.admin.orgTeam.fieldBudgetDuration}</label>
                    <select id="org-dur" className="select" value={fDuration} onChange={(e) => setFDuration(e.target.value)}>
                      <option value="">{t.admin.keys.durationNone}</option>
                      <option value="daily">{t.admin.keys.durationDaily}</option>
                      <option value="weekly">{t.admin.keys.durationWeekly}</option>
                      <option value="monthly">{t.admin.keys.durationMonthly}</option>
                    </select>
                  </div>
                </div>
                <div className="params-group">
                  <label htmlFor="org-models" className="params-label">{t.admin.orgTeam.fieldAllowedModels}</label>
                  <input id="org-models" type="text" className="input mono" value={fModels} onChange={(e) => setFModels(e.target.value)} placeholder="gpt-4o, claude-sonnet-4-6" />
                </div>
                {orgModal.mode === 'edit' && (
                  <div className="params-group">
                    <label htmlFor="org-status" className="params-label">{t.admin.orgTeam.fieldStatus}</label>
                    <select id="org-status" className="select" value={fStatus} onChange={(e) => setFStatus(e.target.value)}>
                      <option value="active">{t.admin.orgTeam.statusActive}</option>
                      <option value="suspended">{t.admin.orgTeam.statusSuspended}</option>
                    </select>
                  </div>
                )}
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setOrgModal(null)}>{t.admin.cancel}</button>
                <button type="submit" className="btn btn--primary" disabled={submitting}>
                  {orgModal.mode === 'create' ? t.admin.create : t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Team Modal */}
      {teamModal && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setTeamModal(null);
          }}
        >
          <div className="modal-dialog modal-dialog--wide" role="dialog" aria-modal="true" aria-labelledby="team-modal-title">
            <div className="modal-dialog__head">
              <h3 id="team-modal-title" className="modal-dialog__title">
                {teamModal.mode === 'create' ? t.admin.orgTeam.newTeam : t.admin.orgTeam.editTeam}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setTeamModal(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleSaveTeam(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="tm-name" className="params-label">{t.admin.orgTeam.fieldName} *</label>
                    <input id="tm-name" type="text" className="input" value={fName} onChange={(e) => setFName(e.target.value)} required />
                  </div>
                  <div className="params-group">
                    <label htmlFor="tm-org" className="params-label">{t.admin.orgTeam.fieldOrg}</label>
                    <select id="tm-org" className="select" value={fOrgId} onChange={(e) => setFOrgId(e.target.value)}>
                      <option value="">{t.admin.none}</option>
                      {orgs.map((o) => (
                        <option key={o.id} value={o.id}>{o.name}</option>
                      ))}
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="tm-budget" className="params-label">{t.admin.orgTeam.fieldBudgetUsd}</label>
                    <input id="tm-budget" type="number" min="0" step="0.01" className="input mono" value={fBudget} onChange={(e) => setFBudget(e.target.value)} />
                  </div>
                  <div className="params-group">
                    <label htmlFor="tm-dur" className="params-label">{t.admin.orgTeam.fieldBudgetDuration}</label>
                    <select id="tm-dur" className="select" value={fDuration} onChange={(e) => setFDuration(e.target.value)}>
                      <option value="">{t.admin.keys.durationNone}</option>
                      <option value="daily">{t.admin.keys.durationDaily}</option>
                      <option value="weekly">{t.admin.keys.durationWeekly}</option>
                      <option value="monthly">{t.admin.keys.durationMonthly}</option>
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="tm-rpm" className="params-label">{t.admin.orgTeam.fieldMaxRpm}</label>
                    <input id="tm-rpm" type="number" min="0" className="input mono" value={fMaxRpm} onChange={(e) => setFMaxRpm(e.target.value)} />
                  </div>
                  <div className="params-group">
                    <label htmlFor="tm-tpm" className="params-label">{t.admin.orgTeam.fieldMaxTpm}</label>
                    <input id="tm-tpm" type="number" min="0" className="input mono" value={fMaxTpm} onChange={(e) => setFMaxTpm(e.target.value)} />
                  </div>
                </div>
                <div className="params-group">
                  <label htmlFor="tm-desc" className="params-label">{t.admin.orgTeam.fieldDescription}</label>
                  <input id="tm-desc" type="text" className="input" value={fDesc} onChange={(e) => setFDesc(e.target.value)} />
                </div>
                <div className="params-group">
                  <label htmlFor="tm-models" className="params-label">{t.admin.orgTeam.fieldAllowedModels}</label>
                  <input id="tm-models" type="text" className="input mono" value={fModels} onChange={(e) => setFModels(e.target.value)} />
                </div>
                {teamModal.mode === 'edit' && (
                  <div className="params-group">
                    <label htmlFor="tm-status" className="params-label">{t.admin.orgTeam.fieldStatus}</label>
                    <select id="tm-status" className="select" value={fStatus} onChange={(e) => setFStatus(e.target.value)}>
                      <option value="active">{t.admin.orgTeam.statusActive}</option>
                      <option value="suspended">{t.admin.orgTeam.statusSuspended}</option>
                    </select>
                  </div>
                )}
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setTeamModal(null)}>{t.admin.cancel}</button>
                <button type="submit" className="btn btn--primary" disabled={submitting}>
                  {teamModal.mode === 'create' ? t.admin.create : t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* User Modal */}
      {userModal && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setUserModal(null);
          }}
        >
          <div className="modal-dialog modal-dialog--wide" role="dialog" aria-modal="true" aria-labelledby="user-modal-title">
            <div className="modal-dialog__head">
              <h3 id="user-modal-title" className="modal-dialog__title">
                {userModal.mode === 'create' ? t.admin.orgTeam.newUser : t.admin.orgTeam.editUser}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setUserModal(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleSaveUser(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="us-email" className="params-label">{t.admin.orgTeam.fieldEmail} *</label>
                    <input id="us-email" type="email" className="input" value={fEmail} onChange={(e) => setFEmail(e.target.value)} required />
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-name" className="params-label">{t.admin.orgTeam.fieldName}</label>
                    <input id="us-name" type="text" className="input" value={fName} onChange={(e) => setFName(e.target.value)} />
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-role" className="params-label">{t.admin.orgTeam.fieldRole}</label>
                    <select id="us-role" className="select" value={fRole} onChange={(e) => setFRole(e.target.value)}>
                      {RBAC_ROLES.map((r) => (
                        <option key={r} value={r}>{roleLabel(r)} ({r})</option>
                      ))}
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-sso" className="params-label">{t.admin.orgTeam.fieldSsoSub}</label>
                    <input id="us-sso" type="text" className="input mono" value={fSsoSub} onChange={(e) => setFSsoSub(e.target.value)} />
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-org" className="params-label">{t.admin.orgTeam.fieldOrg}</label>
                    <select
                      id="us-org"
                      className="select"
                      value={fOrgId}
                      onChange={(e) => {
                        setFOrgId(e.target.value);
                        setFTeamId('');
                      }}
                    >
                      <option value="">{t.admin.none}</option>
                      {orgs.map((o) => (
                        <option key={o.id} value={o.id}>{o.name}</option>
                      ))}
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-team" className="params-label">{t.admin.orgTeam.fieldTeam}</label>
                    <select id="us-team" className="select" value={fTeamId} onChange={(e) => setFTeamId(e.target.value)}>
                      <option value="">{t.admin.none}</option>
                      {teams
                        .filter((tm) => !fOrgId || !tm.org_id || tm.org_id === fOrgId)
                        .map((tm) => (
                          <option key={tm.id} value={tm.id}>{tm.name}</option>
                        ))}
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-budget" className="params-label">{t.admin.orgTeam.fieldBudgetUsd}</label>
                    <input id="us-budget" type="number" min="0" step="0.01" className="input mono" value={fBudget} onChange={(e) => setFBudget(e.target.value)} />
                  </div>
                  <div className="params-group">
                    <label htmlFor="us-dur" className="params-label">{t.admin.orgTeam.fieldBudgetDuration}</label>
                    <select id="us-dur" className="select" value={fDuration} onChange={(e) => setFDuration(e.target.value)}>
                      <option value="">{t.admin.keys.durationNone}</option>
                      <option value="daily">{t.admin.keys.durationDaily}</option>
                      <option value="weekly">{t.admin.keys.durationWeekly}</option>
                      <option value="monthly">{t.admin.keys.durationMonthly}</option>
                    </select>
                  </div>
                </div>
                {userModal.mode === 'edit' && (
                  <div className="params-group">
                    <label htmlFor="us-status" className="params-label">{t.admin.orgTeam.fieldStatus}</label>
                    <select id="us-status" className="select" value={fStatus} onChange={(e) => setFStatus(e.target.value)}>
                      <option value="active">{t.admin.orgTeam.statusActive}</option>
                      <option value="suspended">{t.admin.orgTeam.statusSuspended}</option>
                    </select>
                  </div>
                )}
              </div>
              <div className="modal-dialog__footer">
                <button type="button" className="btn" onClick={() => setUserModal(null)}>{t.admin.cancel}</button>
                <button type="submit" className="btn btn--primary" disabled={submitting}>
                  {userModal.mode === 'create' ? t.admin.create : t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Delete Confirmation Modal */}
      {confirmDelete && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setConfirmDelete(null);
          }}
        >
          <div className="modal-dialog" role="dialog" aria-modal="true" aria-labelledby="del-entity-title">
            <div className="modal-dialog__head">
              <h3 id="del-entity-title" className="modal-dialog__title">{t.admin.delete}</h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setConfirmDelete(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="modal-dialog__body">
              <p className="params-hint">
                {confirmDelete.kind === 'orgs'
                  ? t.admin.orgTeam.deleteOrgConfirm
                  : confirmDelete.kind === 'teams'
                    ? t.admin.orgTeam.deleteTeamConfirm
                    : t.admin.orgTeam.deleteUserConfirm}
              </p>
              <div className="mono admin-confirm-target">{confirmDelete.label}</div>
            </div>
            <div className="modal-dialog__footer">
              <button type="button" className="btn" onClick={() => setConfirmDelete(null)}>{t.admin.cancel}</button>
              <button
                type="button"
                className="btn btn--danger"
                disabled={submitting}
                onClick={() => void handleConfirmDelete()}
              >
                {t.admin.delete}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
