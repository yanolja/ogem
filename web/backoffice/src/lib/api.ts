import type {
  ActivityData,
  ActivityModelRank,
  ActivityRequestRecord,
  AuthMode,
  CreditsData,
  GatewayHealth,
  ModelEndpointDescriptor,
  NormalizedModel,
  OpenAIMessagePayload,
  ProviderEntry,
  ProviderHealthDetail,
  ReasoningEffort,
  RegionTag,
  RoutingVariant,
  StandaloneConfig,
  StreamChunkEvent,
} from '../types';
import {
  DEFAULT_NEXTHUB_API_URL,
  SERVICE_NAME,
  getNextHubAuthHeaders,
  resolveActiveBaseUrl,
} from './nexthub';
import { canonicalizeProvider, inferProviderFromModelId } from './providers';

export interface ApiClientContext {
  mode: AuthMode;
  standaloneConfig: StandaloneConfig;
  onUnauthorized?: () => void;
}

export class ApiError extends Error {
  status: number;
  code?: string;

  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
  }
}

async function buildAuthHeaders(
  ctx: ApiClientContext,
  forceRefresh = false,
): Promise<Record<string, string>> {
  if (ctx.mode === 'nexthub') {
    return getNextHubAuthHeaders(forceRefresh);
  }
  if (ctx.mode === 'oidc') {
    return {};
  }
  const key = ctx.standaloneConfig.apiKey.trim();
  if (!key) {
    return {};
  }
  return {
    Authorization: `Bearer ${key}`,
  };
}

function buildUrl(ctx: ApiClientContext, path: string, absoluteUrl?: string): string {
  if (absoluteUrl) {
    return absoluteUrl;
  }
  const normalizedPath = path.startsWith('/') ? path : `/${path}`;
  if (ctx.mode === 'oidc') {
    return normalizedPath;
  }
  const base = resolveActiveBaseUrl(ctx.mode, ctx.standaloneConfig);
  return `${base}${normalizedPath}`;
}

async function authedFetch(
  ctx: ApiClientContext,
  path: string,
  init: RequestInit = {},
  absoluteUrl?: string,
): Promise<Response> {
  const url = buildUrl(ctx, path, absoluteUrl);
  const authHeaders = await buildAuthHeaders(ctx, false);
  const headers = new Headers(init.headers);
  for (const [k, v] of Object.entries(authHeaders)) {
    headers.set(k, v);
  }

  const credentials: RequestCredentials | undefined =
    ctx.mode === 'nexthub' ? init.credentials : 'same-origin';

  let response = await fetch(url, { ...init, headers, credentials });

  if (response.status === 401 && ctx.mode === 'nexthub') {
    try {
      const refreshedHeaders = await buildAuthHeaders(ctx, true);
      const retryHeaders = new Headers(init.headers);
      for (const [k, v] of Object.entries(refreshedHeaders)) {
        retryHeaders.set(k, v);
      }
      response = await fetch(url, { ...init, headers: retryHeaders, credentials });
    } catch {
      // Return original 401 response if refresh fails
    }
  } else if (response.status === 401 && ctx.mode === 'oidc' && ctx.onUnauthorized) {
    ctx.onUnauthorized();
  }

  return response;
}

// An upstream error can arrive as the provider's raw JSON body inside the message
// (Vertex: [{"error": {"code": 429, "message": "Quota exceeded ..."}}]). Show its message.
export function readableErrorMessage(raw: string): string {
  const text = raw.trim();
  if (!text.startsWith('{') && !text.startsWith('[')) return raw;
  try {
    let v: unknown = JSON.parse(text);
    if (Array.isArray(v)) v = v[0];
    const err = (v as { error?: unknown })?.error ?? v;
    const msg = (err as { message?: unknown })?.message;
    return typeof msg === 'string' && msg ? msg : raw;
  } catch {
    // The gateway cuts long upstream bodies, so the JSON may not close: take the
    // first "message" string as far as it goes.
    const m = text.match(/"message"\s*:\s*"((?:[^"\\]|\\.)*)/);
    if (!m) return raw;
    try {
      return JSON.parse(`"${m[1]}"`);
    } catch {
      return m[1];
    }
  }
}

async function parseErrorResponse(res: Response): Promise<ApiError> {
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
    // Fallback to HTTP status text
  }
  if (res.status === 402 && !code) {
    code = 'BUDGET_LIMIT_EXCEEDED';
  }
  return new ApiError(readableErrorMessage(msg), res.status, code);
}

