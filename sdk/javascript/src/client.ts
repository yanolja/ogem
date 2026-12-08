/**
 * Main Ogem client class
 */

import type { 
  OgemConfig, 
  RequestOptions,
  HealthResponse,
  StatsResponse,
  CacheStatsResponse,
  TenantUsageResponse
} from './types';
import { 
  OgemError, 
  ValidationError,
  createErrorFromResponse
} from './errors';
import { Chat } from './resources/chat';
import { Embeddings } from './resources/embeddings';
import { Models } from './resources/models';

declare const process: { env?: Record<string, string | undefined> } | undefined;

function readEnv(name: string): string | undefined {
  if (typeof process !== 'undefined' && process && process.env) {
    return process.env[name];
  }
  return undefined;
}

type AbortSignalWithAny = typeof AbortSignal & {
  any?: (signals: AbortSignal[]) => AbortSignal;
};

function composeAbortSignals(
  timeoutSignal: AbortSignal,
  callerSignal?: AbortSignal
): { signal: AbortSignal; cleanup: () => void } {
  if (!callerSignal) {
    return { signal: timeoutSignal, cleanup: () => {} };
  }

  const abortSignalCtor = AbortSignal as AbortSignalWithAny;
  if (typeof abortSignalCtor.any === 'function') {
    return {
      signal: abortSignalCtor.any([timeoutSignal, callerSignal]),
      cleanup: () => {},
    };
  }

  // Fallback for Node 18 / runtimes without AbortSignal.any
  const combined = new AbortController();
  const onCallerAbort = () => combined.abort(callerSignal.reason);
  const onTimeoutAbort = () => combined.abort(timeoutSignal.reason);

  if (callerSignal.aborted) {
    onCallerAbort();
    return { signal: combined.signal, cleanup: () => {} };
  }
  if (timeoutSignal.aborted) {
    onTimeoutAbort();
    return { signal: combined.signal, cleanup: () => {} };
  }

  callerSignal.addEventListener('abort', onCallerAbort, { once: true });
  timeoutSignal.addEventListener('abort', onTimeoutAbort, { once: true });

  return {
    signal: combined.signal,
    cleanup: () => {
      callerSignal.removeEventListener('abort', onCallerAbort);
      timeoutSignal.removeEventListener('abort', onTimeoutAbort);
    },
  };
}

/**
 * Main Ogem client for making API requests.
 */
export class Ogem {
  readonly baseURL: string;
  readonly apiKey: string;
  private _tenantId?: string;
  readonly timeout: number;
  private _debug: boolean;
  private readonly fetchFn: typeof fetch;

  // Resources
  readonly chat: Chat;
  readonly embeddings: Embeddings;
  readonly models: Models;

  /**
   * Create a new Ogem client.
   *
   * Falls back to `OGEM_BASE_URL`, `OGEM_API_KEY`, and `OGEM_TENANT_ID`
   * environment variables when running in Node.js.
   *
   * @param config - Configuration options
   */
  constructor(config: OgemConfig = {}) {
    const baseURL = config.baseURL ?? readEnv('OGEM_BASE_URL');
    const apiKey = config.apiKey ?? readEnv('OGEM_API_KEY');
    const tenantId = config.tenantId ?? readEnv('OGEM_TENANT_ID');

    if (!baseURL) {
      throw new ValidationError('baseURL is required (pass baseURL or set OGEM_BASE_URL)');
    }
    if (!apiKey) {
      throw new ValidationError('apiKey is required (pass apiKey or set OGEM_API_KEY)');
    }

    const resolvedFetch = config.fetch ?? globalThis.fetch;
    if (typeof resolvedFetch !== 'function') {
      throw new OgemError('Global fetch is unavailable; Node.js >= 18.0.0 or a custom fetch implementation is required');
    }

    this.baseURL = baseURL.replace(/\/+$/, '');
    this.apiKey = apiKey;
    this._tenantId = tenantId;
    this.timeout = config.timeout ?? 30000;
    this._debug = config.debug ?? false;
    this.fetchFn = resolvedFetch;

    // Initialize resources
    this.chat = new Chat(this);
    this.embeddings = new Embeddings(this);
    this.models = new Models(this);
  }

  get tenantId(): string | undefined {
    return this._tenantId;
  }

  get debug(): boolean {
    return this._debug;
  }

