import {
  getBackofficeAuth,
  getBackofficeToken,
  getLocale,
  notifyInitError,
  refreshBackofficeToken,
  waitForContext,
} from '@yanolja-next/next-hub-bo-sdk';
import type { AuthMode, Locale, NextHubContextInfo, StandaloneConfig } from '../types';

const STANDALONE_STORAGE_KEY = 'ogem_backoffice_standalone_v1';
const TOKEN_REFRESH_SKEW_MS = 30_000;

function resolveDefaultOgemBaseUrl(): string {
  const fromEnv = (import.meta.env.VITE_OGEM_BASE_URL || '').trim();
  if (fromEnv) {
    return fromEnv.replace(/\/+$/, '');
  }
  if (
    typeof window !== 'undefined' &&
    window.location &&
    (window.location.protocol === 'http:' || window.location.protocol === 'https:')
  ) {
    return window.location.origin.replace(/\/+$/, '');
  }
  return 'http://localhost:8080';
}

export const DEFAULT_OGEM_BASE_URL = resolveDefaultOgemBaseUrl();

export const DEFAULT_NEXTHUB_API_URL = (
  import.meta.env.VITE_NEXTHUB_API_URL || ''
).replace(/\/+$/, '');

export const CONSOLE_URL = (import.meta.env.VITE_CONSOLE_URL || '').trim().replace(/\/+$/, '');

export const SERVICE_NAME = (import.meta.env.VITE_SERVICE_NAME || 'ogem').trim();

export const CONSOLE_ORIGINS: string[] = (import.meta.env.VITE_CONSOLE_ORIGINS || '')
  .split(',')
  .map((origin) => origin.trim())
  .filter(Boolean);

export function isInNextHubIframe(): boolean {
  if (typeof window === 'undefined') {
    return false;
  }
  try {
    return window.self !== window.top;
  } catch {
    return true;
  }
}

export function detectBrowserLocale(): Locale {
  if (typeof navigator === 'undefined') {
    return 'ko';
  }
  const lang = (navigator.language || '').toLowerCase();
  return lang.startsWith('en') ? 'en' : 'ko';
}

export function normalizeBaseUrl(raw: string): string {
  return raw.trim().replace(/\/+$/, '');
}

export function loadStandaloneConfig(): StandaloneConfig {
  if (isInNextHubIframe() || typeof window === 'undefined') {
    return { baseUrl: DEFAULT_OGEM_BASE_URL, apiKey: '' };
  }
  try {
    const raw = window.sessionStorage.getItem(STANDALONE_STORAGE_KEY);
    if (!raw) {
      return { baseUrl: DEFAULT_OGEM_BASE_URL, apiKey: '' };
    }
    const parsed = JSON.parse(raw) as Partial<StandaloneConfig>;
    return {
      baseUrl: normalizeBaseUrl(parsed.baseUrl || DEFAULT_OGEM_BASE_URL),
      apiKey: typeof parsed.apiKey === 'string' ? parsed.apiKey : '',
    };
  } catch {
    return { baseUrl: DEFAULT_OGEM_BASE_URL, apiKey: '' };
  }
}

export function saveStandaloneConfig(config: StandaloneConfig): void {
  if (isInNextHubIframe() || typeof window === 'undefined') {
    return;
  }
  try {
    const clean: StandaloneConfig = {
      baseUrl: normalizeBaseUrl(config.baseUrl || DEFAULT_OGEM_BASE_URL),
      apiKey: config.apiKey.trim(),
    };
    window.sessionStorage.setItem(STANDALONE_STORAGE_KEY, JSON.stringify(clean));
  } catch {
    // Ignore storage quota / privacy mode errors
  }
}

export function clearStandaloneConfig(): void {
  if (isInNextHubIframe() || typeof window === 'undefined') {
    return;
  }
  try {
    window.sessionStorage.removeItem(STANDALONE_STORAGE_KEY);
  } catch {
    // Ignore storage errors
  }
}

export function resolveActiveBaseUrl(
  mode: AuthMode,
  standaloneConfig: StandaloneConfig,
): string {
  if (mode === 'nexthub') {
    return DEFAULT_OGEM_BASE_URL;
  }
  if (mode === 'oidc') {
    if (
      typeof window !== 'undefined' &&
      window.location &&
      (window.location.protocol === 'http:' || window.location.protocol === 'https:')
    ) {
      return window.location.origin.replace(/\/+$/, '');
    }
    return DEFAULT_OGEM_BASE_URL;
  }
  return normalizeBaseUrl(standaloneConfig.baseUrl || DEFAULT_OGEM_BASE_URL);
}

export async function initializeNextHubContext(): Promise<NextHubContextInfo> {
  if (!isInNextHubIframe()) {
    return {
      mode: 'standalone',
      ready: true,
      projectId: null,
      userId: null,
      projectRoles: [],
      locale: detectBrowserLocale(),
      initError: null,
    };
  }

  try {
    await waitForContext(CONSOLE_ORIGINS, 10_000);
    const sdkLocale = getLocale();
    const locale: Locale = sdkLocale === 'en' ? 'en' : 'ko';
    const auth = getBackofficeAuth();
    return {
      mode: 'nexthub',
      ready: true,
      projectId: auth.projectId || null,
      userId: auth.userId || null,
      projectRoles: auth.projectRoles || [],
      locale,
      initError: null,
    };
  } catch (err) {
    const message =
      err instanceof Error ? err.message : 'Failed to initialize NEXT Hub Console context';
    try {
      notifyInitError(message, CONSOLE_ORIGINS);
    } catch {
      // Ignore postMessage failure when parent is unreachable
    }
    return {
      mode: 'nexthub',
      ready: false,
      projectId: null,
      userId: null,
      projectRoles: [],
      locale: 'ko',
      initError: message,
    };
  }
}

export async function getNextHubAuthHeaders(forceRefresh = false): Promise<Record<string, string>> {
  let tokenCtx = forceRefresh ? await refreshBackofficeToken() : getBackofficeToken();
  const expiresAt = Date.parse(tokenCtx.backofficeTokenExpiresAt);
  if (
    !forceRefresh &&
    Number.isFinite(expiresAt) &&
    expiresAt <= Date.now() + TOKEN_REFRESH_SKEW_MS
  ) {
    tokenCtx = await refreshBackofficeToken();
  }
  const auth = getBackofficeAuth();
  const headers: Record<string, string> = {
    Authorization: `Bearer ${tokenCtx.backofficeToken}`,
  };
  if (auth.projectId) {
    headers['X-NEXTHUB-CLIENT-PROJECT-ID'] = auth.projectId;
  }
  return headers;
}