function hasExplicitPriceValue(value: unknown): boolean {
  if (value === null || value === undefined || value === '') return false;
  const num = Number(value);
  return Number.isFinite(num) && num >= 0;
}

function parsePricePer1M(value: unknown): number {
  if (value === null || value === undefined || value === '') {
    return 0;
  }
  if (typeof value === 'string') {
    const num = Number(value);
    if (!Number.isFinite(num) || num <= 0) return 0;
    // OpenRouter format encodes per-token USD strings (e.g. "0.0000025" = $2.50 / 1M)
    return num * 1_000_000;
  }
  if (typeof value === 'number') {
    if (!Number.isFinite(value) || value <= 0) return 0;
    return value;
  }
  return 0;
}

function normalizeModelRecord(raw: Record<string, unknown>): NormalizedModel {
  const id = String(raw.id || '');
  const name = typeof raw.name === 'string' && raw.name.trim() ? raw.name.trim() : id;
  const ownedBy = typeof raw.owned_by === 'string' ? raw.owned_by : undefined;

  const arch = (
    raw.architecture && typeof raw.architecture === 'object' ? raw.architecture : {}
  ) as Record<string, unknown>;
  const topProvider = (
    raw.top_provider && typeof raw.top_provider === 'object' ? raw.top_provider : {}
  ) as Record<string, unknown>;
  const pricing = (
    raw.pricing && typeof raw.pricing === 'object' ? raw.pricing : null
  ) as Record<string, unknown> | null;

  const tokenizer = typeof arch.tokenizer === 'string' ? arch.tokenizer : undefined;
  const { rawProvider, canonicalProvider } = inferProviderFromModelId(id, ownedBy, tokenizer);

  const contextLength =
    Number(raw.context_length) ||
    Number(topProvider.context_length) ||
    Number(raw.max_context_tokens) ||
    0;

  const maxCompletionTokens =
    Number(topProvider.max_completion_tokens) ||
    Number(raw.max_output_tokens) ||
    Number(raw.max_completion_tokens) ||
    0;

  const rawPromptPrice = pricing ? (pricing.prompt ?? pricing.input) : undefined;
  const rawCompletionPrice = pricing ? (pricing.completion ?? pricing.output) : undefined;
  const hasPricing =
    pricing !== null &&
    (hasExplicitPriceValue(rawPromptPrice) || hasExplicitPriceValue(rawCompletionPrice));

  const inputPricePer1M = hasPricing ? parsePricePer1M(rawPromptPrice) : 0;
  const outputPricePer1M = hasPricing ? parsePricePer1M(rawCompletionPrice) : 0;
  const cachedReadPer1M = pricing
    ? parsePricePer1M(pricing.input_cache_read ?? pricing.cached_read)
    : 0;

  const inputModalities = Array.isArray(arch.input_modalities)
    ? arch.input_modalities.filter((x): x is string => typeof x === 'string')
    : ['text'];
  const outputModalities = Array.isArray(arch.output_modalities)
    ? arch.output_modalities.filter((x): x is string => typeof x === 'string')
    : ['text'];
  const modality =
    typeof arch.modality === 'string' && arch.modality
      ? arch.modality
      : `${inputModalities.join('+')}->${outputModalities.join('+')}`;

  const supportedParameters = Array.isArray(raw.supported_parameters)
    ? raw.supported_parameters.filter((x): x is string => typeof x === 'string')
    : [];

  const paramSet = new Set(supportedParameters.map((p) => p.toLowerCase()));
  const hasVision =
    inputModalities.some((m) => m.toLowerCase().includes('image')) ||
    modality.toLowerCase().includes('image');
  const hasAudio =
    inputModalities.some((m) => m.toLowerCase().includes('audio')) ||
    modality.toLowerCase().includes('audio');
  const hasTools = paramSet.has('tools') || paramSet.has('tool_choice');
  const hasReasoning =
    paramSet.has('reasoning') ||
    paramSet.has('reasoning_effort') ||
    /(\bo1\b|\bo3\b|\bo4\b|r1|thinking|reasoner|claude-3-7|claude-sonnet-4|claude-opus-4|gemini-2\.5|gemini-3)/i.test(
      id,
    );
  const isFree =
    id.endsWith(':free') || (hasPricing && inputPricePer1M === 0 && outputPricePer1M === 0);

  return {
    id,
    name,
    provider: rawProvider,
    canonicalProvider,
    // The provider the gateway routes the model to (architecture.tokenizer is the
    // endpoint's provider): OpenRouter for anthropic/claude-sonnet-5-5.
    routeProvider: canonicalizeProvider(tokenizer || ownedBy || rawProvider),
    routeProviderSlug: (tokenizer || ownedBy || rawProvider).toLowerCase(),
    created: Number(raw.created) || 0,
    contextLength,
    maxCompletionTokens,
    hasPricing,
    inputPricePer1M,
    outputPricePer1M,
    cachedReadPer1M,
    modality,
    inputModalities,
    outputModalities,
    supportedParameters,
    hasVision,
    hasAudio,
    hasTools,
    hasReasoning,
    isFree,
  };
}

