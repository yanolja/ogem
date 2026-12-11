import { useEffect, useRef, useState } from 'react';
import {
  ChevronDown,
  KeyRound,
  LogOut,
  Moon,
  Plug,
  Search,
  Shield,
  Sun,
} from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import { HOST_NAME } from '../lib/host';
import type { AuthMode, AuthUser, GatewayHealth, Locale, ThemeMode, ViewId } from '../types';
import { canAccessAdmin, getEffectiveRole, getUserInitials } from '../lib/auth';
import { OgemMark } from './ProviderIcon';

interface TopNavProps {
  activeView: ViewId;
  onSelectView: (view: ViewId) => void;
  locale: Locale;
  onChangeLocale: (locale: Locale) => void;
  theme: ThemeMode;
  onToggleTheme: () => void;
  t: TranslationStrings;
  healthStatus: GatewayHealth['status'];
  authMode: AuthMode;
  authUser: AuthUser | null;
  projectId: string | null;
  onOpenPalette: () => void;
  onOpenConnect: () => void;
  onSignOut: () => void;
}

const BASE_VIEW_IDS: ViewId[] = ['chat', 'models', 'providers', 'activity', 'docs'];

export function TopNav({
  activeView,
  onSelectView,
  locale,
  onChangeLocale,
  theme,
  onToggleTheme,
  t,
  healthStatus,
  authMode,
  authUser,
  projectId,
  onOpenPalette,
  onOpenConnect,
  onSignOut,
}: TopNavProps) {
  const [userMenuOpen, setUserMenuOpen] = useState(false);
  const menuRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!userMenuOpen) return;
    const onOutside = (event: MouseEvent) => {
      if (menuRef.current && !menuRef.current.contains(event.target as Node)) {
        setUserMenuOpen(false);
      }
    };
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setUserMenuOpen(false);
    };
    document.addEventListener('mousedown', onOutside);
    document.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onOutside);
      document.removeEventListener('keydown', onKey);
    };
  }, [userMenuOpen]);

  const showAdmin = canAccessAdmin(authUser);
  const viewIds: ViewId[] = showAdmin
    ? ['chat', 'models', 'providers', 'activity', 'admin', 'docs']
    : BASE_VIEW_IDS;

  const navLabels: Record<ViewId, string> = {
    chat: t.nav.chat,
    models: t.nav.models,
    providers: t.nav.providers,
    activity: t.nav.activity,
    admin: t.nav.admin,
    docs: t.nav.docs,
  };

  const effectiveRole = getEffectiveRole(authUser);
  const roleLabels = t.nav.roles as Record<string, string>;
  const roleDisplay = (effectiveRole && roleLabels[effectiveRole]) || effectiveRole;
  const isAdminRole =
    effectiveRole === 'platform_admin' ||
    effectiveRole === 'org_admin' ||
    effectiveRole === 'team_admin';

  const dotClass =
    healthStatus === 'healthy'
      ? 'health-dot health-dot--ok'
      : healthStatus === 'degraded'
        ? 'health-dot health-dot--warn'
        : healthStatus === 'offline'
          ? 'health-dot health-dot--err'
          : 'health-dot';

  const statusText =
    healthStatus === 'healthy'
      ? t.nav.connected
      : healthStatus === 'offline'
        ? t.nav.disconnected
        : healthStatus;

  const displayName = authUser?.name || authUser?.email?.split('@')[0] || authUser?.sub || '';
  const initials = authUser ? getUserInitials(authUser) : 'AK';

  return (
    <header className="topnav">
      <div className="topnav__inner">
        <button
          type="button"
          className="topnav__brand"
          onClick={() => onSelectView('chat')}
          aria-label="ogem home"
        >
          <OgemMark size={19} className="topnav__mark" />
          <span className="topnav__wordmark">ogem</span>
          <span className={dotClass} title={statusText} aria-label={statusText} />
        </button>

        <button
          type="button"
          className="search-pill"
          onClick={onOpenPalette}
          aria-label={t.nav.searchPlaceholder}
        >
          <span className="search-pill__left">
            <Search size={14} strokeWidth={1.75} aria-hidden="true" />
            <span className="search-pill__text">{t.nav.searchPlaceholder}</span>
          </span>
          <kbd className="kbd search-pill__kbd">⌘K</kbd>
        </button>

        <div className="topnav__right">
          <nav className="topnav__links" aria-label="Primary">
            {viewIds.map((viewId) => (
              <button
                key={viewId}
                type="button"
                className={activeView === viewId ? 'nav-link nav-link--active' : 'nav-link'}
                aria-current={activeView === viewId ? 'page' : undefined}
                onClick={() => onSelectView(viewId)}
              >
                {navLabels[viewId]}
              </button>
            ))}
          </nav>

          <div className="topnav__controls">
            <button
              type="button"
              className="btn btn--ghost btn--icon-sm"
              onClick={onToggleTheme}
              aria-label={theme === 'dark' ? t.nav.themeToLight : t.nav.themeToDark}
              title={theme === 'dark' ? t.nav.themeToLight : t.nav.themeToDark}
            >
              {theme === 'dark' ? (
                <Sun size={15} strokeWidth={1.75} aria-hidden="true" />
              ) : (
                <Moon size={15} strokeWidth={1.75} aria-hidden="true" />
              )}
            </button>

            <div className="locale-switch" role="group" aria-label="Language">
              <button
                type="button"
                className={
                  locale === 'ko'
                    ? 'locale-switch__btn locale-switch__btn--active'
                    : 'locale-switch__btn'
                }
                onClick={() => onChangeLocale('ko')}
                aria-pressed={locale === 'ko'}
              >
                KO
              </button>
              <button
                type="button"
                className={
                  locale === 'en'
                    ? 'locale-switch__btn locale-switch__btn--active'
                    : 'locale-switch__btn'
                }
                onClick={() => onChangeLocale('en')}
                aria-pressed={locale === 'en'}
              >
                EN
              </button>
            </div>

            {authMode === 'host' ? (
              <span
                className="project-badge"
                title={projectId ? `${t.nav.projectPrefix}: ${projectId}` : HOST_NAME}
              >
                {projectId || HOST_NAME}
              </span>
            ) : (
              <div className="topnav__identity">
                {roleDisplay && (
                  <span
                    className={isAdminRole ? 'role-pill role-pill--admin' : 'role-pill'}
                    title={`${t.nav.rolePrefix}: ${roleDisplay}`}
                  >
                    {isAdminRole && <Shield size={11} strokeWidth={1.85} aria-hidden="true" />}
                    <span>{roleDisplay}</span>
                  </span>
                )}
                <div className="user-menu" ref={menuRef}>
                  <button
                    type="button"
                    className="user-menu__trigger"
                    aria-haspopup="menu"
                    aria-expanded={userMenuOpen}
                    onClick={() => setUserMenuOpen((v) => !v)}
                  >
                    {authMode === 'oidc' ? (
                      <>
                        <span className="user-avatar" aria-hidden="true">
                          {initials}
                        </span>
                        <span className="user-menu__name">{displayName}</span>
                      </>
                    ) : (
                      <>
                        <KeyRound size={13} strokeWidth={1.8} aria-hidden="true" />
                        <span className="user-menu__name">API Key</span>
                      </>
                    )}
                    <ChevronDown size={13} strokeWidth={1.75} aria-hidden="true" />
                  </button>

                  {userMenuOpen && (
                    <div className="user-menu__dropdown" role="menu">
                      <div className="user-menu__profile">
                        <div className="user-menu__profile-top">
                          <span className="user-menu__profile-name">
                            {authMode === 'oidc' ? displayName : t.nav.signedInViaKey}
                          </span>
                          <span className="tag tag--ok">
                            {authMode === 'oidc' ? t.nav.signedInViaOidc : t.nav.connected}
                          </span>
                        </div>
                        {authUser?.email && (
                          <div className="user-menu__profile-email mono">{authUser.email}</div>
                        )}
                        {roleDisplay && (
                          <div className="user-menu__profile-meta mono">
                            {t.nav.rolePrefix}: {roleDisplay}
                          </div>
                        )}
                        {authUser?.orgId && (
                          <div className="user-menu__profile-meta mono">
                            {t.nav.orgPrefix}: {authUser.orgId}
                          </div>
                        )}
                      </div>

                      <div className="user-menu__items">
                        {authMode === 'apikey' && (
                          <button
                            type="button"
                            role="menuitem"
                            className="user-menu__item"
                            onClick={() => {
                              setUserMenuOpen(false);
                              onOpenConnect();
                            }}
                          >
                            <Plug size={14} strokeWidth={1.75} aria-hidden="true" />
                            <span>{t.nav.connectionSettings}</span>
                          </button>
                        )}
                        <button
                          type="button"
                          role="menuitem"
                          className="user-menu__item user-menu__item--danger"
                          onClick={() => {
                            setUserMenuOpen(false);
                            onSignOut();
                          }}
                        >
                          <LogOut size={14} strokeWidth={1.75} aria-hidden="true" />
                          <span>{t.nav.signOut}</span>
                        </button>
                      </div>
                    </div>
                  )}
                </div>
              </div>
            )}
          </div>
        </div>
      </div>

      <nav className="topnav__mobile-bar" aria-label="Mobile navigation">
        {viewIds.map((viewId) => (
          <button
            key={viewId}
            type="button"
            className={activeView === viewId ? 'nav-link nav-link--active' : 'nav-link'}
            aria-current={activeView === viewId ? 'page' : undefined}
            onClick={() => onSelectView(viewId)}
          >
            {navLabels[viewId]}
          </button>
        ))}
      </nav>
    </header>
  );
}
