/**
 * Chat completion resource
 */

import type { 
  ChatCompletion,
  ChatCompletionChunk,
  ChatCompletionCreateParams,
  ChatCompletionCreateParamsStreaming,
  ChatCompletionCreateParamsNonStreaming
} from '../types';
import { ValidationError } from '../errors';
import type { Ogem } from '../client';

export class ChatCompletions {
  constructor(private client: Ogem) {}

  /**
   * Create a chat completion
   */
  create(params: ChatCompletionCreateParamsNonStreaming): Promise<ChatCompletion>;
  create(params: ChatCompletionCreateParamsStreaming): Promise<AsyncIterable<ChatCompletionChunk>>;
  create(params: ChatCompletionCreateParams): Promise<ChatCompletion | AsyncIterable<ChatCompletionChunk>>;
  create(
    params: ChatCompletionCreateParams
  ): Promise<ChatCompletion | AsyncIterable<ChatCompletionChunk>> {
    if (!params.model) {
      throw new ValidationError('model is required');
    }
    if (!params.messages || params.messages.length === 0) {
      throw new ValidationError('messages is required and cannot be empty');
    }

    if (params.stream) {
      return this.createStream(params);
    }

    return this.client.request<ChatCompletion>('/v1/chat/completions', {
      method: 'POST',
      body: params
    });
  }

  private async createStream(
    params: ChatCompletionCreateParamsStreaming
  ): Promise<AsyncIterable<ChatCompletionChunk>> {
    const response = await this.client.request<Response>('/v1/chat/completions', {
      method: 'POST',
      body: params,
      stream: true
    });

    return this.parseStream(response);
  }

  private async *parseStream(response: Response): AsyncIterable<ChatCompletionChunk> {
    if (!response.body) {
      throw new Error('No response body for streaming');
    }

    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';

    const parseLine = (rawLine: string): ChatCompletionChunk | 'DONE' | null => {
      const trimmed = rawLine.trim();
      if (!trimmed || trimmed.startsWith(':') || !trimmed.startsWith('data:')) {
        return null;
      }
      const data = trimmed.slice(5).trim();
      if (!data) return null;
      if (data === '[DONE]') return 'DONE';
      try {
        return JSON.parse(data) as ChatCompletionChunk;
      } catch (error) {
        console.warn('Failed to parse stream chunk:', error);
        return null;
      }
    };

    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) {
          buffer += decoder.decode();
          break;
        }

        buffer += decoder.decode(value, { stream: true });
        const lines = buffer.split('\n');
        buffer = lines.pop() ?? '';

        for (const line of lines) {
          const parsed = parseLine(line);
          if (parsed === 'DONE') return;
          if (parsed) yield parsed;
        }
      }

      if (buffer.trim()) {
        const parsed = parseLine(buffer);
        if (parsed && parsed !== 'DONE') {
          yield parsed;
        }
      }
    } finally {
      reader.releaseLock();
    }
  }
}

export class Chat {
  readonly completions: ChatCompletions;

  constructor(client: Ogem) {
    this.completions = new ChatCompletions(client);
  }
}