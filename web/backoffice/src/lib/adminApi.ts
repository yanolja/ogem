import { ApiError, type ApiClientContext, readableErrorMessage } from './api';
import { getHostAuthHeaders, resolveActiveBaseUrl } from './host';

// ============================================================================
// Virtual Keys
// ============================================================================

export interface KeyUsageStats {
  total_tokens: number;
  total_requests: number;
  total_cost: number;
  last_used?: string | null;
}

export interface AdminKeyItem {
  id: string;
  key: string;
  virtual_key?: string;
  key_prefix?: string;
  name: string;
  description?: string;
  org_id?: string;
  team_id?: string;
  user_id?: string;
  models?: string[];
  max_tokens?: number | null;
  max_requests?: number | null;
  max_rpm?: number | null;
  max_tpm?: number | null;
  budget?: number | null;
  budget_duration?: number | string;
  budget_reset_at?: string | null;
  soft_budget_pct?: number;
  metadata?: Record<string, string>;
  created_at: string;
  expires_at?: string | null;
  is_active: boolean;
  blocked?: boolean;
  blocked_reason?: string;
  usage_stats?: KeyUsageStats | null;
  used?: number;
  requests?: number;
  last_used?: string | null;
}

export interface AdminKeyFilters {
  org_id?: string;
  team_id?: string;
  user_id?: string;
}

export interface CreateAdminKeyPayload {
  name: string;
  description?: string;
  org_id?: string;
  team_id?: string;
  user_id?: string;
  models?: string[];
  budget?: number;
  /** Friendly duration ('daily' | 'weekly' | 'monthly' | '24h' | Go duration) or nanoseconds */
  budget_duration?: string | number;
  soft_budget_pct?: number;
  max_rpm?: number;
  max_tpm?: number;
  max_tokens?: number;
  max_requests?: number;
  expires_at?: string;
  metadata?: Record<string, string>;
}

export interface UpdateAdminKeyPayload {
  name?: string;
  description?: string;
  org_id?: string;
  team_id?: string;
  user_id?: string;
  models?: string[];
  budget?: number | null;
  budget_duration?: string;
  soft_budget_pct?: number;
  max_rpm?: number | null;
  max_tpm?: number | null;
  is_active?: boolean;
  expires_at?: string | null;
}

// ============================================================================
// Organizations, Teams & Users
// ============================================================================

export interface PaginatedResponse<T> {
  durable: boolean;
  data: T[];
  total: number;
  limit: number;
  offset: number;
}

export interface AdminOrganization {
  id: string;
  name: string;
  slug: string;
  description?: string;
  budget_usd?: number | null;
  budget_duration?: string;
  budget_reset_at?: string | null;
  soft_budget_pct?: number;
  spent_usd: number;
  allowed_models?: string[];
  metadata?: Record<string, string>;
  status: string;
  created_at: string;
  updated_at: string;
}

export interface OrgPayload {
  name?: string;
  slug?: string;
  description?: string;
  budget_usd?: number;
  budget_duration?: string;
  soft_budget_pct?: number;
  allowed_models?: string[];
  status?: string;
}

export interface AdminTeam {
  id: string;
  org_id?: string;
  name: string;
  description?: string;
  budget_usd?: number | null;
  budget_duration?: string;
  budget_reset_at?: string | null;
  soft_budget_pct?: number;
  spent_usd: number;
  max_rpm?: number | null;
  max_tpm?: number | null;
  allowed_models?: string[];
  metadata?: Record<string, string>;
  status: string;
  created_at: string;
  updated_at: string;
}

export interface TeamPayload {
  org_id?: string;
  name?: string;
  description?: string;
  budget_usd?: number;
  budget_duration?: string;
  soft_budget_pct?: number;
  max_rpm?: number;
  max_tpm?: number;
  allowed_models?: string[];
  status?: string;
}

export interface AdminUser {
  id: string;
  org_id?: string;
  team_id?: string;
  email: string;
  name: string;
  role: string;
  sso_sub?: string;
  budget_usd?: number | null;
  budget_duration?: string;
  budget_reset_at?: string | null;
  spent_usd: number;
  status: string;
  metadata?: Record<string, string>;
  created_at: string;
  updated_at: string;
}

export interface UserPayload {
  org_id?: string;
  team_id?: string;
  email?: string;
  name?: string;
  role?: string;
  sso_sub?: string;
  budget_usd?: number;
  budget_duration?: string;
  status?: string;
}

// ============================================================================
// Spend Logs & Aggregations
// ============================================================================

export type SpendGroupBy = 'day' | 'model' | 'provider' | 'team' | 'org' | 'key' | 'user';

