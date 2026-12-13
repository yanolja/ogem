import type { AuthConfig, AuthUser } from '../types';

export type { AuthConfig };

const DEFAULT_AUTH_CONFIG: AuthConfig = {
  oidcEnabled: false,
  providerName: 'SSO',
  loginUrl: '/auth/login',
  logoutUrl: '/auth/logout',
  apiKeyFallbackEnabled: true,
  samlEnabled: false,
  samlProviderName: 'SAML SSO',
  samlLoginUrl: '/auth/saml/login',
  samlMetadataUrl: '/auth/saml/metadata',
};

export async function fetchAuthConfig(baseUrl?: string): Promise<AuthConfig> {
  try {
    const cleanBase = baseUrl?.trim().replace(/\/+$/, '') || '';
    const url = cleanBase ? `${cleanBase}/auth/config` : '/auth/config';
    const res = await fetch(url, {
      method: 'GET',
      credentials: 'same-origin',
      headers: { Accept: 'application/json' },
    });
    if (!res.ok) {
      return DEFAULT_AUTH_CONFIG;
    }
    const raw = (await res.json()) as Record<string, unknown>;
    const body = (raw.data && typeof raw.data === 'object' ? raw.data : raw) as Record<
      string,
      unknown
    >;

    const oidcEnabled = Boolean(
      body.oidc_enabled ?? body.oidcEnabled ?? body.sso_enabled ?? body.enabled ?? false,
    );
    const providerName =
      typeof body.provider_name === 'string' && body.provider_name.trim()
        ? body.provider_name.trim()
        : typeof body.providerName === 'string' && body.providerName.trim()
          ? body.providerName.trim()
          : 'SSO';
    const loginUrl =
      typeof body.login_url === 'string' && body.login_url.trim()
        ? body.login_url.trim()
        : typeof body.loginUrl === 'string' && body.loginUrl.trim()
          ? body.loginUrl.trim()
          : '/auth/login';
    const logoutUrl =
      typeof body.logout_url === 'string' && body.logout_url.trim()
        ? body.logout_url.trim()
        : typeof body.logoutUrl === 'string' && body.logoutUrl.trim()
          ? body.logoutUrl.trim()
          : '/auth/logout';
    const apiKeyFallbackEnabled =
      body.api_key_fallback === false || body.allow_api_key === false ? false : true;
    const samlEnabled = Boolean(body.saml_enabled ?? body.samlEnabled ?? false);
    const samlProviderName =
      typeof body.saml_provider_name === 'string' && body.saml_provider_name.trim()
        ? body.saml_provider_name.trim()
        : typeof body.samlProviderName === 'string' && body.samlProviderName.trim()
          ? body.samlProviderName.trim()
          : 'SAML SSO';
    const samlLoginUrl =
      typeof body.saml_login_url === 'string' && body.saml_login_url.trim()
        ? body.saml_login_url.trim()
        : typeof body.samlLoginUrl === 'string' && body.samlLoginUrl.trim()
          ? body.samlLoginUrl.trim()
          : '/auth/saml/login';
    const samlMetadataUrl =
      typeof body.saml_metadata_url === 'string' && body.saml_metadata_url.trim()
        ? body.saml_metadata_url.trim()
        : typeof body.samlMetadataUrl === 'string' && body.samlMetadataUrl.trim()
          ? body.samlMetadataUrl.trim()
          : '/auth/saml/metadata';

    return {
      oidcEnabled,
      providerName,
      loginUrl,
      logoutUrl,
      apiKeyFallbackEnabled,
      samlEnabled,
      samlProviderName,
      samlLoginUrl,
      samlMetadataUrl,
    };
  } catch {
    return DEFAULT_AUTH_CONFIG;
  }
}

const ADMIN_ACCESS_PERMISSIONS = [
  'keys:read',
  'orgs:read',
  'teams:read',
  'users:read',
  'spend:read',
  'audit:read',
  'diagnostics:read',
  'oauth:manage',
  'config:read',
  'config:reload',
] as const;

