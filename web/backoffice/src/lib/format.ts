import type { GatewayInfo } from '../integration/types';
import type { ChatPane, ChatParameters, NormalizedModel, OpenAIMessagePayload } from '../types';
import { applyModelVariant } from './api';

export function formatContext(tokens: number): string {
  if (!tokens || tokens <= 0) return '—';
  if (tokens >= 1_000_000) {
    const val = tokens / 1_000_000;
    return `${Number.isInteger(val) ? val : val.toFixed(1)}M`;
  }
  if (tokens >= 1_000) {
    const val = tokens / 1_000;
    return `${Number.isInteger(val) ? val : val.toFixed(0)}K`;
  }
  return String(tokens);
}

export function formatPricePer1M(
  usdPer1M: number,
  freeLabel = 'Free',
  hasPricing = true,
): string {
  if (!hasPricing || !Number.isFinite(usdPer1M) || usdPer1M < 0) return '—';
  if (usdPer1M === 0) return freeLabel;
  if (usdPer1M < 0.01) return `$${usdPer1M.toFixed(4)}`;
  if (usdPer1M < 1) return `$${usdPer1M.toFixed(3)}`;
  return `$${usdPer1M.toFixed(2)}`;
}

export function formatCompactPricePair(model: NormalizedModel, freeLabel = 'Free'): string {
  if (!model.hasPricing) return '—';
  if (model.isFree) return freeLabel;
  return `${formatPricePer1M(model.inputPricePer1M, freeLabel, true)} / ${formatPricePer1M(model.outputPricePer1M, freeLabel, true)}`;
}

export function formatCostUsd(cost: number | null | undefined): string {
  if (cost === null || cost === undefined || !Number.isFinite(cost)) return '—';
  if (cost === 0) return '$0.00';
  if (cost < 0.0001) return `$${cost.toFixed(6)}`;
  if (cost < 0.01) return `$${cost.toFixed(4)}`;
  if (cost < 10) return `$${cost.toFixed(3)}`;
  return `$${cost.toFixed(2)}`;
}

export function formatDollarSummary(cost: number): string {
  if (!Number.isFinite(cost) || cost < 0) return '—';
  if (cost === 0) return '$0.00';
  if (cost < 0.01) return `$${cost.toFixed(4)}`;
  if (cost < 100) return `$${cost.toFixed(2)}`;
  return `$${new Intl.NumberFormat('en-US', { maximumFractionDigits: 2 }).format(cost)}`;
}

export function formatNumber(n: number | null | undefined): string {
  if (n === null || n === undefined || !Number.isFinite(n)) return '—';
  return new Intl.NumberFormat('en-US').format(Math.round(n));
}

export function formatCompactNumber(n: number | null | undefined): string {
  if (n === null || n === undefined || !Number.isFinite(n)) return '—';
  if (n >= 1_000_000_000) return `${(n / 1_000_000_000).toFixed(2)}B`;
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}K`;
  return new Intl.NumberFormat('en-US').format(Math.round(n));
}

export function formatLatencyMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms)) return '—';
  if (ms >= 1000) return `${(ms / 1000).toFixed(2)}s`;
  return `${Math.round(ms)}ms`;
}

export function formatOverheadUs(us: number | null | undefined): string {
  if (us === null || us === undefined || !Number.isFinite(us)) return '';
  if (us >= 1000) return `${(us / 1000).toFixed(1)}ms gw`;
  return `${Math.round(us)}µs gw`;
}

export function formatUptime(seconds: number | null, text: string | null): string {
  if (text && text.trim()) return text.trim();
  if (seconds === null || !Number.isFinite(seconds) || seconds < 0) return '—';
  const days = Math.floor(seconds / 86400);
  const hours = Math.floor((seconds % 86400) / 3600);
  const mins = Math.floor((seconds % 3600) / 60);
  if (days > 0) return `${days}d ${hours}h`;
  if (hours > 0) return `${hours}h ${mins}m`;
  return `${mins}m`;
}

export function formatTimestamp(ts: string): string {
  const date = new Date(ts);
  if (Number.isNaN(date.getTime())) return ts;
  return date.toLocaleTimeString([], {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  });
}

export function formatFullTimestamp(ts: string): string {
  const date = new Date(ts);
  if (Number.isNaN(date.getTime())) return ts;
  return date.toLocaleString([], {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  });
}

export function estimateCostFromModel(
  model: NormalizedModel | undefined,
  promptTokens: number | null,
  completionTokens: number | null,
): number | null {
  if (!model || !model.hasPricing || promptTokens === null || completionTokens === null) {
    return null;
  }
  const input = (promptTokens / 1_000_000) * model.inputPricePer1M;
  const output = (completionTokens / 1_000_000) * model.outputPricePer1M;
  return input + output;
}

export function createSessionId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `sess_${crypto.randomUUID().slice(0, 12)}`;
  }
  return `sess_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
}