export async function fetchModels(ctx: ApiClientContext): Promise<NormalizedModel[]> {
  const res = await authedFetch(ctx, '/api/v1/models');
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  const payload = (await res.json()) as { data?: unknown[] } | unknown[];
  const list = Array.isArray(payload) ? payload : Array.isArray(payload?.data) ? payload.data : [];

  return list
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map(normalizeModelRecord)
    .filter((m) => Boolean(m.id));
}

function encodeModelSegments(modelId: string): string {
  return modelId
    .split('/')
    .map((segment) => encodeURIComponent(segment))
    .join('/');
}

export async function fetchModelEndpoints(
  ctx: ApiClientContext,
  modelId: string,
): Promise<ModelEndpointDescriptor[]> {
  const res = await authedFetch(ctx, `/api/v1/models/${encodeModelSegments(modelId)}/endpoints`);
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  const payload = (await res.json()) as {
    data?: { endpoints?: unknown[] } | unknown[];
    endpoints?: unknown[];
  };
  let rawList: unknown[] = [];
  if (payload?.data && !Array.isArray(payload.data) && Array.isArray(payload.data.endpoints)) {
    rawList = payload.data.endpoints;
  } else if (Array.isArray(payload?.data)) {
    rawList = payload.data;
  } else if (Array.isArray(payload?.endpoints)) {
    rawList = payload.endpoints;
  }

  return rawList
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => {
      const providerName = String(item.provider_name || item.provider || 'unknown');
      const tag = String(item.tag || providerName);
      const explicitRegion = typeof item.region === 'string' ? item.region : '';
      const regionFromTag = tag.includes('/') ? tag.split('/').slice(1).join('/') : '';
      const pricing = (
        item.pricing && typeof item.pricing === 'object' ? item.pricing : null
      ) as Record<string, unknown> | null;

      const rawPrompt = pricing ? (pricing.prompt ?? pricing.input) : undefined;
      const rawCompletion = pricing ? (pricing.completion ?? pricing.output) : undefined;
      const hasPricing =
        pricing !== null &&
        (hasExplicitPriceValue(rawPrompt) || hasExplicitPriceValue(rawCompletion));

      let statusLabel = 'online';
      if (typeof item.status === 'string' && item.status) {
        statusLabel = item.status;
      } else if (typeof item.status === 'number') {
        statusLabel = item.status === 0 ? 'online' : `code ${item.status}`;
      }

      return {
        name: String(item.name || `${providerName} | ${modelId}`),
        modelName: String(item.model_name || modelId),
        providerName,
        region: explicitRegion || regionFromTag || 'default',
        tag,
        contextLength: Number(item.context_length) || 0,
        maxCompletionTokens: Number(item.max_completion_tokens) || 0,
        hasPricing,
        inputPricePer1M: hasPricing ? parsePricePer1M(rawPrompt) : 0,
        outputPricePer1M: hasPricing ? parsePricePer1M(rawCompletion) : 0,
        cachedReadPer1M: pricing ? parsePricePer1M(pricing.input_cache_read) : 0,
        supportedParameters: Array.isArray(item.supported_parameters)
          ? item.supported_parameters.filter((x): x is string => typeof x === 'string')
          : [],
        zdr: Boolean(item.zdr),
        status: statusLabel,
        rpmLimit: Number(item.rpm_limit || item.rpm) || undefined,
        tpmLimit: Number(item.tpm_limit || item.tpm) || undefined,
      };
    });
}

