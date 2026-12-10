export type CanonicalProvider =
  | 'openai'
  | 'anthropic'
  | 'google'
  | 'openrouter'
  | 'xai'
  | 'mistral'
  | 'meta'
  | 'deepseek'
  | 'groq'
  | 'cohere'
  | 'bedrock'
  | 'qwen'
  | 'perplexity'
  | 'ogem'
  | string;

const PROVIDER_ALIAS_MAP: Record<string, string> = {
  openai: 'openai',
  'openai-compatible': 'openai',
  azure: 'openai',
  'azure-openai': 'openai',
  anthropic: 'anthropic',
  claude: 'anthropic',
  google: 'google',
  'google-ai': 'google',
  'google-studio': 'google',
  'google-ai-studio': 'google',
  studio: 'google',
  vertex: 'google',
  'vertex-ai': 'google',
  vertexai: 'google',
  'google-vertex': 'google',
  gemini: 'google',
  openrouter: 'openrouter',
  xai: 'xai',
  'x-ai': 'xai',
  x_ai: 'xai',
  grok: 'xai',
  mistral: 'mistral',
  mistralai: 'mistral',
  'mistral-ai': 'mistral',
  meta: 'meta',
  'meta-llama': 'meta',
  llama: 'meta',
  deepseek: 'deepseek',
  'deepseek-ai': 'deepseek',
  deepseek_ai: 'deepseek',
  groq: 'groq',
  cohere: 'cohere',
  bedrock: 'bedrock',
  'aws-bedrock': 'bedrock',
  amazon: 'bedrock',
  aws: 'bedrock',
  qwen: 'qwen',
  alibaba: 'qwen',
  dashscope: 'qwen',
  perplexity: 'perplexity',
  'perplexity-ai': 'perplexity',
  ogem: 'ogem',
};

const PROVIDER_DISPLAY_NAMES: Record<string, string> = {
  openai: 'OpenAI',
  anthropic: 'Anthropic',
  google: 'Google / Vertex',
  openrouter: 'OpenRouter',
  xai: 'xAI',
  mistral: 'Mistral',
  meta: 'Meta',
  deepseek: 'DeepSeek',
  groq: 'Groq',
  cohere: 'Cohere',
  bedrock: 'AWS Bedrock',
  qwen: 'Qwen',
  perplexity: 'Perplexity',
  ogem: 'Ogem',
};

export function canonicalizeProvider(raw: string | null | undefined): CanonicalProvider {
  const cleaned = (raw || '').trim().toLowerCase();
  if (!cleaned) return 'ogem';
  if (PROVIDER_ALIAS_MAP[cleaned]) {
    return PROVIDER_ALIAS_MAP[cleaned];
  }
  if (cleaned.startsWith('claude')) return 'anthropic';
  if (cleaned.startsWith('gemini') || cleaned.startsWith('vertex') || cleaned.startsWith('google')) {
    return 'google';
  }
  if (cleaned.startsWith('mistral')) return 'mistral';
  if (cleaned.startsWith('deepseek')) return 'deepseek';
  if (cleaned.startsWith('x-ai') || cleaned.startsWith('xai')) return 'xai';
  if (cleaned.startsWith('meta') || cleaned.startsWith('llama')) return 'meta';
  if (cleaned.startsWith('qwen')) return 'qwen';
  if (cleaned.startsWith('bedrock') || cleaned.startsWith('aws')) return 'bedrock';
  return cleaned;
}

export function getProviderDisplayName(raw: string | null | undefined): string {
  const canonical = canonicalizeProvider(raw);
  if (PROVIDER_DISPLAY_NAMES[canonical]) {
    return PROVIDER_DISPLAY_NAMES[canonical];
  }
  return canonical
    .split(/[-_\s]+/)
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(' ');
}

export function inferProviderFromModelId(
  id: string,
  ownedBy?: string,
  tokenizer?: string,
): { rawProvider: string; canonicalProvider: CanonicalProvider } {
  // The maker of the model: the id prefix (anthropic/...), then the family the name
  // shows (claude-* is Anthropic's even when Vertex serves it), then the route.
  let raw = '';
  const slashIdx = id.indexOf('/');
  const lower = id.toLowerCase();
  if (slashIdx > 0) {
    raw = id.slice(0, slashIdx).toLowerCase();
  } else if (lower.startsWith('gpt-') || /^o[134](-|$)/.test(lower) || lower.startsWith('chatgpt-') || lower.startsWith('text-embedding-') || lower.startsWith('tts-') || lower.startsWith('whisper')) {
    raw = 'openai';
  } else if (lower.startsWith('claude-')) {
    raw = 'anthropic';
  } else if (lower.startsWith('gemini-') || lower.startsWith('gemma-')) {
    raw = 'google';
  } else if (lower.startsWith('deepseek')) {
    raw = 'deepseek';
  } else if (lower.startsWith('llama')) {
    raw = 'meta';
  } else if (lower.startsWith('qwen')) {
    raw = 'qwen';
  } else if (lower.startsWith('mistral') || lower.startsWith('codestral')) {
    raw = 'mistral';
  } else if (lower.startsWith('grok')) {
    raw = 'xai';
  } else if (lower.startsWith('sonar')) {
    raw = 'perplexity';
  } else if (lower.startsWith('command')) {
    raw = 'cohere';
  } else if (ownedBy && ownedBy.trim()) {
    raw = ownedBy.trim().toLowerCase();
  } else if (tokenizer && tokenizer.trim()) {
    raw = tokenizer.trim().toLowerCase();
  } else {
    raw = 'ogem';
  }

  return {
    rawProvider: raw,
    canonicalProvider: canonicalizeProvider(raw),
  };
}
