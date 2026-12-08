/**
 * Helper functions and constants for the Ogem JavaScript SDK
 */

import type { ChatCompletionMessageParam } from './types';

// Model constants (December 2026 frontier models)
export const Models = {
  // OpenAI models
  GPT_6_2_ASTRA: 'gpt-6.2-astra',
  GPT_6_2_SOL: 'gpt-6.2-sol',
  GPT_6_LUNA: 'gpt-6-luna',
  GPT_5_4: 'gpt-5.4',
  GPT_5_4_MINI: 'gpt-5.4-mini',
  GPT_IMAGE_1_5: 'gpt-image-1.5',
  GPT_4O_TRANSCRIBE: 'gpt-4o-transcribe',
  GPT_4O_MINI_TTS: 'gpt-4o-mini-tts',

  // Anthropic Claude models
  CLAUDE_FABLE_5_2: 'claude-fable-5-2',
  CLAUDE_OPUS_5_5: 'claude-opus-5-5',
  CLAUDE_SONNET_5_5: 'claude-sonnet-5-5',
  CLAUDE_HAIKU_5_5: 'claude-haiku-5-5',
  CLAUDE_SONNET_4_6: 'claude-sonnet-4-6',
  CLAUDE_HAIKU_4_5: 'claude-haiku-4-5',

  // Google Gemini / Vertex models
  GEMINI_4_CARBON: 'gemini-4-carbon',
  GEMINI_4_NEON: 'gemini-4-neon',
  GEMINI_3_8_FLASH: 'gemini-3.8-flash',
  GEMINI_3_5_FLASH_LITE: 'gemini-3.5-flash-lite',
  GEMINI_EMBEDDING_2: 'gemini-embedding-2',

  // xAI Grok models
  GROK_4_7: 'grok-4.7',
  GROK_4_20_REASONING: 'grok-4.20-reasoning',
  GROK_CODE_FAST: 'grok-code-fast',

  // Mistral models
  MISTRAL_LARGE_4_0: 'mistral-large-4-0',
  MISTRAL_MEDIUM_3_5: 'mistral-medium-3-5',
  MISTRAL_SMALL_2603: 'mistral-small-2603',

  // Cohere models
  COMMAND_A_PLUS_05_2026: 'command-a-plus-05-2026',
  COMMAND_A_03_2025: 'command-a-03-2025',
  EMBED_V4_0: 'embed-v4.0',
  RERANK_V4_0_PRO: 'rerank-v4.0-pro',
  RERANK_V4_0_FAST: 'rerank-v4.0-fast',

  // Groq models
  GPT_OSS_120B: 'openai/gpt-oss-120b',
  GPT_OSS_20B: 'openai/gpt-oss-20b',
  QWEN3_8_27B: 'qwen/qwen3.8-27b',
  WHISPER_LARGE_V3_TURBO: 'whisper-large-v3-turbo',

  // Embedding models
  TEXT_EMBEDDING_3_SMALL: 'text-embedding-3-small',
  TEXT_EMBEDDING_3_LARGE: 'text-embedding-3-large',
} as const;

// Role constants
export const Roles = {
  SYSTEM: 'system',
  USER: 'user',
  ASSISTANT: 'assistant',
  TOOL: 'tool',
  FUNCTION: 'function',
} as const;

// Finish reason constants
export const FinishReasons = {
  STOP: 'stop',
  LENGTH: 'length',
  FUNCTION_CALL: 'function_call',
  TOOL_CALLS: 'tool_calls',
  CONTENT_FILTER: 'content_filter',
} as const;

// Response format helpers
export const ResponseFormats = {
  TEXT: { type: 'text' as const },
  JSON: { type: 'json_object' as const },
} as const;

// Message creation helpers
export function createSystemMessage(content: string): ChatCompletionMessageParam {
  return {
    role: 'system',
    content,
  };
}