// A model that answers a chat request: it reads text and writes text. Embedding, image,
// speech (text -> audio) and transcription (audio -> text) models do not, and Chat
// showed "This is not a chat model" for them.
export function isChatModel(m: NormalizedModel): boolean {
  const inText = m.inputModalities.length === 0 || m.inputModalities.includes('text');
  const outText = m.outputModalities.length === 0 || m.outputModalities.includes('text');
  return (
    inText &&
    outText &&
    !m.outputModalities.includes('embeddings') &&
    !m.outputModalities.includes('image') &&
    !/embedding|(^|[-/])tts|transcribe|whisper/i.test(m.id)
  );
}

export function pickDefaultPaneModels(models: NormalizedModel[]): string[] {
  if (models.length === 0) return [];
  const chatModels = models.filter(isChatModel);
  const pool = chatModels.length > 0 ? chatModels : models;

  const picked: string[] = [];
  const preferredPatterns = [
    /claude-opus-4|claude-sonnet-4|claude/i,
    /gpt-5|gpt-4\.1|gpt-4o|gpt-6/i,
    /gemini-2\.5|gemini-3|gemini/i,
  ];

  for (const rx of preferredPatterns) {
    const match = pool.find((m) => rx.test(m.id) && !picked.includes(m.id));
    if (match) {
      picked.push(match.id);
      if (picked.length === 2) break;
    }
  }

  for (const m of pool) {
    if (picked.length >= 2) break;
    if (!picked.includes(m.id)) {
      picked.push(m.id);
    }
  }

  return picked;
}

export type ComparePresetKind = 'frontier' | 'fast' | 'cost' | 'reasoning';

export function pickComparePresetModels(
  models: NormalizedModel[],
  preset: ComparePresetKind,
): string[] {
  const chatModels = models.filter(isChatModel);
  const pool = chatModels.length > 0 ? chatModels : models;
  if (pool.length === 0) return [];

  if (preset === 'cost') {
    const priced = pool.filter((m) => m.hasPricing);
    const source = priced.length > 0 ? priced : pool;
    return [...source]
      .sort((a, b) => a.inputPricePer1M + a.outputPricePer1M - (b.inputPricePer1M + b.outputPricePer1M))
      .slice(0, 3)
      .map((m) => m.id);
  }

  if (preset === 'reasoning') {
    const reasoningPool = pool.filter((m) => m.hasReasoning);
    const source = reasoningPool.length > 0 ? reasoningPool : pool;
    const seen = new Set<string>();
    const picked: string[] = [];
    for (const m of source) {
      if (picked.length >= 3) break;
      if (!seen.has(m.canonicalProvider)) {
        seen.add(m.canonicalProvider);
        picked.push(m.id);
      }
    }
    for (const m of source) {
      if (picked.length >= 3) break;
      if (!picked.includes(m.id)) picked.push(m.id);
    }
    return picked;
  }

  const seenProviders = new Set<string>();
  const picked: string[] = [];
  const sorted =
    preset === 'frontier'
      ? [...pool].sort(
          (a, b) => b.outputPricePer1M - a.outputPricePer1M || b.contextLength - a.contextLength,
        )
      : [...pool].sort((a, b) => {
          const aFast = /(flash|mini|haiku|instant|fast|lite)/i.test(a.id) ? 0 : 1;
          const bFast = /(flash|mini|haiku|instant|fast|lite)/i.test(b.id) ? 0 : 1;
          return aFast - bFast || a.inputPricePer1M - b.inputPricePer1M;
        });

  for (const m of sorted) {
    if (picked.length >= 3) break;
    if (!seenProviders.has(m.canonicalProvider)) {
      seenProviders.add(m.canonicalProvider);
      picked.push(m.id);
    }
  }
  for (const m of sorted) {
    if (picked.length >= 3) break;
    if (!picked.includes(m.id)) {
      picked.push(m.id);
    }
  }
  return picked;
}

