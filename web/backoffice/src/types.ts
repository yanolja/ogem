export type Locale = 'ko' | 'en';

export type ThemeMode = 'light' | 'dark';

export type ViewId = 'chat' | 'models' | 'providers' | 'activity' | 'admin' | 'docs';

export type AuthMode = 'host' | 'oidc' | 'apikey';

export type RBACRole =
  | 'platform_admin'
  | 'org_admin'
  | 'team_admin'
  | 'auditor'
  | 'member'
  | 'viewer'
  | 'service_account'
  | string;

export interface AuthUser {
  id?: string;
  sub: string;
  email?: string;
  name?: string;
  orgId?: string;
  teamId?: string;
  projectId?: string;
  role?: string;
  rbacRole?: string;
  permissions?: string[];
  groups?: string[];
  authMethod?: string;
}

export interface AuthConfig {
  oidcEnabled: boolean;
  providerName: string;
  loginUrl: string;
  logoutUrl: string;
  apiKeyFallbackEnabled: boolean;
  samlEnabled?: boolean;
  samlProviderName?: string;
  samlLoginUrl?: string;
  samlMetadataUrl?: string;
}

export type { HostContextInfo } from './integration/types';

export interface StandaloneConfig {
  baseUrl: string;
  apiKey: string;
}

export interface NormalizedModel {
  id: string;
  name: string;
  provider: string;
  canonicalProvider: string;
  /** The provider the gateway routes this model to (canonical), e.g. openrouter, google */
  routeProvider: string;
  /** The same as the gateway names it, e.g. vertex */
  routeProviderSlug: string;
  created: number;
  contextLength: number;
  maxCompletionTokens: number;
  /** Whether explicit pricing fields were present on the model record */
  hasPricing: boolean;
  /** USD per 1M input tokens */
  inputPricePer1M: number;
  /** USD per 1M output tokens */
  outputPricePer1M: number;
  /** USD per 1M cached input tokens (0 if unavailable) */
  cachedReadPer1M: number;
  modality: string;
  inputModalities: string[];
  outputModalities: string[];
  supportedParameters: string[];
  hasVision: boolean;
  hasAudio: boolean;
  hasTools: boolean;
  hasReasoning: boolean;
  isFree: boolean;
}

export interface ModelEndpointDescriptor {
  name: string;
  modelName: string;
  providerName: string;
  region: string;
  tag: string;
  contextLength: number;
  maxCompletionTokens: number;
  hasPricing: boolean;
  inputPricePer1M: number;
  outputPricePer1M: number;
  cachedReadPer1M: number;
  supportedParameters: string[];
  zdr: boolean;
  status: string;
  rpmLimit?: number;
  tpmLimit?: number;
}

export interface ProviderCapabilities {
  chat: boolean;
  stream: boolean;
  embeddings: boolean;
  images: boolean;
  audio: boolean;
  rerank: boolean;
  textCompletions: boolean;
}

export interface ProviderEntry {
  name: string;
  slug: string;
  canonicalSlug: string;
  description: string;
  type: 'native' | 'preset' | 'custom' | string;
  category: 'enterprise' | 'inference' | 'aggregator' | 'regional' | 'local' | string;
  configured: boolean;
  zdr: boolean;
  capabilities: ProviderCapabilities;
  regions: string[];
  endpointCount: number;
  circuitState: string;
  modelCount: number;
}

export interface ProviderHealthDetail {
  provider: string;
  region?: string;
  status: string;
  circuitState?: string;
  endpoints?: number;
  models?: number;
}

export interface GatewayHealth {
  status: 'healthy' | 'degraded' | 'offline' | 'unknown';
  routableEndpoints: number | null;
  activeProviders: number | null;
  totalModels: number | null;
  routingStrategy: string | null;
  uptimeSeconds: number | null;
  uptimeText: string | null;
  version: string | null;
  providers: ProviderHealthDetail[];
  checkedAt: number;
}

export interface ActivityRequestRecord {
  id: string;
  timestamp: string;
  model: string;
  provider: string;
  region: string;
  promptTokens: number;
  completionTokens: number;
  totalTokens: number;
  costUsd: number;
  latencyMs: number;
  overheadUs: number | null;
  status: number;
  cache: string;
  source: 'server' | 'session';
}

export interface ActivityModelRank {
  model: string;
  provider: string;
  requests: number;
  totalTokens: number;
  costUsd: number;
  avgLatencyMs: number;
}

export interface ActivityData {
  totalRequests: number;
  totalTokens: number;
  totalSpendUsd: number;
  avgLatencyMs: number | null;
  records: ActivityRequestRecord[];
  rankings: ActivityModelRank[];
  serverSupported: boolean;
}

export interface CreditsData {
  totalCredits: number;
  totalUsage: number;
  unlimited: boolean;
}

export type RoutingVariant = '' | ':fast' | ':nitro' | ':floor' | ':free' | ':thinking';
export type RegionTag = '' | 'asia' | 'singapore' | 'tokyo' | 'us';
export type ReasoningEffort = 'auto' | 'low' | 'medium' | 'high';

export interface ChatParameters {
  systemPrompt: string;
  /** null: not sent, the model's default. Several models refuse other values
   *  (GPT-5.6 and GPT-6 Luna take only 1; Claude 4.x on Vertex refuses temperature with top_p). */
  temperature: number | null;
  topP: number | null;
  maxTokens: number;
  reasoningEffort: ReasoningEffort;
  variant: RoutingVariant;
  regionTag: RegionTag;
  sessionAffinity: boolean;
  sessionId: string;
}

export interface ImageAttachment {
  id: string;
  name: string;
  dataUrl: string;
}

export interface MessageTelemetry {
  ttftMs: number | null;
  totalMs: number | null;
  tokensPerSec: number | null;
  promptTokens: number | null;
  completionTokens: number | null;
  totalTokens: number | null;
  costUsd: number | null;
  provider: string | null;
  region: string | null;
  resolvedModel: string | null;
  overheadUs: number | null;
  cacheStatus: string | null;
}

export interface ChatMessage {
  id: string;
  role: 'user' | 'assistant';
  content: string;
  reasoning?: string;
  reasoningDurationMs?: number | null;
  images?: ImageAttachment[];
  createdAt: number;
  streaming?: boolean;
  error?: string;
  telemetry?: MessageTelemetry;
}

export interface ChatPane {
  id: string;
  modelId: string;
  variant: RoutingVariant;
  messages: ChatMessage[];
  isStreaming: boolean;
}

export interface ChatRoom {
  id: string;
  title: string;
  createdAt: number;
  updatedAt: number;
  panes: ChatPane[];
}

export type ContentPart =
  | { type: 'text'; text: string }
  | { type: 'image_url'; image_url: { url: string } };

export interface OpenAIMessagePayload {
  role: 'system' | 'user' | 'assistant';
  content: string | ContentPart[];
}

export interface StreamChunkEvent {
  contentDelta?: string;
  reasoningDelta?: string;
  usage?: {
    prompt_tokens?: number;
    completion_tokens?: number;
    total_tokens?: number;
  };
  headers?: {
    provider: string | null;
    region: string | null;
    model: string | null;
    costUsd: number | null;
    latencyMs: number | null;
    overheadUs: number | null;
    cache: string | null;
  };
}