  /**
   * Make an HTTP request to the Ogem API.
   */
  async request<T = any>(
    endpoint: string,
    options: RequestOptions = {}
  ): Promise<T> {
    const url = `${this.baseURL}/${endpoint.replace(/^\/+/, '')}`;
    const {
      method = 'GET',
      body,
      headers: customHeaders = {},
      signal,
      stream = false
    } = options;

    // Build headers
    const headers: Record<string, string> = {
      'Authorization': `Bearer ${this.apiKey}`,
      'User-Agent': `ogem-js/1.0.0`,
      ...customHeaders
    };

    if (this.tenantId) {
      headers['X-Tenant-ID'] = this.tenantId;
    }

    if (body && typeof body === 'object') {
      headers['Content-Type'] = 'application/json';
    }

    if (stream) {
      headers['Accept'] = 'text/event-stream';
      headers['Cache-Control'] = 'no-cache';
    }

    if (this.debug) {
      console.log(`DEBUG: ${method} ${url}`);
      if (body) {
        console.log('DEBUG: Request body:', JSON.stringify(body, null, 2));
      }
    }

    // Create AbortController for timeout and compose with any caller-supplied AbortSignal
    const controller = new AbortController();
    const timeoutId = setTimeout(() => controller.abort(new Error('Request timed out')), this.timeout);
    const { signal: finalSignal, cleanup } = composeAbortSignals(controller.signal, signal);

    try {
      const response = await this.fetchFn(url, {
        method,
        headers,
        body: body ? JSON.stringify(body) : undefined,
        signal: finalSignal
      });

      clearTimeout(timeoutId);

      if (this.debug) {
        console.log(`DEBUG: Response status: ${response.status}`);
      }

      if (!response.ok) {
        cleanup();
        await this.handleErrorResponse(response);
      }

      if (stream) {
        return response as any;
      }

      const data = await response.json();
      cleanup();
      return data;

    } catch (error) {
      clearTimeout(timeoutId);
      cleanup();
      
      if (error instanceof OgemError) {
        throw error;
      }
      
      if (error instanceof Error) {
        if (signal?.aborted && !controller.signal.aborted) {
          throw new OgemError('Request aborted', error);
        }
        if (controller.signal.aborted || error.name === 'AbortError') {
          throw new OgemError('Request timed out', error);
        }
        throw new OgemError(`Request failed: ${error.message}`, error);
      }
      
      throw new OgemError('Unknown error occurred');
    }
  }

  /**
   * Handle error responses from the API.
   */
  private async handleErrorResponse(response: Response): Promise<never> {
    let errorData: any;
    
    try {
      errorData = await response.json();
    } catch {
      errorData = { message: response.statusText || `HTTP ${response.status}` };
    }

    const retryAfterHeader = response.headers.get('retry-after');
    const parsedRetryAfter = retryAfterHeader ? Number(retryAfterHeader) : undefined;
    const retryAfter =
      parsedRetryAfter !== undefined && !Number.isNaN(parsedRetryAfter)
        ? parsedRetryAfter
        : undefined;

    const error = createErrorFromResponse(response.status, errorData, retryAfter);
    throw error;
  }

  /**
   * Check the health status of the Ogem server.
   */
  async health(): Promise<HealthResponse> {
    return this.request<HealthResponse>('/health');
  }

  /**
   * Get server statistics (requires appropriate permissions).
   */
  async stats(): Promise<StatsResponse> {
    return this.request<StatsResponse>('/stats');
  }

  /**
   * Get cache statistics (requires appropriate permissions).
   */
  async cacheStats(): Promise<CacheStatsResponse> {
    return this.request<CacheStatsResponse>('/cache/stats');
  }

  /**
   * Get tenant usage metrics (requires appropriate permissions).
   */
  async tenantUsage(tenantId?: string): Promise<TenantUsageResponse> {
    const id = tenantId || this.tenantId;
    if (!id) {
      throw new ValidationError('tenantId is required');
    }
    return this.request<TenantUsageResponse>(`/tenants/${id}/usage`);
  }

  /**
   * Clear all cache entries (requires appropriate permissions).
   */
  async clearCache(): Promise<{ message: string; timestamp: string }> {
    return this.request('/cache/clear', { method: 'POST' });
  }

  /**
   * Clear cache for a specific tenant (requires appropriate permissions).
   */
  async clearTenantCache(tenantId?: string): Promise<{ message: string; tenant_id: string; timestamp: string }> {
    const id = tenantId || this.tenantId;
    if (!id) {
      throw new ValidationError('tenantId is required');
    }
    return this.request(`/cache/clear/tenant/${id}`, { method: 'POST' });
  }

  /**
   * Update the tenant ID for subsequent requests.
   */
  setTenantId(tenantId: string): void {
    this._tenantId = tenantId;
  }

  /**
   * Enable or disable debug logging.
   */
  setDebug(debug: boolean): void {
    this._debug = debug;
  }
}