export async function fetchProviders(ctx: ApiClientContext): Promise<ProviderEntry[]> {
  const res = await authedFetch(ctx, '/api/v1/providers');
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  const payload = (await res.json()) as { data?: unknown[] } | unknown[];
  const list = Array.isArray(payload) ? payload : Array.isArray(payload?.data) ? payload.data : [];

  return list
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => {
      const caps = (
        item.capabilities && typeof item.capabilities === 'object' ? item.capabilities : {}
      ) as Record<string, unknown>;
      const regions = Array.isArray(item.regions)
        ? item.regions.filter((r): r is string => typeof r === 'string')
        : [];
      const slug = String(item.slug || item.name || '');
      return {
        name: String(item.name || slug),
        slug,
        canonicalSlug: canonicalizeProvider(slug),
        description: typeof item.description === 'string' ? item.description : '',
        type: typeof item.type === 'string' ? item.type : 'preset',
        category: typeof item.category === 'string' ? item.category : 'inference',
        configured: Boolean(item.configured),
        zdr: Boolean(item.zdr),
        capabilities: {
          chat: Boolean(caps.chat),
          stream: Boolean(caps.stream),
          embeddings: Boolean(caps.embeddings),
          images: Boolean(caps.images),
          audio: Boolean(caps.audio),
          rerank: Boolean(caps.rerank),
          textCompletions: Boolean(caps.text_completions),
        },
        regions,
        endpointCount: Number(item.endpoint_count || item.endpoints) || 0,
        circuitState: typeof item.circuit_state === 'string' ? item.circuit_state : '',
        modelCount: Number(item.model_count || item.models) || 0,
      };
    })
    .filter((p) => Boolean(p.slug));
}

function parseProviderHealthList(raw: unknown): ProviderHealthDetail[] {
  if (!Array.isArray(raw)) return [];
  return raw
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => ({
      provider: String(item.provider || item.name || ''),
      region: typeof item.region === 'string' ? item.region : undefined,
      status: String(item.status || (item.healthy === false ? 'degraded' : 'healthy')),
      circuitState:
        typeof item.circuit_state === 'string'
          ? item.circuit_state
          : typeof item.circuit_breaker === 'string'
            ? item.circuit_breaker
            : undefined,
      endpoints:
        typeof item.endpoints === 'number'
          ? item.endpoints
          : typeof item.endpoint_count === 'number'
            ? item.endpoint_count
            : undefined,
      models:
        typeof item.models === 'number'
          ? item.models
          : typeof item.model_count === 'number'
            ? item.model_count
            : undefined,
    }))
    .filter((p) => Boolean(p.provider));
}

function parseProviderHealthFromMaps(
  activeProviders: unknown,
  regionsByProvider: unknown,
  circuitBreakers: unknown,
): ProviderHealthDetail[] {
  const map = new Map<string, { regions: Set<string>; circuitState: string; endpoints: number }>();

  const ensure = (prov: string) => {
    const key = prov.toLowerCase();
    let item = map.get(key);
    if (!item) {
      item = { regions: new Set<string>(), circuitState: 'closed', endpoints: 0 };
      map.set(key, item);
    }
    return item;
  };

  if (Array.isArray(activeProviders)) {
    for (const p of activeProviders) {
      if (typeof p === 'string' && p.trim()) {
        ensure(p.trim());
      }
    }
  }

  if (
    regionsByProvider &&
    typeof regionsByProvider === 'object' &&
    !Array.isArray(regionsByProvider)
  ) {
    for (const [prov, regs] of Object.entries(regionsByProvider as Record<string, unknown>)) {
      const entry = ensure(prov);
      if (Array.isArray(regs)) {
        for (const reg of regs) {
          if (typeof reg === 'string' && reg.trim()) {
            entry.regions.add(reg.trim());
          }
        }
        entry.endpoints = Math.max(entry.endpoints, entry.regions.size);
      }
    }
  }

  if (circuitBreakers && typeof circuitBreakers === 'object' && !Array.isArray(circuitBreakers)) {
    for (const [rawKey, snap] of Object.entries(circuitBreakers as Record<string, unknown>)) {
      const colonIdx = rawKey.indexOf(':');
      const prov = colonIdx > 0 ? rawKey.slice(0, colonIdx) : rawKey;
      const reg = colonIdx > 0 ? rawKey.slice(colonIdx + 1) : '';
      const entry = ensure(prov);
      if (reg) entry.regions.add(reg);
      if (snap && typeof snap === 'object') {
        const state = String((snap as Record<string, unknown>).state || '').toLowerCase();
        if (state === 'open') {
          entry.circuitState = 'open';
        } else if (state === 'half_open' || state === 'half-open') {
          if (entry.circuitState !== 'open') entry.circuitState = state;
        }
      }
    }
  }

  const out: ProviderHealthDetail[] = [];
  for (const [prov, info] of map.entries()) {
    const regions = Array.from(info.regions);
    if (regions.length === 0) {
      out.push({
        provider: prov,
        status: info.circuitState === 'open' ? 'degraded' : 'healthy',
        circuitState: info.circuitState,
        endpoints: Math.max(1, info.endpoints),
      });
    } else {
      for (const region of regions) {
        out.push({
          provider: prov,
          region,
          status: info.circuitState === 'open' ? 'degraded' : 'healthy',
          circuitState: info.circuitState,
          endpoints: 1,
        });
      }
    }
  }
  return out;
}

