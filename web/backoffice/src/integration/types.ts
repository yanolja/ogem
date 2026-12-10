import type { Locale } from '../types';

/** What the host console told the page when it embedded it. */
export interface HostContextInfo {
  mode: 'host' | 'standalone';
  ready: boolean;
  projectId: string | null;
  userId: string | null;
  projectRoles: string[];
  locale: Locale;
  initError: string | null;
}

/** An API gateway in front of this Ogem that callers use (shown in Docs). */
export interface GatewayInfo {
  /** Base URL of this service on the gateway, e.g. https://api.example.com/services/ogem */
  url: string;
  /** Env var name the snippets read the gateway API key from. */
  keyEnv: string;
  /** Label of the gateway mode in Docs. */
  label: string;
}

/**
 * A host console that embeds the workbench in an iframe and signs its users in.
 * Ogem ships the standalone implementation; a distribution replaces it at build
 * time by pointing the OGEM_UI_INTEGRATION env var at its own module (see vite.config.ts).
 */
export interface HostIntegration {
  /** Shown where the page names the host, e.g. a project badge. */
  name: string;
  /** True when the page runs embedded in the host console. */
  isEmbedded(): boolean;
  /** Waits for the host's context (project, user, locale). */
  init(): Promise<HostContextInfo>;
  /** Headers that authenticate API calls made for the host's user. */
  authHeaders(forceRefresh?: boolean): Promise<Record<string, string>>;
  /** URL chat requests go to when embedded (through the gateway), or null for this origin. */
  embeddedChatUrl(): string | null;
  /** The gateway callers use, or null. */
  gateway: GatewayInfo | null;
  /** Host console URL linked from the standalone connect dialog, or ''. */
  consoleUrl: string;
}
