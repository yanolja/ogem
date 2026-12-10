import host from '@host';
import type { HostContextInfo } from '../integration/types';
import type { AuthMode, Locale, StandaloneConfig } from '../types';

const STANDALONE_STORAGE_KEY = 'ogem_backoffice_standalone_v1';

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

/** True when the page runs inside a host console (see src/integration). */
export function isEmbeddedInHost(): boolean {
  return host.isEmbedded();
}

/** The host console's name, '' when standalone. */
export const HOST_NAME = host.name;

/** Host console URL for the standalone connect dialog, or ''. */
export const CONSOLE_URL = host.consoleUrl;

/** The API gateway in front of this Ogem, or null. */
export const GATEWAY = host.gateway;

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
  if (isEmbeddedInHost() || typeof window === 'undefined') {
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
  if (isEmbeddedInHost() || typeof window === 'undefined') {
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
  if (isEmbeddedInHost() || typeof window === 'undefined') {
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
  if (mode === 'host') {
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

/** Waits for the host console's context; standalone answers at once. */
export async function initializeHostContext(): Promise<HostContextInfo> {
  if (!host.isEmbedded()) {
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
  return host.init();
}

/** Headers that authenticate API calls for the host console's user. */
export function getHostAuthHeaders(forceRefresh = false): Promise<Record<string, string>> {
  return host.authHeaders(forceRefresh);
}

/** Where chat requests go when embedded (the gateway), or null for this origin. */
export function embeddedChatUrl(): string | null {
  return host.embeddedChatUrl();
}
