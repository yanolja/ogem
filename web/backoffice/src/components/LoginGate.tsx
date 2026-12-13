import { useState } from 'react';
import {
  AlertCircle,
  ArrowRight,
  Building2,
  ChevronDown,
  ChevronRight,
  Eye,
  EyeOff,
  KeyRound,
  Moon,
  ShieldCheck,
  Sun,
} from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { AuthConfig, Locale, StandaloneConfig, ThemeMode } from '../types';
import { DEFAULT_OGEM_BASE_URL } from '../lib/host';
import { verifyApiKeyConnection } from '../lib/auth';
import { OgemMark } from './OgemMark';

interface LoginGateProps {
  authConfig: AuthConfig;
  authError: string | null;
  standaloneConfig: StandaloneConfig;
  locale: Locale;
  onChangeLocale: (locale: Locale) => void;
  theme: ThemeMode;
  onToggleTheme: () => void;
  t: TranslationStrings;
  onConnectApiKey: (config: StandaloneConfig) => void;
}

export function LoginGate({
  authConfig,
  authError,
  standaloneConfig,
  locale,
  onChangeLocale,
  theme,
  onToggleTheme,
  t,
  onConnectApiKey,
}: LoginGateProps) {
  const samlEnabled = Boolean(authConfig.samlEnabled);
  const hasSso = Boolean(authConfig.oidcEnabled || samlEnabled);

  const [apiKeyExpanded, setApiKeyExpanded] = useState(!hasSso);
  const [baseUrl, setBaseUrl] = useState(standaloneConfig.baseUrl || DEFAULT_OGEM_BASE_URL);
  const [apiKey, setApiKey] = useState('');
  const [showKey, setShowKey] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [keyError, setKeyError] = useState<string | null>(null);

  const ssoLabel = `${t.login.ssoButtonPrefix}${authConfig.providerName || 'SSO'}${t.login.ssoButtonSuffix}`;
  const samlLabel = `${t.login.ssoButtonPrefix}${authConfig.samlProviderName || 'SAML SSO'}${t.login.ssoButtonSuffix}`;

  const handleOidcLogin = () => {
    const loginPath = authConfig.loginUrl || '/auth/login';
    window.location.assign(loginPath);
  };

  const handleSamlLogin = () => {
    const loginPath = authConfig.samlLoginUrl || '/auth/saml/login';
    window.location.assign(loginPath);
  };

  const handleSubmitApiKey = async (e: React.FormEvent) => {
    e.preventDefault();
    const cleanBase = baseUrl.trim().replace(/\/+$/, '') || DEFAULT_OGEM_BASE_URL;
    const cleanKey = apiKey.trim();
    if (!cleanKey) return;

    setVerifying(true);
    setKeyError(null);
    const result = await verifyApiKeyConnection(cleanBase, cleanKey);
    setVerifying(false);

    if (!result.ok) {
      setKeyError(result.message);
      return;
    }

    onConnectApiKey({ baseUrl: cleanBase, apiKey: cleanKey });
  };

  return (
    <div className="login-gate">
      <header className="login-gate__topbar">
        <div className="login-gate__brand">
          <OgemMark size={20} className="login-gate__brand-icon" />
          <span className="topnav__wordmark">ogem</span>
        </div>

        <div className="login-gate__controls">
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
        </div>
      </header>

      <main className="login-gate__main">
        <section className="login-card" aria-labelledby="login-gate-heading">
          <div className="login-card__header">
            <div className="login-card__emblem">
              <OgemMark size={26} />
            </div>
            <h1 id="login-gate-heading" className="login-card__title">
              {t.login.title}
            </h1>
            <p className="login-card__subtitle">{t.login.subtitle}</p>
          </div>

          {authError && (
            <div className="login-error" role="alert">
              <AlertCircle size={15} strokeWidth={1.75} aria-hidden="true" />
              <span>{authError}</span>
            </div>
          )}

          {hasSso && (
            <div className="login-sso-block">
              {authConfig.oidcEnabled && (
                <button
                  type="button"
                  className="btn btn--primary login-sso-btn"
                  onClick={handleOidcLogin}
                >
                  <ShieldCheck size={16} strokeWidth={1.85} aria-hidden="true" />
                  <span>{ssoLabel}</span>
                  <ArrowRight size={15} strokeWidth={1.85} aria-hidden="true" />
                </button>
              )}
              {samlEnabled && (
                <button
                  type="button"
                  className={
                    authConfig.oidcEnabled
                      ? 'btn login-sso-btn login-sso-btn--secondary'
                      : 'btn btn--primary login-sso-btn'
                  }
                  onClick={handleSamlLogin}
                >
                  <Building2 size={16} strokeWidth={1.85} aria-hidden="true" />
                  <span>{samlLabel}</span>
                  <ArrowRight size={15} strokeWidth={1.85} aria-hidden="true" />
                </button>
              )}
              <p className="login-sso-hint">{t.login.ssoHint}</p>
            </div>
          )}

          {hasSso && authConfig.apiKeyFallbackEnabled && (
            <div className="login-divider" aria-hidden="true">
              <span>{t.login.orDivider}</span>
            </div>
          )}

          {authConfig.apiKeyFallbackEnabled && (
            <div className="login-apikey-section">
              <button
                type="button"
                className="login-accordion-trigger"
                aria-expanded={apiKeyExpanded}
                onClick={() => setApiKeyExpanded((prev) => !prev)}
              >
                <span className="login-accordion-trigger__left">
                  <KeyRound size={14} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.login.apiKeyToggle}</span>
                </span>
                <span className="login-accordion-trigger__right">
                  <span className="tag login-accordion-badge">{t.login.apiKeyBadge}</span>
                  {apiKeyExpanded ? (
                    <ChevronDown size={14} strokeWidth={1.75} aria-hidden="true" />
                  ) : (
                    <ChevronRight size={14} strokeWidth={1.75} aria-hidden="true" />
                  )}
                </span>
              </button>

              {apiKeyExpanded && (
                <form className="login-apikey-form" onSubmit={handleSubmitApiKey}>
                  <div className="params-group">
                    <label htmlFor="login-base-url" className="params-label">
                      {t.connect.baseUrlLabel}
                    </label>
                    <input
                      id="login-base-url"
                      type="url"
                      className="input mono"
                      value={baseUrl}
                      onChange={(e) => setBaseUrl(e.target.value)}
                      placeholder={t.connect.baseUrlPlaceholder}
                      disabled={verifying}
                      required
                    />
                  </div>

                  <div className="params-group">
                    <label htmlFor="login-api-key" className="params-label">
                      {t.connect.apiKeyLabel}
                    </label>
                    <div className="password-field">
                      <input
                        id="login-api-key"
                        type={showKey ? 'text' : 'password'}
                        className="input mono password-field__input"
                        value={apiKey}
                        onChange={(e) => {
                          setApiKey(e.target.value);
                          if (keyError) setKeyError(null);
                        }}
                        placeholder={t.connect.apiKeyPlaceholder}
                        autoComplete="off"
                        disabled={verifying}
                        required
                      />
                      <button
                        type="button"
                        className="password-field__toggle"
                        onClick={() => setShowKey((v) => !v)}
                        aria-label={showKey ? t.login.hideKey : t.login.showKey}
                      >
                        {showKey ? (
                          <EyeOff size={14} strokeWidth={1.75} aria-hidden="true" />
                        ) : (
                          <Eye size={14} strokeWidth={1.75} aria-hidden="true" />
                        )}
                      </button>
                    </div>
                  </div>

                  {keyError && (
                    <div className="msg-error" role="alert">
                      {keyError}
                    </div>
                  )}

                  <button
                    type="submit"
                    className={
                      hasSso
                        ? 'btn login-submit-btn'
                        : 'btn btn--primary login-submit-btn'
                    }
                    disabled={verifying || !apiKey.trim()}
                  >
                    <span>{verifying ? t.login.apiKeyVerifying : t.login.apiKeySubmit}</span>
                  </button>
                </form>
              )}
            </div>
          )}

          <div className="login-card__footnote">
            <ShieldCheck size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.login.footnote}</span>
          </div>
        </section>
      </main>
    </div>
  );
}