export interface SpendLogEntry {
  id: string;
  request_id: string;
  timestamp: string;
  org_id?: string;
  team_id?: string;
  user_id?: string;
  key_id?: string;
  key_name?: string;
  provider: string;
  region?: string;
  model: string;
  requested_model?: string;
  endpoint?: string;
  status_code: number;
  latency_ms: number;
  ttft_ms?: number;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  cached_tokens?: number;
  cost_usd: number;
  cache_hit: boolean;
  stream: boolean;
  error_msg?: string;
}

export interface SpendFilters {
  start?: string;
  end?: string;
  org_id?: string;
  team_id?: string;
  user_id?: string;
  key_id?: string;
  provider?: string;
  model?: string;
  status_code?: number;
  cache_hit?: boolean;
  limit?: number;
  offset?: number;
}

export interface SpendBucket {
  group_key: string;
  request_count: number;
  error_count: number;
  cache_hits: number;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  cached_tokens: number;
  cost_usd: number;
  avg_latency_ms: number;
}

export interface SpendAggregateResponse {
  durable: boolean;
  group_by?: string;
  total_requests: number;
  error_count: number;
  cache_hits: number;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  cached_tokens: number;
  total_cost_usd: number;
  avg_latency_ms: number;
  buckets?: SpendBucket[];
}

// ============================================================================
// Tamper-Evident Audit Logs
// ============================================================================

export interface AuditLogEntry {
  id: string;
  seq: number;
  timestamp: string;
  event_type: string;
  category: string;
  severity: string;
  actor_id?: string;
  actor_email?: string;
  actor_role?: string;
  action?: string;
  resource_type?: string;
  resource_id?: string;
  org_id?: string;
  team_id?: string;
  ip_address?: string;
  user_agent?: string;
  request_id?: string;
  result?: string;
  before_json?: string;
  after_json?: string;
  details_json?: string;
  prev_hash: string;
  entry_hash: string;
}

export interface AuditFilters {
  start?: string;
  end?: string;
  event_type?: string;
  category?: string;
  severity?: string;
  actor_id?: string;
  actor_email?: string;
  action?: string;
  resource_type?: string;
  resource_id?: string;
  org_id?: string;
  team_id?: string;
  result?: string;
  limit?: number;
  offset?: number;
}

export interface AuditVerifyResponse {
  durable: boolean;
  valid: boolean;
  entries_checked: number;
  first_broken_id?: string;
  first_broken_seq?: number;
  last_hash?: string;
  reason?: string;
}

// ============================================================================
// Operations: Pricing, Cooldowns, Payload Rules, Diagnostics, OAuth Pool
// ============================================================================

export interface RemotePricingStatus {
  enabled: boolean;
  url: string;
  last_sync_time?: string;
  last_attempt_time?: string;
  etag?: string;
  last_modified?: string;
  model_count: number;
  catalog_model_count: number;
  last_error?: string;
  sync_count: number;
  not_modified_count: number;
  running: boolean;
}

export interface CooldownSnapshot {
  scope: 'model' | 'account' | string;
  provider: string;
  region: string;
  model?: string;
  account_id?: string;
  until: string;
  remaining: number; // Go time.Duration nanoseconds
  consecutive_failures: number;
  reason?: string;
}

export interface CooldownsResponse {
  count: number;
  cooldowns: CooldownSnapshot[];
}

export interface PayloadRuleCondition {
  path: string;
  exists?: boolean;
  equals?: unknown;
  contains?: string;
  regex?: string;
}

export interface PayloadRule {
  name?: string;
  type?: string;
  enabled?: boolean;
  models?: string[];
  protocols?: string[];
  providers?: string[];
  direction?: string;
  headers?: Record<string, string>;
  when?: PayloadRuleCondition[];
  params?: Record<string, unknown>;
  path?: string;
  paths?: string[];
  value?: unknown;
  pattern?: string;
}

export interface PayloadRulesConfig {
  enabled?: boolean;
  default?: PayloadRule[];
  override?: PayloadRule[];
  replace?: PayloadRule[];
  filter?: PayloadRule[];
  rules?: PayloadRule[];
}

export interface PayloadRulesResponse {
  enabled: boolean;
  rule_count: number;
  config?: PayloadRulesConfig;
}

export interface DiagnosticsSpoolStats {
  enabled: boolean;
  entries: number;
  disk_bytes: number;
  max_entries: number;
  max_disk_bytes: number;
  capture_all: boolean;
}

export interface DiagnosticsWireSummary {
  request_id: string;
  timestamp: string;
  method: string;
  path: string;
  provider?: string;
  model?: string;
  status_code: number;
  latency_ms: number;
  error?: string;
  size_bytes: number;
}