const ADMIN_ACCESS_ROLES = new Set([
  'platform_admin',
  'org_admin',
  'team_admin',
  'auditor',
]);

function normalizeStringArray(value: unknown): string[] {
  if (!Array.isArray(value)) return [];
  return value
    .filter((v): v is string => typeof v === 'string')
    .map((v) => v.trim())
    .filter(Boolean);
}

export function getEffectiveRole(user: AuthUser | null): string {
  if (!user) return '';
  const rbac = user.rbacRole?.trim();
  if (rbac) return rbac;
  const role = user.role?.trim();
  if (role && role !== 'virtual_key' && role !== 'master') return role;
  if (role === 'master') return 'platform_admin';
  return role || '';
}

export function hasPermission(user: AuthUser | null, permission: string): boolean {
  if (!user) return false;
  const perms = user.permissions;
  if (perms && perms.length > 0) {
    return perms.includes('*') || perms.includes(permission);
  }
  const effective = getEffectiveRole(user);
  return effective === 'platform_admin';
}

export function hasAnyPermission(user: AuthUser | null, permissions: readonly string[]): boolean {
  return permissions.some((p) => hasPermission(user, p));
}

export function canAccessAdmin(user: AuthUser | null): boolean {
  if (!user) return false;
  const effectiveRole = getEffectiveRole(user).toLowerCase();
  if (effectiveRole && ADMIN_ACCESS_ROLES.has(effectiveRole)) {
    return true;
  }
  return hasAnyPermission(user, ADMIN_ACCESS_PERMISSIONS);
}

export async function fetchAuthMe(
  apiKey?: string,
  baseUrl?: string,
): Promise<AuthUser | null> {
  try {
    const cleanKey = apiKey?.trim() || '';
    const cleanBase = baseUrl?.trim().replace(/\/+$/, '') || '';
    const url = cleanBase ? `${cleanBase}/auth/me` : '/auth/me';
    const headers: Record<string, string> = { Accept: 'application/json' };
    if (cleanKey) {
      headers.Authorization = `Bearer ${cleanKey}`;
    }

    const res = await fetch(url, {
      method: 'GET',
      credentials: 'same-origin',
      headers,
    });
    if (!res.ok) {
      return null;
    }
    const raw = (await res.json()) as Record<string, unknown>;
    if (raw.authenticated === false) {
      return null;
    }

    const candidate = (
      raw.user && typeof raw.user === 'object'
        ? raw.user
        : raw.data && typeof raw.data === 'object'
          ? (raw.data as Record<string, unknown>).user &&
            typeof (raw.data as Record<string, unknown>).user === 'object'
            ? (raw.data as Record<string, unknown>).user
            : raw.data
          : raw
    ) as Record<string, unknown>;

    const id = typeof candidate.id === 'string' ? candidate.id.trim() : undefined;
    const sub = typeof candidate.sub === 'string' ? candidate.sub.trim() : '';
    const email = typeof candidate.email === 'string' ? candidate.email.trim() : undefined;
    const name = typeof candidate.name === 'string' ? candidate.name.trim() : undefined;
    const orgId =
      typeof candidate.org_id === 'string'
        ? candidate.org_id.trim()
        : typeof candidate.orgId === 'string'
          ? candidate.orgId.trim()
          : undefined;
    const teamId =
      typeof candidate.team_id === 'string'
        ? candidate.team_id.trim()
        : typeof candidate.teamId === 'string'
          ? candidate.teamId.trim()
          : undefined;
    const projectId =
      typeof candidate.project_id === 'string'
        ? candidate.project_id.trim()
        : typeof candidate.projectId === 'string'
          ? candidate.projectId.trim()
          : undefined;

    const topRole = typeof raw.role === 'string' ? raw.role.trim() : undefined;
    const candidateRbacRole =
      typeof candidate.rbac_role === 'string'
        ? candidate.rbac_role.trim()
        : typeof candidate.rbacRole === 'string'
          ? candidate.rbacRole.trim()
          : undefined;
    const candidateRole =
      typeof candidate.role === 'string' ? candidate.role.trim() : undefined;

    const rbacRole = candidateRbacRole || topRole || undefined;
    const role = topRole || candidateRbacRole || candidateRole || undefined;

    const topPermissions = normalizeStringArray(raw.permissions);
    const candidatePermissions = normalizeStringArray(candidate.permissions);
    const permissions = topPermissions.length > 0 ? topPermissions : candidatePermissions;

    const groups = normalizeStringArray(candidate.groups ?? raw.groups);
    const authMethod =
      typeof candidate.auth_method === 'string'
        ? candidate.auth_method.trim()
        : typeof candidate.authMethod === 'string'
          ? candidate.authMethod.trim()
          : typeof raw.auth_method === 'string'
            ? raw.auth_method.trim()
            : undefined;

    if (!sub && !id && !email && !name && !role) {
      return null;
    }

    return {
      id,
      sub: sub || id || email || name || 'user',
      email,
      name,
      orgId: orgId || undefined,
      teamId: teamId || undefined,
      projectId: projectId || undefined,
      role,
      rbacRole,
      permissions,
      groups: groups.length > 0 ? groups : undefined,
      authMethod,
    };
  } catch {
    return null;
  }
}