export function createUserMessage(content: string): ChatCompletionMessageParam {
  return {
    role: 'user',
    content,
  };
}

export function createAssistantMessage(content: string): ChatCompletionMessageParam {
  return {
    role: 'assistant',
    content,
  };
}

export function createToolMessage(
  content: string,
  toolCallId: string
): ChatCompletionMessageParam {
  return {
    role: 'tool',
    content,
    tool_call_id: toolCallId,
  };
}

export function createFunctionMessage(
  content: string,
  name: string
): ChatCompletionMessageParam {
  return {
    role: 'function',
    content,
    name,
  };
}

// Utility functions
export function isStreamingParams(params: any): boolean {
  return params?.stream === true;
}

export function validateModel(model: string): void {
  if (!model || typeof model !== 'string') {
    throw new Error('Model must be a non-empty string');
  }
}

export function validateMessages(messages: any[]): void {
  if (!Array.isArray(messages) || messages.length === 0) {
    throw new Error('Messages must be a non-empty array');
  }
  
  for (const [index, message] of messages.entries()) {
    if (!message || typeof message !== 'object') {
      throw new Error(`Message at index ${index} must be an object`);
    }
    
    if (!message.role || typeof message.role !== 'string') {
      throw new Error(`Message at index ${index} must have a valid role`);
    }
    
    const validRoles = ['system', 'user', 'assistant', 'tool', 'function'];
    if (!validRoles.includes(message.role)) {
      throw new Error(`Message at index ${index} has invalid role: ${message.role}`);
    }
  }
}

export function formatTokenUsage(usage: { prompt_tokens: number; completion_tokens?: number; total_tokens: number }): string {
  const prompt = usage.prompt_tokens;
  const completion = usage.completion_tokens ?? 0;
  const total = usage.total_tokens;
  
  return `${prompt} prompt + ${completion} completion = ${total} tokens`;
}

export function calculateCostEstimate(
  usage: { total_tokens: number },
  model: string
): number | null {
  // Blended rough cost estimates per 1K tokens (for authoritative cost, inspect X-Ogem-Cost-USD)
  const costPer1K: Record<string, number> = {
    'gpt-6.2-astra': 0.008,
    'gpt-6.2-sol': 0.004,
    'gpt-6-luna': 0.001,
    'gpt-5.4': 0.005,
    'gpt-5.4-mini': 0.0005,
    'claude-fable-5-2': 0.015,
    'claude-opus-5-5': 0.012,
    'claude-sonnet-5-5': 0.006,
    'claude-haiku-5-5': 0.001,
    'gemini-4-carbon': 0.005,
    'gemini-4-neon': 0.002,
    'gemini-3.8-flash': 0.0004,
    'gemini-3.5-flash-lite': 0.00015,
    'grok-4.7': 0.006,
    'mistral-large-4-0': 0.004,
    'text-embedding-3-small': 0.00002,
    'text-embedding-3-large': 0.00013,
  };
  
  const rate = costPer1K[model];
  if (!rate) return null;
  
  return (usage.total_tokens / 1000) * rate;
}

// Type guards
export function isChatCompletion(obj: any): obj is import('./types').ChatCompletion {
  return obj && obj.object === 'chat.completion' && Array.isArray(obj.choices);
}

export function isChatCompletionChunk(obj: any): obj is import('./types').ChatCompletionChunk {
  return obj && obj.object === 'chat.completion.chunk' && Array.isArray(obj.choices);
}

export function isEmbeddingResponse(obj: any): obj is import('./types').EmbeddingResponse {
  return obj && obj.object === 'list' && Array.isArray(obj.data) && obj.data.every((item: any) => item.object === 'embedding');
}

// Request ID utilities
export function generateRequestId(): string {
  return `req_${Date.now()}_${Math.random().toString(36).substring(2, 15)}`;
}

export function extractRequestId(headers: Headers): string | undefined {
  return headers.get('x-request-id') || headers.get('request-id') || undefined;
}