import { Suspense, lazy, useState } from 'react';
import {
  Building2,
  FileSearch,
  KeyRound,
  Lock,
  Shield,
  ShieldCheck,
  Wrench,
} from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { ApiClientContext } from '../lib/api';
import { getEffectiveRole, hasAnyPermission, hasPermission } from '../lib/auth';
import type { AuthUser } from '../types';

const KeysPanel = lazy(() =>
  import('../components/admin/KeysPanel').then((m) => ({ default: m.KeysPanel })),
);
const OrgTeamPanel = lazy(() =>
  import('../components/admin/OrgTeamPanel').then((m) => ({ default: m.OrgTeamPanel })),
);
const GovernancePanel = lazy(() =>
  import('../components/admin/GovernancePanel').then((m) => ({ default: m.GovernancePanel })),
);
const OperationsPanel = lazy(() =>
  import('../components/admin/OperationsPanel').then((m) => ({ default: m.OperationsPanel })),
);
const EnterprisePanel = lazy(() =>
  import('../components/admin/EnterprisePanel').then((m) => ({ default: m.EnterprisePanel })),
);

interface AdminViewProps {
  apiCtx: ApiClientContext;
  authUser: AuthUser | null;
  t: TranslationStrings;
  onGoToChat: () => void;
}

type AdminTabId = 'keys' | 'orgs' | 'governance' | 'operations' | 'enterprise';

const WRITE_PERMISSIONS = [
  'keys:write',
  'orgs:write',
  'teams:write',
  'users:write',
  'config:write',
  'config:reload',
  'oauth:manage',
] as const;

export function AdminView({ apiCtx, authUser, t, onGoToChat }: AdminViewProps) {
  const canKeys = hasPermission(authUser, 'keys:read');
  const canOrgs = hasAnyPermission(authUser, ['orgs:read', 'teams:read', 'users:read']);
  const canGovernance = hasAnyPermission(authUser, ['spend:read', 'audit:read']);
  const canOperations = hasAnyPermission(authUser, [
    'providers:read',
    'diagnostics:read',
    'oauth:manage',
    'config:reload',
  ]);
  const canEnterprise = hasAnyPermission(authUser, ['config:read', 'users:read']);

  const visibleTabs: Array<{ id: AdminTabId; label: string }> = [];
  if (canKeys) visibleTabs.push({ id: 'keys', label: t.admin.tabs.keys });
  if (canOrgs) visibleTabs.push({ id: 'orgs', label: t.admin.tabs.orgs });
  if (canGovernance) visibleTabs.push({ id: 'governance', label: t.admin.tabs.governance });
  if (canOperations) visibleTabs.push({ id: 'operations', label: t.admin.tabs.operations });
  if (canEnterprise) visibleTabs.push({ id: 'enterprise', label: t.admin.tabs.enterprise });

  const [selectedTab, setSelectedTab] = useState<AdminTabId>(visibleTabs[0]?.id ?? 'keys');
  const activeTab: AdminTabId = visibleTabs.some((tab) => tab.id === selectedTab)
    ? selectedTab
    : (visibleTabs[0]?.id ?? 'keys');

  const effectiveRole = getEffectiveRole(authUser);
  const roleMap = t.nav.roles as Record<string, string>;
  const roleDisplay = (effectiveRole && roleMap[effectiveRole]) || effectiveRole;
  const isReadOnly = !hasAnyPermission(authUser, WRITE_PERMISSIONS);

  if (visibleTabs.length === 0) {
    return (
      <div className="view-container">
        <div className="empty-state">
          <div className="inline-icon-label">
            <Lock size={16} strokeWidth={1.75} aria-hidden="true" />
            <span className="empty-state__title">{t.admin.accessDeniedTitle}</span>
          </div>
          <p className="empty-state__hint">{t.admin.accessDeniedHint}</p>
          <button type="button" className="btn btn--primary" onClick={onGoToChat}>
            {t.admin.backToChat}
          </button>
        </div>
      </div>
    );
  }

  const renderTabIcon = (id: AdminTabId) => {
    switch (id) {
      case 'keys':
        return <KeyRound size={14} strokeWidth={1.75} aria-hidden="true" />;
      case 'orgs':
        return <Building2 size={14} strokeWidth={1.75} aria-hidden="true" />;
      case 'governance':
        return <FileSearch size={14} strokeWidth={1.75} aria-hidden="true" />;
      case 'operations':
        return <Wrench size={14} strokeWidth={1.75} aria-hidden="true" />;
      case 'enterprise':
        return <ShieldCheck size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
  };

  return (
    <div className="view-container">
      <div className="section-head">
        <div className="section-head__titles">
          <h1 className="section-head__title">{t.admin.title}</h1>
          <p className="section-head__subtitle">{t.admin.subtitle}</p>
        </div>
        <div className="section-head__actions">
          {roleDisplay && (
            <span className="tag tag--accent">
              <Shield size={11} strokeWidth={1.85} aria-hidden="true" />
              <span>{roleDisplay}</span>
            </span>
          )}
          {isReadOnly && <span className="tag">{t.admin.readOnlyBadge}</span>}
        </div>
      </div>

      <nav className="admin-subtabs" aria-label={t.admin.title}>
        {visibleTabs.map((tab) => (
          <button
            key={tab.id}
            type="button"
            className={
              activeTab === tab.id ? 'admin-subtab admin-subtab--active' : 'admin-subtab'
            }
            aria-current={activeTab === tab.id ? 'page' : undefined}
            onClick={() => setSelectedTab(tab.id)}
          >
            {renderTabIcon(tab.id)}
            <span>{tab.label}</span>
          </button>
        ))}
      </nav>

      <Suspense
        fallback={
          <div className="view-suspense" role="status" aria-live="polite">
            <span className="view-suspense__dot" aria-hidden="true" />
            <span>{t.admin.loading}</span>
          </div>
        }
      >
        {activeTab === 'keys' && <KeysPanel apiCtx={apiCtx} authUser={authUser} t={t} />}
        {activeTab === 'orgs' && <OrgTeamPanel apiCtx={apiCtx} authUser={authUser} t={t} />}
        {activeTab === 'governance' && (
          <GovernancePanel apiCtx={apiCtx} authUser={authUser} t={t} />
        )}
        {activeTab === 'operations' && (
          <OperationsPanel apiCtx={apiCtx} authUser={authUser} t={t} />
        )}
        {activeTab === 'enterprise' && (
          <EnterprisePanel apiCtx={apiCtx} authUser={authUser} t={t} />
        )}
      </Suspense>
    </div>
  );
}