export interface DiagnosticsSpoolListResponse {
  enabled: boolean;
  stats: DiagnosticsSpoolStats;
  data: DiagnosticsWireSummary[];
}

export interface DiagnosticsWireRecord {
  request_id: string;
  timestamp: string;
  method: string;
  path: string;
  provider?: string;
  model?: string;
  status_code: number;
  latency_ms: number;
  request_headers?: Record<string, string[]>;
  request_body?: string;
  response_headers?: Record<string, string[]>;
  response_body?: string;
  error?: string;
  truncated?: boolean;
}

export type OAuthProviderType = 'claude' | 'codex' | 'copilot' | 'gemini';

export interface OAuthProviderHealth {
  provider: OAuthProviderType | string;
  endpoint_name: string;
  total: number;
  active: number;
  cooling_down: number;
  expired: number;
  disabled: number;
  error: number;
}

export interface OAuthPoolStatus {
  enabled: boolean;
  selection_strategy?: string;
  refresh_ahead?: string;
  cooldown_default?: string;
  total_accounts: number;
  active_accounts: number;
  cooling_down_accounts?: number;
  expired_accounts?: number;
  disabled_accounts?: number;
  error_accounts?: number;
  providers: Record<string, OAuthProviderHealth>;
}

export interface OAuthCooldownInfo {
  model: string;
  until: string;
  reason?: string;
}

export interface OAuthPublicAccount {
  id: string;
  provider: OAuthProviderType | string;
  email?: string;
  label?: string;
  expires_at?: string;
  copilot_expires_at?: string;
  scopes?: string[];
  proxy_url?: string;
  priority: number;
  weight: number;
  enabled: boolean;
  status: 'active' | 'cooling_down' | 'expired' | 'disabled' | 'error' | string;
  last_error?: string;
  last_refreshed_at?: string;
  created_at?: string;
  updated_at?: string;
  has_refresh_token: boolean;
  model_cooldowns?: OAuthCooldownInfo[];
}

export interface OAuthAccountsResponse {
  enabled: boolean;
  accounts: OAuthPublicAccount[];
  total: number;
}

export interface OAuthPKCESession {
  session_id: string;
  provider: OAuthProviderType | string;
  flow_type: string;
  authorize_url: string;
  state: string;
  redirect_uri: string;
  expires_at: string;
  loopback_active?: boolean;
}

export interface OAuthDeviceSession {
  session_id: string;
  provider: OAuthProviderType | string;
  flow_type: string;
  user_code: string;
  verification_uri: string;
  verification_uri_complete?: string;
  expires_at: string;
  interval: number;
}

export interface OAuthCompleteResult {
  status: 'completed' | 'authorization_pending' | 'slow_down' | string;
  account?: OAuthPublicAccount;
  interval?: number;
}

// ============================================================================
// Duration & Formatting Helpers
// ============================================================================

const NS_PER_SECOND = 1_000_000_000;
const NS_PER_HOUR = 3600 * NS_PER_SECOND;
const NS_PER_DAY = 24 * NS_PER_HOUR;

export function parseBudgetDurationToNs(raw?: string | number): number | undefined {
  if (raw === undefined || raw === null || raw === '') return undefined;
  if (typeof raw === 'number') {
    return Number.isFinite(raw) && raw > 0 ? Math.round(raw) : undefined;
  }
  const s = raw.trim().toLowerCase();
  if (!s || s === 'none') return undefined;
  if (s === 'daily' || s === '24h' || s === '1d') return NS_PER_DAY;
  if (s === 'weekly' || s === '7d' || s === '168h') return 7 * NS_PER_DAY;
  if (s === 'monthly' || s === '30d' || s === '720h') return 30 * NS_PER_DAY;
  const hMatch = s.match(/^(\d+)h$/);
  if (hMatch) return Number(hMatch[1]) * NS_PER_HOUR;
  const dMatch = s.match(/^(\d+)d$/);
  if (dMatch) return Number(dMatch[1]) * NS_PER_DAY;
  const mMatch = s.match(/^(\d+)m$/);
  if (mMatch) return Number(mMatch[1]) * 60 * NS_PER_SECOND;
  return undefined;
}

export function budgetDurationToGoString(raw?: string): string | undefined {
  if (!raw) return undefined;
  const s = raw.trim().toLowerCase();
  if (!s || s === 'none') return '0s';
  if (s === 'daily' || s === '1d') return '24h';
  if (s === 'weekly' || s === '7d') return '168h';
  if (s === 'monthly' || s === '30d') return '720h';
  return s;
}