export async function fetchGatewayHealth(ctx: ApiClientContext): Promise<GatewayHealth> {
  let res = await authedFetch(ctx, '/api/v1/gateway/health');
  if (res.status === 404) {
    res = await authedFetch(ctx, '/health');
  }
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  const raw = (await res.json()) as Record<string, unknown>;
  const body = (raw.data && typeof raw.data === 'object' ? raw.data : raw) as Record<
    string,
    unknown
  >;

  const rawStatus = String(body.status || 'healthy').toLowerCase();
  let status: GatewayHealth['status'] = 'healthy';
  if (rawStatus === 'degraded' || rawStatus === 'warn' || rawStatus === 'warning') {
    status = 'degraded';
  } else if (rawStatus === 'unhealthy' || rawStatus === 'error' || rawStatus === 'down') {
    status = 'offline';
  }

  const routableEndpoints =
    typeof body.routable_endpoints === 'number'
      ? body.routable_endpoints
      : typeof body.healthy_endpoints === 'number'
        ? body.healthy_endpoints
        : typeof body.configured_endpoints === 'number'
          ? body.configured_endpoints
          : typeof body.total_endpoints === 'number'
            ? body.total_endpoints
            : typeof body.endpoints_count === 'number'
              ? body.endpoints_count
              : null;

  const activeProviders = Array.isArray(body.active_providers)
    ? body.active_providers.length
    : typeof body.active_providers === 'number'
      ? body.active_providers
      : typeof body.configured_providers === 'number'
        ? body.configured_providers
        : typeof body.providers_count === 'number'
          ? body.providers_count
          : null;

  const totalModels =
    typeof body.total_models === 'number'
      ? body.total_models
      : typeof body.models_count === 'number'
        ? body.models_count
        : null;

  const routingStrategy =
    typeof body.routing_strategy === 'string' && body.routing_strategy
      ? body.routing_strategy
      : typeof body.strategy === 'string' && body.strategy
        ? body.strategy
        : null;

  const uptimeSeconds = typeof body.uptime_seconds === 'number' ? body.uptime_seconds : null;
  const uptimeText = typeof body.uptime === 'string' ? body.uptime : null;
  const version = typeof body.version === 'string' ? body.version : null;

  const explicitProviders = parseProviderHealthList(body.providers ?? body.endpoints);
  const providers =
    explicitProviders.length > 0
      ? explicitProviders
      : parseProviderHealthFromMaps(
          body.active_providers,
          body.regions_by_provider,
          body.circuit_breakers,
        );

  return {
    status,
    routableEndpoints,
    activeProviders,
    totalModels,
    routingStrategy,
    uptimeSeconds,
    uptimeText,
    version,
    providers,
    checkedAt: Date.now(),
  };
}

export async function fetchCredits(ctx: ApiClientContext): Promise<CreditsData | null> {
  const res = await authedFetch(ctx, '/api/v1/credits');
  if (res.status === 404) {
    return null;
  }
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  const raw = (await res.json()) as { data?: Record<string, unknown> } & Record<string, unknown>;
  const data = (raw.data && typeof raw.data === 'object' ? raw.data : raw) as Record<
    string,
    unknown
  >;
  return {
    totalCredits: Number(data.total_credits) || 0,
    totalUsage: Number(data.total_usage) || 0,
    unlimited: Boolean(data.unlimited),
  };
}