export function exportRoomToMarkdown(title: string, panes: ChatPane[]): string {
  const lines: string[] = [];
  lines.push(`# ${title || 'Ogem Multi-Model Session'}`);
  lines.push(`Exported: ${new Date().toISOString()}`);
  lines.push('');

  for (const pane of panes) {
    const headingModel = applyModelVariant(pane.modelId || 'Unassigned', pane.variant);
    lines.push(`## Model: \`${headingModel}\``);
    lines.push('');
    for (const msg of pane.messages) {
      if (msg.role === 'user') {
        lines.push(`### User`);
        lines.push(msg.content);
        lines.push('');
      } else {
        lines.push(`### Assistant (${msg.telemetry?.resolvedModel || headingModel})`);
        if (msg.reasoning) {
          lines.push('<details><summary>Reasoning</summary>');
          lines.push('');
          lines.push(msg.reasoning);
          lines.push('</details>');
          lines.push('');
        }
        lines.push(msg.error ? `> Error: ${msg.error}` : msg.content);
        if (msg.telemetry) {
          const meta: string[] = [];
          if (msg.telemetry.ttftMs !== null) meta.push(`TTFT ${formatLatencyMs(msg.telemetry.ttftMs)}`);
          if (msg.telemetry.tokensPerSec !== null) meta.push(`${msg.telemetry.tokensPerSec} tok/s`);
          if (msg.telemetry.totalTokens !== null) meta.push(`${msg.telemetry.totalTokens} tokens`);
          if (msg.telemetry.costUsd !== null) meta.push(formatCostUsd(msg.telemetry.costUsd));
          if (meta.length > 0) {
            lines.push('');
            lines.push(`_${meta.join(' · ')}_`);
          }
        }
        lines.push('');
      }
    }
    lines.push('---');
    lines.push('');
  }
  return lines.join('\n');
}

export type CodeSnippetLang = 'curl' | 'typescript' | 'python' | 'anthropic' | 'claudecode';

export interface SnippetInput {
  baseUrl: string;
  modelId: string;
  messages: OpenAIMessagePayload[];
  params: ChatParameters;
  /** The API gateway in front of Ogem, when baseUrl may be it. */
  gateway?: GatewayInfo | null;
}

function sanitizeMessagesForSnippet(messages: OpenAIMessagePayload[]): OpenAIMessagePayload[] {
  if (messages.length === 0) {
    return [{ role: 'user', content: 'Summarize the key advantages of a multi-provider AI gateway.' }];
  }
  return messages.map((m) => {
    if (typeof m.content === 'string') return m;
    return {
      role: m.role,
      content: m.content.map((part) =>
        part.type === 'image_url'
          ? { type: 'image_url' as const, image_url: { url: 'data:image/png;base64,<BASE64_IMAGE>' } }
          : part,
      ),
    };
  });
}