export function formatBudgetDurationLabel(value?: number | string): string {
  if (value === undefined || value === null || value === '' || value === 0) return '';
  if (typeof value === 'string') {
    const s = value.trim().toLowerCase();
    if (s === '24h' || s === '1d' || s === 'daily') return 'daily';
    if (s === '168h' || s === '7d' || s === 'weekly') return 'weekly';
    if (s === '720h' || s === '30d' || s === 'monthly') return 'monthly';
    return value;
  }
  if (!Number.isFinite(value) || value <= 0) return '';
  const hours = Math.round(value / NS_PER_HOUR);
  if (hours === 24) return 'daily';
  if (hours === 168) return 'weekly';
  if (hours === 720) return 'monthly';
  if (hours >= 24 && hours % 24 === 0) return `${hours / 24}d`;
  if (hours >= 1) return `${hours}h`;
  const mins = Math.max(1, Math.round(value / (60 * NS_PER_SECOND)));
  return `${mins}m`;
}

export function formatRemainingTtl(remainingNs?: number, untilIso?: string): string {
  let seconds = 0;
  if (typeof remainingNs === 'number' && Number.isFinite(remainingNs) && remainingNs > 0) {
    seconds = Math.ceil(remainingNs / NS_PER_SECOND);
  } else if (untilIso) {
    const deltaMs = new Date(untilIso).getTime() - Date.now();
    if (deltaMs > 0) seconds = Math.ceil(deltaMs / 1000);
  }
  if (seconds <= 0) return '0s';
  if (seconds < 60) return `${seconds}s`;
  const mins = Math.floor(seconds / 60);
  const remSec = seconds % 60;
  if (mins < 60) return remSec > 0 ? `${mins}m ${remSec}s` : `${mins}m`;
  const hrs = Math.floor(mins / 60);
  const remMin = mins % 60;
  return remMin > 0 ? `${hrs}h ${remMin}m` : `${hrs}h`;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
}

// ============================================================================
// Core CSRF-Safe Admin Transport
// ============================================================================

const MUTATING_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE']);

function buildAdminUrl(ctx: ApiClientContext, path: string): string {
  const normalizedPath = path.startsWith('/') ? path : `/${path}`;
  if (ctx.mode === 'oidc') {
    return normalizedPath;
  }
  const base = resolveActiveBaseUrl(ctx.mode, ctx.standaloneConfig);
  return `${base}${normalizedPath}`;
}

async function buildAdminHeaders(
  ctx: ApiClientContext,
  method: string,
  forceRefresh = false,
): Promise<Headers> {
  const headers = new Headers();
  headers.set('Accept', 'application/json');

  if (MUTATING_METHODS.has(method.toUpperCase())) {
    headers.set('X-Requested-With', 'XMLHttpRequest');
    headers.set('Content-Type', 'application/json');
  }

  if (ctx.mode === 'host') {
    const hostHeaders = await getHostAuthHeaders(forceRefresh);
    for (const [k, v] of Object.entries(hostHeaders)) {
      headers.set(k, v);
    }
  } else if (ctx.mode === 'apikey') {
    const key = ctx.standaloneConfig.apiKey.trim();
    if (key) {
      headers.set('Authorization', `Bearer ${key}`);
    }
  }

  return headers;
}

async function parseAdminError(res: Response): Promise<ApiError> {
  let msg = `HTTP ${res.status} ${res.statusText}`;
  let code: string | undefined;
  try {
    const body = (await res.json()) as {
      error?: { message?: string; code?: string; type?: string } | string;
      message?: string;
    };
    if (typeof body.error === 'string' && body.error) {
      msg = body.error;
    } else if (body.error && typeof body.error === 'object') {
      if (body.error.message) msg = body.error.message;
      if (body.error.code) code = body.error.code;
    } else if (body.message) {
      msg = body.message;
    }
  } catch {
    // Keep HTTP status fallback
  }
  return new ApiError(readableErrorMessage(msg), res.status, code);
}

async function adminRequest<T>(
  ctx: ApiClientContext,
  method: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE',
  path: string,
  body?: unknown,
): Promise<T> {
  const url = buildAdminUrl(ctx, path);
  const headers = await buildAdminHeaders(ctx, method, false);
  const credentials: RequestCredentials = 'same-origin';
  const serializedBody =
    body !== undefined
      ? JSON.stringify(body)
      : MUTATING_METHODS.has(method) && method !== 'DELETE'
        ? '{}'
        : undefined;

  let res = await fetch(url, {
    method,
    headers,
    credentials,
    body: serializedBody,
  });

  if (res.status === 401 && ctx.mode === 'host') {
    try {
      const retryHeaders = await buildAdminHeaders(ctx, method, true);
      res = await fetch(url, {
        method,
        headers: retryHeaders,
        credentials,
        body: serializedBody,
      });
    } catch {
      // Return original 401
    }
  } else if (res.status === 401 && ctx.mode === 'oidc' && ctx.onUnauthorized) {
    ctx.onUnauthorized();
  }

  if (!res.ok) {
    throw await parseAdminError(res);
  }

  if (res.status === 204) {
    return undefined as T;
  }

  const text = await res.text();
  if (!text.trim()) {
    return undefined as T;
  }
  return JSON.parse(text) as T;
}

