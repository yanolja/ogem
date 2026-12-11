import type {
  OpenAIMessagePayload,
  ReasoningEffort,
  RegionTag,
  RoutingVariant,
  StreamChunkEvent,
} from '../types';
import {
  type ApiClientContext,
  ApiError,
  applyModelVariant,
  authedFetch,
  parseErrorResponse,
  readableErrorMessage,
} from './api';
import { embeddedChatUrl } from './host';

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
  // Embedded in a host console, chat goes through the host's gateway when it has one.
  const hostChatUrl = ctx.mode === 'host' ? embeddedChatUrl() ?? undefined : undefined;

  const res = await authedFetch(
    ctx,
    '/api/v1/chat/completions',
    {
      method: 'POST',
      headers: customHeaders,
      body: JSON.stringify(body),
      signal,
    },
    hostChatUrl,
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