export async function logoutOidcSession(logoutUrl = '/auth/logout'): Promise<void> {
  const path = logoutUrl.startsWith('/') ? logoutUrl : `/${logoutUrl}`;
  try {
    await fetch(path, {
      method: 'POST',
      credentials: 'same-origin',
    });
  } catch {
    // Best-effort cookie invalidation
  }
}

export async function verifyApiKeyConnection(
  baseUrl: string,
  apiKey: string,
): Promise<{ ok: true } | { ok: false; message: string; status: number }> {
  const cleanBase = baseUrl.trim().replace(/\/+$/, '');
  const cleanKey = apiKey.trim();
  if (!cleanKey) {
    return { ok: false, message: 'API key is required.', status: 400 };
  }
  try {
    const res = await fetch(`${cleanBase}/api/v1/models`, {
      method: 'GET',
      credentials: 'same-origin',
      headers: {
        Authorization: `Bearer ${cleanKey}`,
        Accept: 'application/json',
      },
    });
    if (res.ok) {
      return { ok: true };
    }
    let detail = `HTTP ${res.status} ${res.statusText}`;
    try {
      const errBody = (await res.json()) as {
        error?: { message?: string } | string;
        message?: string;
      };
      if (typeof errBody.error === 'string' && errBody.error) {
        detail = errBody.error;
      } else if (errBody.error && typeof errBody.error === 'object' && errBody.error.message) {
        detail = errBody.error.message;
      } else if (errBody.message) {
        detail = errBody.message;
      }
    } catch {
      // keep HTTP status fallback
    }
    return { ok: false, message: detail, status: res.status };
  } catch (err) {
    return {
      ok: false,
      message: err instanceof Error ? err.message : 'Unable to reach gateway endpoint.',
      status: 0,
    };
  }
}

export function consumeAuthErrorFromUrl(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    const url = new URL(window.location.href);
    const err = url.searchParams.get('auth_error') || url.searchParams.get('error');
    if (!err) return null;
    url.searchParams.delete('auth_error');
    url.searchParams.delete('error');
    const cleanUrl = `${url.pathname}${url.search}${url.hash}`;
    window.history.replaceState({}, '', cleanUrl);
    return err;
  } catch {
    return null;
  }
}

export function getUserInitials(user: AuthUser): string {
  const source = (user.name || user.email || user.sub || 'U').trim();
  if (source.includes('@')) {
    const local = source.split('@')[0] || 'U';
    const parts = local.split(/[._-]+/).filter(Boolean);
    if (parts.length >= 2) {
      return `${parts[0][0]}${parts[1][0]}`.toUpperCase();
    }
    return local.slice(0, 2).toUpperCase();
  }
  const words = source.split(/\s+/).filter(Boolean);
  if (words.length >= 2) {
    return `${words[0][0]}${words[1][0]}`.toUpperCase();
  }
  return source.slice(0, 2).toUpperCase();
}