function buildQuery(params?: Record<string, string | number | boolean | undefined>): string {
  if (!params) return '';
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === null || v === '') continue;
    qs.set(k, String(v));
  }
  const str = qs.toString();
  return str ? `?${str}` : '';
}

// ============================================================================
// 1. Virtual Keys
// ============================================================================

export async function listAdminKeys(
  ctx: ApiClientContext,
  filters?: AdminKeyFilters,
): Promise<AdminKeyItem[]> {
  const qs = buildQuery({
    org_id: filters?.org_id,
    team_id: filters?.team_id,
    user_id: filters?.user_id,
  });
  const res = await adminRequest<AdminKeyItem[] | { data?: AdminKeyItem[] }>(
    ctx,
    'GET',
    `/admin/api/keys${qs}`,
  );
  if (Array.isArray(res)) return res;
  if (res && Array.isArray(res.data)) return res.data;
  return [];
}

export async function createAdminKey(
  ctx: ApiClientContext,
  payload: CreateAdminKeyPayload,
): Promise<AdminKeyItem> {
  const body: Record<string, unknown> = {
    name: payload.name.trim(),
  };
  if (payload.description?.trim()) body.description = payload.description.trim();
  if (payload.org_id?.trim()) body.org_id = payload.org_id.trim();
  if (payload.team_id?.trim()) body.team_id = payload.team_id.trim();
  if (payload.user_id?.trim()) body.user_id = payload.user_id.trim();
  if (payload.models && payload.models.length > 0) body.models = payload.models;
  if (payload.budget !== undefined && Number.isFinite(payload.budget)) {
    body.budget = payload.budget;
  }
  const durNs = parseBudgetDurationToNs(payload.budget_duration);
  if (durNs !== undefined) {
    body.budget_duration = durNs;
  }
  if (payload.soft_budget_pct !== undefined && Number.isFinite(payload.soft_budget_pct)) {
    body.soft_budget_pct = payload.soft_budget_pct;
  }
  if (payload.max_rpm !== undefined && Number.isFinite(payload.max_rpm) && payload.max_rpm > 0) {
    body.max_rpm = Math.round(payload.max_rpm);
  }
  if (payload.max_tpm !== undefined && Number.isFinite(payload.max_tpm) && payload.max_tpm > 0) {
    body.max_tpm = Math.round(payload.max_tpm);
  }
  if (payload.max_tokens !== undefined && payload.max_tokens > 0) {
    body.max_tokens = Math.round(payload.max_tokens);
  }
  if (payload.max_requests !== undefined && payload.max_requests > 0) {
    body.max_requests = Math.round(payload.max_requests);
  }
  if (payload.expires_at?.trim()) {
    body.expires_at = payload.expires_at.trim();
  }
  if (payload.metadata && Object.keys(payload.metadata).length > 0) {
    body.metadata = payload.metadata;
  }

  return adminRequest<AdminKeyItem>(ctx, 'POST', '/admin/api/keys', body);
}

export async function updateAdminKey(
  ctx: ApiClientContext,
  id: string,
  payload: UpdateAdminKeyPayload,
): Promise<AdminKeyItem> {
  const body: Record<string, unknown> = {};
  if (payload.name !== undefined) body.name = payload.name.trim();
  if (payload.description !== undefined) body.description = payload.description.trim();
  if (payload.org_id !== undefined) body.org_id = payload.org_id.trim();
  if (payload.team_id !== undefined) body.team_id = payload.team_id.trim();
  if (payload.user_id !== undefined) body.user_id = payload.user_id.trim();
  if (payload.models !== undefined) body.models = payload.models;
  if (payload.budget !== undefined) body.budget = payload.budget;
  if (payload.budget_duration !== undefined) {
    const goDur = budgetDurationToGoString(payload.budget_duration);
    if (goDur !== undefined) body.budget_duration = goDur;
  }
  if (payload.soft_budget_pct !== undefined) body.soft_budget_pct = payload.soft_budget_pct;
  if (payload.max_rpm !== undefined) body.max_rpm = payload.max_rpm;
  if (payload.max_tpm !== undefined) body.max_tpm = payload.max_tpm;
  if (payload.is_active !== undefined) body.is_active = payload.is_active;
  if (payload.expires_at !== undefined) body.expires_at = payload.expires_at;

  return adminRequest<AdminKeyItem>(
    ctx,
    'PATCH',
    `/admin/api/keys/${encodeURIComponent(id)}`,
    body,
  );
}