export async function fetchActivity(
  ctx: ApiClientContext,
  params?: { model?: string; provider?: string; limit?: number },
): Promise<ActivityData> {
  const qs = new URLSearchParams();
  if (params?.model) qs.set('model', params.model);
  if (params?.provider) qs.set('provider', params.provider);
  if (params?.limit) qs.set('limit', String(params.limit));
  const suffix = qs.toString() ? `?${qs.toString()}` : '';

  const res = await authedFetch(ctx, `/api/v1/activity${suffix}`);
  if (res.status === 404) {
    return {
      totalRequests: 0,
      totalTokens: 0,
      totalSpendUsd: 0,
      avgLatencyMs: null,
      records: [],
      rankings: [],
      serverSupported: false,
    };
  }
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }

  const raw = (await res.json()) as Record<string, unknown>;
  const root = (
    raw.data && !Array.isArray(raw.data) && typeof raw.data === 'object' ? raw.data : raw
  ) as Record<string, unknown>;

  const rawRecords = Array.isArray(raw.data)
    ? raw.data
    : Array.isArray(root.requests)
      ? root.requests
      : Array.isArray(root.recent)
        ? root.recent
        : Array.isArray(root.items)
          ? root.items
          : [];

  const records: ActivityRequestRecord[] = rawRecords
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item, idx) => {
      const promptTokens = Number(item.prompt_tokens ?? item.input_tokens) || 0;
      const completionTokens = Number(item.completion_tokens ?? item.output_tokens) || 0;
      const totalTokens = Number(item.total_tokens) || promptTokens + completionTokens;
      return {
        id: String(item.id || item.request_id || `srv-${idx}`),
        timestamp: String(item.timestamp || item.created_at || item.date || new Date().toISOString()),
        model: String(item.model || 'unknown'),
        provider: String(item.provider || item.provider_name || 'ogem'),
        region: String(item.region || ''),
        promptTokens,
        completionTokens,
        totalTokens,
        costUsd: Number(item.cost_usd ?? item.usage ?? item.cost) || 0,
        latencyMs: Number(item.latency_ms ?? item.duration_ms) || 0,
        overheadUs:
          item.overhead_us !== undefined && item.overhead_us !== null
            ? Number(item.overhead_us)
            : null,
        status: Number(item.status ?? item.status_code) || 200,
        cache: String(item.cache || item.cache_status || ''),
        source: 'server',
      };
    });

  const rawRankings = Array.isArray(root.rankings)
    ? root.rankings
    : Array.isArray(root.by_model)
      ? root.by_model
      : Array.isArray(root.models)
        ? root.models
        : [];

  const rankings: ActivityModelRank[] = rawRankings
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => ({
      model: String(item.model || item.id || 'unknown'),
      provider: String(item.provider || ''),
      requests: Number(item.requests ?? item.count) || 0,
      totalTokens:
        Number(item.total_tokens ?? item.tokens) ||
        (Number(item.prompt_tokens) || 0) + (Number(item.completion_tokens) || 0),
      costUsd: Number(item.total_cost_usd ?? item.cost_usd ?? item.usage ?? item.spend) || 0,
      avgLatencyMs: Number(item.avg_latency_ms ?? item.latency_ms) || 0,
    }));

  const summary = (
    root.summary && typeof root.summary === 'object' ? root.summary : root
  ) as Record<string, unknown>;

  const totalRequests = Number(summary.total_requests ?? summary.requests) || records.length;
  const totalTokens =
    Number(summary.total_tokens ?? summary.tokens) ||
    records.reduce((acc, r) => acc + r.totalTokens, 0);
  const totalSpendUsd =
    Number(summary.total_spend_usd ?? summary.total_cost_usd ?? summary.total_usage) ||
    records.reduce((acc, r) => acc + r.costUsd, 0);
  const avgLatencyMs =
    typeof summary.avg_latency_ms === 'number'
      ? summary.avg_latency_ms
      : records.length > 0
        ? records.reduce((acc, r) => acc + r.latencyMs, 0) / records.length
        : null;

  return {
    totalRequests,
    totalTokens,
    totalSpendUsd,
    avgLatencyMs,
    records,
    rankings,
    serverSupported: true,
  };
}

export interface StreamChatRequest {
  model: string;
  messages: OpenAIMessagePayload[];
  temperature: number | null;
  topP: number | null;
  maxTokens: number;
  reasoningEffort: ReasoningEffort;
}

export interface StreamRoutingOptions {
  variant: RoutingVariant;
  regionTag: RegionTag;
  sessionAffinity: boolean;
  sessionId: string;
}

export function applyModelVariant(modelId: string, variant: RoutingVariant): string {
  if (!variant) return modelId;
  if (modelId.endsWith(variant)) return modelId;
  return `${modelId}${variant}`;
}

export interface StreamChatResult {
  content: string;
  reasoning: string;
  reasoningDurationMs: number | null;
  ttftMs: number | null;
  totalMs: number;
  tokensPerSec: number | null;
  promptTokens: number | null;
  completionTokens: number | null;
  totalTokens: number | null;
  provider: string | null;
  region: string | null;
  resolvedModel: string | null;
  costUsd: number | null;
  latencyMs: number | null;
  overheadUs: number | null;
  cacheStatus: string | null;
  status: number;
}