export function generateCodeSnippet(lang: CodeSnippetLang, input: SnippetInput): string {
  const cleanBase = input.baseUrl.replace(/\/+$/, '');
  // Through an API gateway the caller uses the gateway's key and the gateway's
  // registered /v1 operations; direct calls use an Ogem key and /api/v1.
  const gateway = input.gateway ?? null;
  const viaGateway = gateway !== null && cleanBase === gateway.url.replace(/\/+$/, '');
  const apiPrefix = viaGateway ? '/v1' : '/api/v1';
  const keyEnv = viaGateway ? gateway.keyEnv : 'OGEM_API_KEY';
  const model = applyModelVariant(input.modelId || 'openai/gpt-6.2-sol', input.params.variant);
  const messages = sanitizeMessagesForSnippet(input.messages);

  const extraHeaders: Record<string, string> = {};
  if (input.params.regionTag) {
    extraHeaders['X-Ogem-Tags'] = input.params.regionTag;
  }
  if (input.params.sessionAffinity && input.params.sessionId) {
    extraHeaders['X-Session-ID'] = input.params.sessionId;
  }

  if (lang === 'curl') {
    const headerLines = [
      `  -H "Authorization: Bearer $${keyEnv}"`,
      `  -H "Content-Type: application/json"`,
      ...Object.entries(extraHeaders).map(([k, v]) => `  -H "${k}: ${v}"`),
    ].join(' \\\n');

    const payload: Record<string, unknown> = {
      model,
      messages,
      ...(input.params.temperature !== null ? { temperature: input.params.temperature } : {}),
      max_tokens: input.params.maxTokens,
      stream: true,
    };
    if (input.params.reasoningEffort !== 'auto') {
      payload.reasoning_effort = input.params.reasoningEffort;
    }

    return `curl -N ${cleanBase}${apiPrefix}/chat/completions \\\n${headerLines} \\\n  -d '${JSON.stringify(payload, null, 2)}'`;
  }

  if (lang === 'typescript') {
    const headersBlock =
      Object.keys(extraHeaders).length > 0
        ? `,\n  defaultHeaders: ${JSON.stringify(extraHeaders, null, 2).replace(/\n/g, '\n  ')}`
        : '';

    return `import OpenAI from 'openai';

const client = new OpenAI({
  baseURL: '${cleanBase}${apiPrefix}',
  apiKey: process.env.${keyEnv}${headersBlock},
});

const stream = await client.chat.completions.create({
  model: '${model}',
  messages: ${JSON.stringify(messages, null, 2).replace(/\n/g, '\n  ')},
${input.params.temperature !== null ? `  temperature: ${input.params.temperature},\n` : ''}  max_tokens: ${input.params.maxTokens},
  stream: true,
  stream_options: { include_usage: true },
});

for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta?.content ?? '');
}`;
  }

  if (lang === 'python') {
    const headersArg =
      Object.keys(extraHeaders).length > 0
        ? `,\n    default_headers=${JSON.stringify(extraHeaders)}`
        : '';

    return `import os
from openai import OpenAI

client = OpenAI(
    base_url="${cleanBase}${apiPrefix}",
    api_key=os.environ["${keyEnv}"]${headersArg},
)

stream = client.chat.completions.create(
    model="${model}",
    messages=${JSON.stringify(messages, null, 4).replace(/\n/g, '\n    ')},
${input.params.temperature !== null ? `    temperature=${input.params.temperature},\n` : ''}    max_tokens=${input.params.maxTokens},
    stream=True,
    stream_options={"include_usage": True},
)

for chunk in stream:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)`;
  }

  if (lang === 'anthropic') {
    const systemMsg = messages.find((m) => m.role === 'system');
    const nonSystem = messages.filter((m) => m.role !== 'system');
    const systemProp =
      systemMsg && typeof systemMsg.content === 'string'
        ? `\n  system: ${JSON.stringify(systemMsg.content)},`
        : '';
    const anthropicHeaders =
      Object.keys(extraHeaders).length > 0
        ? `,\n  defaultHeaders: ${JSON.stringify(extraHeaders, null, 2).replace(/\n/g, '\n  ')}`
        : '';

    return `import Anthropic from '@anthropic-ai/sdk';

const client = new Anthropic({
  baseURL: '${cleanBase}',
  apiKey: process.env.${keyEnv}${anthropicHeaders},
});

const message = await client.messages.create({
  model: '${model}',
  max_tokens: ${input.params.maxTokens},${systemProp}
  messages: ${JSON.stringify(
    nonSystem.map((m) => ({
      role: m.role,
      content: typeof m.content === 'string' ? m.content : '[multimodal content]',
    })),
    null,
    2,
  ).replace(/\n/g, '\n  ')},
});

console.log(message.content);`;
  }

  // ogem run starts a local proxy from a config; it does not point at a remote gateway.
  return `export ANTHROPIC_BASE_URL="${cleanBase}"
export ANTHROPIC_AUTH_TOKEN="$${keyEnv}"
export ANTHROPIC_MODEL="${model}"
claude`;
}

// A pane that still has no messages and holds a model Chat cannot use (a room saved
// before Chat listed chat models only) gets a chat model another pane does not use.
export function replaceNonChatPaneModels<R extends { panes: { modelId: string; messages: unknown[] }[] }>(
  room: R,
  models: NormalizedModel[],
): R {
  const byId = new Map(models.map((m) => [m.id, m]));
  const stale = (modelId: string) => {
    const m = byId.get(modelId);
    return m !== undefined && !isChatModel(m);
  };
  if (!room.panes.some((p) => p.messages.length === 0 && stale(p.modelId))) return room;
  const taken = new Set(room.panes.map((p) => p.modelId));
  const spare = pickDefaultPaneModels(models).concat(models.filter(isChatModel).map((m) => m.id));
  const panes = room.panes.map((p) => {
    if (p.messages.length > 0 || !stale(p.modelId)) return p;
    const next = spare.find((id) => !taken.has(id));
    if (!next) return p;
    taken.add(next);
    return { ...p, modelId: next };
  });
  return { ...room, panes };
}