export async function deleteAdminKey(ctx: ApiClientContext, id: string): Promise<void> {
  await adminRequest<void>(ctx, 'DELETE', `/admin/api/keys/${encodeURIComponent(id)}`);
}

export async function rotateAdminKey(
  ctx: ApiClientContext,
  id: string,
  gracePeriodSeconds?: number,
): Promise<AdminKeyItem> {
  const body =
    gracePeriodSeconds !== undefined && gracePeriodSeconds > 0
      ? { grace_period_seconds: Math.round(gracePeriodSeconds) }
      : {};
  return adminRequest<AdminKeyItem>(
    ctx,
    'POST',
    `/admin/api/keys/${encodeURIComponent(id)}/rotate`,
    body,
  );
}

export async function blockAdminKey(
  ctx: ApiClientContext,
  id: string,
  reason?: string,
): Promise<AdminKeyItem> {
  return adminRequest<AdminKeyItem>(
    ctx,
    'POST',
    `/admin/api/keys/${encodeURIComponent(id)}/block`,
    reason?.trim() ? { reason: reason.trim() } : {},
  );
}

export async function unblockAdminKey(
  ctx: ApiClientContext,
  id: string,
): Promise<AdminKeyItem> {
  return adminRequest<AdminKeyItem>(
    ctx,
    'POST',
    `/admin/api/keys/${encodeURIComponent(id)}/unblock`,
    {},
  );
}

export async function resetAdminKeyBudget(
  ctx: ApiClientContext,
  id: string,
): Promise<AdminKeyItem> {
  return adminRequest<AdminKeyItem>(
    ctx,
    'POST',
    `/admin/api/keys/${encodeURIComponent(id)}/reset-budget`,
    {},
  );
}

// ============================================================================
// 2. Organizations, Teams & Users
// ============================================================================

export async function listOrgs(
  ctx: ApiClientContext,
  filters?: { status?: string; q?: string; limit?: number; offset?: number },
): Promise<PaginatedResponse<AdminOrganization>> {
  const qs = buildQuery(filters);
  return adminRequest<PaginatedResponse<AdminOrganization>>(ctx, 'GET', `/admin/api/orgs${qs}`);
}

export async function createOrg(
  ctx: ApiClientContext,
  payload: OrgPayload,
): Promise<AdminOrganization> {
  return adminRequest<AdminOrganization>(ctx, 'POST', '/admin/api/orgs', payload);
}

export async function updateOrg(
  ctx: ApiClientContext,
  id: string,
  payload: OrgPayload,
): Promise<AdminOrganization> {
  return adminRequest<AdminOrganization>(
    ctx,
    'PATCH',
    `/admin/api/orgs/${encodeURIComponent(id)}`,
    payload,
  );
}

export async function deleteOrg(ctx: ApiClientContext, id: string): Promise<void> {
  await adminRequest<void>(ctx, 'DELETE', `/admin/api/orgs/${encodeURIComponent(id)}`);
}

export async function listTeams(
  ctx: ApiClientContext,
  filters?: { org_id?: string; status?: string; q?: string; limit?: number; offset?: number },
): Promise<PaginatedResponse<AdminTeam>> {
  const qs = buildQuery(filters);
  return adminRequest<PaginatedResponse<AdminTeam>>(ctx, 'GET', `/admin/api/teams${qs}`);
}

export async function createTeam(
  ctx: ApiClientContext,
  payload: TeamPayload,
): Promise<AdminTeam> {
  return adminRequest<AdminTeam>(ctx, 'POST', '/admin/api/teams', payload);
}

export async function updateTeam(
  ctx: ApiClientContext,
  id: string,
  payload: TeamPayload,
): Promise<AdminTeam> {
  return adminRequest<AdminTeam>(
    ctx,
    'PATCH',
    `/admin/api/teams/${encodeURIComponent(id)}`,
    payload,
  );
}

export async function deleteTeam(ctx: ApiClientContext, id: string): Promise<void> {
  await adminRequest<void>(ctx, 'DELETE', `/admin/api/teams/${encodeURIComponent(id)}`);
}