function parseOptionalNumber(raw: string | null): number | null {
  if (raw === null || raw.trim() === '') return null;
  const num = Number(raw);
  return Number.isFinite(num) ? num : null;
}

export async function streamChatCompletion(
  ctx: ApiClientContext,
  request: StreamChatRequest,
  routingOpts: StreamRoutingOptions,
  onChunk: (event: StreamChunkEvent) => void,
  signal?: AbortSignal,
): Promise<StreamChatResult> {
  const effectiveModel = applyModelVariant(request.model, routingOpts.variant);
  const body: Record<string, unknown> = {
    model: effectiveModel,
    messages: request.messages,
    stream: true,
    stream_options: { include_usage: true },
    max_tokens: request.maxTokens,
  };
  // Sent only when set: the model's own default otherwise.
  if (request.temperature !== null && request.temperature !== undefined) body.temperature = request.temperature;
  if (request.topP !== null && request.topP !== undefined) body.top_p = request.topP;
  if (request.reasoningEffort !== 'auto') {
    body.reasoning_effort = request.reasoningEffort;
  }

  const customHeaders: Record<string, string> = {
    'Content-Type': 'application/json',
    Accept: 'text/event-stream, application/json',
  };
  if (routingOpts.regionTag) {
    customHeaders['X-Ogem-Tags'] = routingOpts.regionTag;
  }
  if (routingOpts.sessionAffinity && routingOpts.sessionId) {
    customHeaders['X-Session-ID'] = routingOpts.sessionId;
  }

  const startedAt = performance.now();
  const nextHubChatUrl =
    ctx.mode === 'nexthub' && DEFAULT_NEXTHUB_API_URL
      ? `${DEFAULT_NEXTHUB_API_URL}/services/${SERVICE_NAME}/v1/chat/completions`
      : undefined;

  const res = await authedFetch(
    ctx,
    '/api/v1/chat/completions',
    {
      method: 'POST',
      headers: customHeaders,
      body: JSON.stringify(body),
      signal,
    },
    nextHubChatUrl,
  );

  if (!res.ok) {
    throw await parseErrorResponse(res);
  }

  const ogemHeaders = {
    provider: res.headers.get('X-Ogem-Provider'),
    region: res.headers.get('X-Ogem-Region'),
    model: res.headers.get('X-Ogem-Model'),
    costUsd: parseOptionalNumber(res.headers.get('X-Ogem-Cost-USD')),
    latencyMs: parseOptionalNumber(res.headers.get('X-Ogem-Latency-Ms')),
    overheadUs: parseOptionalNumber(res.headers.get('X-Ogem-Overhead-Us')),
    cache: res.headers.get('X-Ogem-Cache'),
  };

  onChunk({ headers: ogemHeaders });

  let content = '';
  let reasoning = '';
  let ttftMs: number | null = null;
  let firstTokenAt: number | null = null;
  let reasoningStartedAt: number | null = null;
  let reasoningEndedAt: number | null = null;
  let promptTokens: number | null = null;
  let completionTokens: number | null = null;
  let totalTokens: number | null = null;
  // usage.cost of the response (OpenRouter shape). A streamed answer sends the
  // X-Ogem-Cost-USD header before the cost is known, as 0.000000.
  let usageCost: number | null = null;
  let streamed = false;

  const contentType = res.headers.get('content-type') || '';

  if (contentType.includes('application/json') || !res.body) {
    const json = (await res.json()) as {
      choices?: Array<{
        message?: { content?: string | Array<{ type?: string; text?: string }>; reasoning_content?: string; reasoning?: string };
      }>;
      usage?: { prompt_tokens?: number; completion_tokens?: number; total_tokens?: number; cost?: number };
    };
    const msg = json.choices?.[0]?.message;
    // Vertex Gemini answers with content parts when a part carries a thought signature.
    content = typeof msg?.content === 'string'
      ? msg.content
      : Array.isArray(msg?.content)
        ? msg.content.map((p) => (p?.type === 'text' && typeof p.text === 'string' ? p.text : '')).join('')
        : '';
    reasoning = msg?.reasoning_content || msg?.reasoning || '';
    const now = performance.now();
    ttftMs = Math.round(now - startedAt);
    if (json.usage) {
      promptTokens = json.usage.prompt_tokens ?? null;
      completionTokens = json.usage.completion_tokens ?? null;
      totalTokens = json.usage.total_tokens ?? null;
      if (typeof json.usage.cost === 'number') usageCost = json.usage.cost;
    }
    onChunk({
      contentDelta: content,
      reasoningDelta: reasoning || undefined,
      usage: json.usage,
    });
  } else {
    streamed = true;
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';

    const processLine = (rawLine: string) => {
      const line = rawLine.trim();
      if (!line || line.startsWith(':') || !line.startsWith('data:')) {
        return;
      }
      const dataStr = line.slice(5).trim();
      if (!dataStr || dataStr === '[DONE]') {
        return;
      }
      try {
        const parsed = JSON.parse(dataStr) as {
          choices?: Array<{
            delta?: {
              content?: string | null;
              reasoning_content?: string | null;
              reasoning?: string | null;
            };
          }>;
          usage?: {
            prompt_tokens?: number;
            completion_tokens?: number;
            total_tokens?: number;
            cost?: number;
          };
          error?: { message?: string };
        };

        if (parsed.error?.message) {
          throw new ApiError(readableErrorMessage(parsed.error.message), 500);
        }

        const delta = parsed.choices?.[0]?.delta;
        const cDelta = typeof delta?.content === 'string' ? delta.content : '';
        const rDelta =
          typeof delta?.reasoning_content === 'string'
            ? delta.reasoning_content
            : typeof delta?.reasoning === 'string'
              ? delta.reasoning
              : '';

        const now = performance.now();
        if ((cDelta || rDelta) && firstTokenAt === null) {
          firstTokenAt = now;
          ttftMs = Math.max(1, Math.round(firstTokenAt - startedAt));
        }
        if (rDelta) {
          if (reasoningStartedAt === null) reasoningStartedAt = now;
          reasoningEndedAt = now;
          reasoning += rDelta;
        }
        if (cDelta) {
          if (reasoningStartedAt !== null && reasoningEndedAt === null) {
            reasoningEndedAt = now;
          }
          content += cDelta;
        }

        if (parsed.usage) {
          if (typeof parsed.usage.prompt_tokens === 'number') {
            promptTokens = parsed.usage.prompt_tokens;
          }
          if (typeof parsed.usage.completion_tokens === 'number') {
            completionTokens = parsed.usage.completion_tokens;
          }
          if (typeof parsed.usage.total_tokens === 'number') {
            totalTokens = parsed.usage.total_tokens;
          }
          if (typeof parsed.usage.cost === 'number') {
            usageCost = parsed.usage.cost;
          }
        }

        if (cDelta || rDelta || parsed.usage) {
          onChunk({
            contentDelta: cDelta || undefined,
            reasoningDelta: rDelta || undefined,
            usage: parsed.usage,
          });
        }
      } catch (err) {
        if (err instanceof ApiError) throw err;
        // Ignore malformed trailing fragments
      }
    };

    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        const lines = buffer.split(/\r?\n/);
        buffer = lines.pop() ?? '';
        for (const line of lines) {
          processLine(line);
        }
      }
      if (buffer.trim()) {
        processLine(buffer);
      }
    } finally {
      reader.releaseLock();
    }
  }

  const finishedAt = performance.now();
  const totalMs = Math.max(1, Math.round(finishedAt - startedAt));
  const reasoningDurationMs =
    reasoningStartedAt !== null
      ? Math.max(50, Math.round((reasoningEndedAt ?? finishedAt) - reasoningStartedAt))
      : null;

  let tokensPerSec: number | null = null;
  if (completionTokens !== null && completionTokens > 0) {
    const genMs = firstTokenAt !== null ? Math.max(50, finishedAt - firstTokenAt) : totalMs;
    tokensPerSec = Number(((completionTokens / genMs) * 1000).toFixed(1));
  }

  return {
    content,
    reasoning,
    reasoningDurationMs,
    ttftMs,
    totalMs,
    tokensPerSec,
    promptTokens,
    completionTokens,
    totalTokens,
    provider: ogemHeaders.provider,
    region: ogemHeaders.region,
    resolvedModel: ogemHeaders.model,
    // null lets the caller estimate from the model's prices.
    costUsd: usageCost ?? (streamed && !(ogemHeaders.costUsd && ogemHeaders.costUsd > 0) ? null : ogemHeaders.costUsd),
    latencyMs: ogemHeaders.latencyMs,
    overheadUs: ogemHeaders.overheadUs,
    cacheStatus: ogemHeaders.cache,
    status: res.status,
  };
}
