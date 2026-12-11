import type { GatewayInfo } from '../integration/types';
import type { ChatParameters, OpenAIMessagePayload } from '../types';
import { applyModelVariant } from './api';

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