export async function listUsers(
  ctx: ApiClientContext,
  filters?: {
    org_id?: string;
    team_id?: string;
    role?: string;
    status?: string;
    q?: string;
    limit?: number;
    offset?: number;
  },
): Promise<PaginatedResponse<AdminUser>> {
  const qs = buildQuery(filters);
  return adminRequest<PaginatedResponse<AdminUser>>(ctx, 'GET', `/admin/api/users${qs}`);
}

export async function createUser(
  ctx: ApiClientContext,
  payload: UserPayload,
): Promise<AdminUser> {
  return adminRequest<AdminUser>(ctx, 'POST', '/admin/api/users', payload);
}

export async function updateUser(
  ctx: ApiClientContext,
  id: string,
  payload: UserPayload,
): Promise<AdminUser> {
  return adminRequest<AdminUser>(
    ctx,
    'PATCH',
    `/admin/api/users/${encodeURIComponent(id)}`,
    payload,
  );
}

export async function deleteUser(ctx: ApiClientContext, id: string): Promise<void> {
  await adminRequest<void>(ctx, 'DELETE', `/admin/api/users/${encodeURIComponent(id)}`);
}

// ============================================================================
// 3. Durable Spend Logs & Aggregations
// ============================================================================

export async function fetchSpendLogs(
  ctx: ApiClientContext,
  filters?: SpendFilters,
): Promise<PaginatedResponse<SpendLogEntry>> {
  const qs = buildQuery(filters as Record<string, string | number | boolean | undefined>);
  return adminRequest<PaginatedResponse<SpendLogEntry>>(ctx, 'GET', `/admin/api/spend/logs${qs}`);
}

export async function fetchSpendAggregate(
  ctx: ApiClientContext,
  groupBy: SpendGroupBy,
  filters?: Omit<SpendFilters, 'status_code' | 'cache_hit' | 'offset'>,
): Promise<SpendAggregateResponse> {
  const qs = buildQuery({
    ...(filters as Record<string, string | number | boolean | undefined>),
    group_by: groupBy,
  });
  return adminRequest<SpendAggregateResponse>(ctx, 'GET', `/admin/api/spend/aggregate${qs}`);
}

// ============================================================================
// 4. Tamper-Evident Audit Logs
// ============================================================================

export async function fetchAuditLogs(
  ctx: ApiClientContext,
  filters?: AuditFilters,
): Promise<PaginatedResponse<AuditLogEntry>> {
  const qs = buildQuery(filters as Record<string, string | number | boolean | undefined>);
  return adminRequest<PaginatedResponse<AuditLogEntry>>(ctx, 'GET', `/admin/api/audit/logs${qs}`);
}

export async function verifyAuditChain(ctx: ApiClientContext): Promise<AuditVerifyResponse> {
  return adminRequest<AuditVerifyResponse>(ctx, 'GET', '/admin/api/audit/verify');
}

// ============================================================================
// 5. Operations: OAuth Pool, Diagnostics Spool, Pricing Sync, Cooldowns, Payload Rules
// ============================================================================

export async function fetchOAuthPoolStatus(ctx: ApiClientContext): Promise<OAuthPoolStatus> {
  return adminRequest<OAuthPoolStatus>(ctx, 'GET', '/admin/api/oauth-pool/status');
}

export async function listOAuthAccounts(
  ctx: ApiClientContext,
  provider?: OAuthProviderType,
): Promise<OAuthAccountsResponse> {
  const qs = buildQuery({ provider });
  return adminRequest<OAuthAccountsResponse>(ctx, 'GET', `/admin/api/oauth-pool/accounts${qs}`);
}

export async function startOAuthLogin(
  ctx: ApiClientContext,
  provider: OAuthProviderType,
  opts?: { label?: string; proxy_url?: string; priority?: number; weight?: number },
): Promise<OAuthPKCESession> {
  return adminRequest<OAuthPKCESession>(ctx, 'POST', '/admin/api/oauth-pool/login/start', {
    provider,
    flow: 'pkce',
    label: opts?.label?.trim() || undefined,
    proxy_url: opts?.proxy_url?.trim() || undefined,
    priority: opts?.priority,
    weight: opts?.weight,
  });
}

export async function completeOAuthLogin(
  ctx: ApiClientContext,
  payload: { session_id: string; code: string; state?: string },
): Promise<OAuthCompleteResult> {
  return adminRequest<OAuthCompleteResult>(ctx, 'POST', '/admin/api/oauth-pool/login/complete', {
    session_id: payload.session_id,
    flow: 'pkce',
    code: payload.code.trim(),
    state: payload.state?.trim() || undefined,
  });
}

export async function startOAuthDeviceLogin(
  ctx: ApiClientContext,
  provider: OAuthProviderType,
  opts?: { label?: string; proxy_url?: string; priority?: number; weight?: number },
): Promise<OAuthDeviceSession> {
  return adminRequest<OAuthDeviceSession>(ctx, 'POST', '/admin/api/oauth-pool/login/start', {
    provider,
    flow: 'device',
    label: opts?.label?.trim() || undefined,
    proxy_url: opts?.proxy_url?.trim() || undefined,
    priority: opts?.priority,
    weight: opts?.weight,
  });
}

export async function pollOAuthDeviceLogin(
  ctx: ApiClientContext,
  _provider: OAuthProviderType,
  sessionId: string,
): Promise<OAuthCompleteResult> {
  return adminRequest<OAuthCompleteResult>(ctx, 'POST', '/admin/api/oauth-pool/login/complete', {
    session_id: sessionId,
    flow: 'device',
  });
}

export async function refreshOAuthAccount(
  ctx: ApiClientContext,
  id: string,
): Promise<{ account: OAuthPublicAccount }> {
  return adminRequest<{ account: OAuthPublicAccount }>(
    ctx,
    'POST',
    `/admin/api/oauth-pool/accounts/${encodeURIComponent(id)}/refresh`,
    {},
  );
}

export async function toggleOAuthAccount(
  ctx: ApiClientContext,
  id: string,
  patch: {
    enabled?: boolean;
    priority?: number;
    weight?: number;
    label?: string;
    proxy_url?: string;
  },
): Promise<{ account: OAuthPublicAccount }> {
  return adminRequest<{ account: OAuthPublicAccount }>(
    ctx,
    'PATCH',
    `/admin/api/oauth-pool/accounts/${encodeURIComponent(id)}`,
    patch,
  );
}

export async function deleteOAuthAccount(
  ctx: ApiClientContext,
  id: string,
): Promise<{ deleted: boolean; id: string }> {
  return adminRequest<{ deleted: boolean; id: string }>(
    ctx,
    'DELETE',
    `/admin/api/oauth-pool/accounts/${encodeURIComponent(id)}`,
  );
}

export async function fetchDiagnosticsSpool(
  ctx: ApiClientContext,
  limit?: number,
  status?: number,
): Promise<DiagnosticsSpoolListResponse> {
  const qs = buildQuery({ limit, status });
  return adminRequest<DiagnosticsSpoolListResponse>(
    ctx,
    'GET',
    `/admin/api/diagnostics/spool${qs}`,
  );
}

export async function fetchDiagnosticsRecord(
  ctx: ApiClientContext,
  requestId: string,
): Promise<DiagnosticsWireRecord> {
  return adminRequest<DiagnosticsWireRecord>(
    ctx,
    'GET',
    `/admin/api/diagnostics/spool/${encodeURIComponent(requestId)}`,
  );
}

export async function deleteDiagnosticsRecord(
  ctx: ApiClientContext,
  requestId: string,
): Promise<void> {
  await adminRequest<void>(
    ctx,
    'DELETE',
    `/admin/api/diagnostics/spool/${encodeURIComponent(requestId)}`,
  );
}

export async function clearDiagnosticsSpool(
  ctx: ApiClientContext,
): Promise<{ cleared: boolean; enabled: boolean }> {
  return adminRequest<{ cleared: boolean; enabled: boolean }>(
    ctx,
    'DELETE',
    '/admin/api/diagnostics/spool',
  );
}

export async function fetchPricingStatus(ctx: ApiClientContext): Promise<RemotePricingStatus> {
  return adminRequest<RemotePricingStatus>(ctx, 'GET', '/admin/api/pricing/status');
}

export async function triggerPricingSync(ctx: ApiClientContext): Promise<RemotePricingStatus> {
  return adminRequest<RemotePricingStatus>(ctx, 'POST', '/admin/api/pricing/sync', {});
}

export async function fetchCooldowns(ctx: ApiClientContext): Promise<CooldownsResponse> {
  return adminRequest<CooldownsResponse>(ctx, 'GET', '/admin/api/routing/cooldowns');
}

export async function clearCooldowns(
  ctx: ApiClientContext,
  filter?: { provider?: string; region?: string; model?: string },
): Promise<{ cleared: boolean; remaining: number }> {
  return adminRequest<{ cleared: boolean; remaining: number }>(
    ctx,
    'POST',
    '/admin/api/routing/cooldowns/clear',
    filter ?? {},
  );
}

export async function fetchPayloadRules(ctx: ApiClientContext): Promise<PayloadRulesResponse> {
  return adminRequest<PayloadRulesResponse>(ctx, 'GET', '/admin/api/payload-rules');
}
