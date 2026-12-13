import { Suspense, lazy, useCallback, useEffect, useState } from 'react';
import { AlertCircle, RefreshCw } from 'lucide-react';
import { type TranslationStrings, getCachedLocale, loadLocale } from './i18n';
import type {
  ActivityData,
  ActivityRequestRecord,
  AuthConfig,
  AuthMode,
  AuthUser,
  ChatPane,
  ChatParameters,
  ChatRoom,
  CreditsData,
  GatewayHealth,
  Locale,
  HostContextInfo,
  NormalizedModel,
  ProviderEntry,
  RoutingVariant,
  StandaloneConfig,
  ThemeMode,
  ViewId,
} from './types';
import {
  clearStandaloneConfig,
  detectBrowserLocale,
  initializeHostContext,
  isEmbeddedInHost,
  loadStandaloneConfig,
  resolveActiveBaseUrl,
  saveStandaloneConfig,
} from './lib/host';
import {
  canAccessAdmin,
  consumeAuthErrorFromUrl,
  fetchAuthConfig,
  fetchAuthMe,
  logoutOidcSession,
} from './lib/auth';
import { persistTheme, resolveInitialTheme } from './lib/theme';
import { hashOfView, viewFromLocation } from './lib/route';
import {
  type ApiClientContext,
  fetchActivity,
  fetchCredits,
  fetchGatewayHealth,
  fetchModels,
  fetchProviders,
} from './lib/api';
import {
  type ComparePresetKind,
  createSessionId,
  pickComparePresetModels,
  pickDefaultPaneModels,
  replaceNonChatPaneModels,
} from './lib/format';
import { TopNav } from './components/TopNav';
import { OgemMark } from './components/OgemMark';
import { Footer } from './components/Footer';

const LoginGate = lazy(() =>
  import('./components/LoginGate').then((m) => ({ default: m.LoginGate })),
);
const ChatView = lazy(() =>
  import('./views/ChatView').then((m) => ({ default: m.ChatView })),
);
const ModelsView = lazy(() =>
  import('./views/ModelsView').then((m) => ({ default: m.ModelsView })),
);
const ProvidersView = lazy(() =>
  import('./views/ProvidersView').then((m) => ({ default: m.ProvidersView })),
);
const ActivityView = lazy(() =>
  import('./views/ActivityView').then((m) => ({ default: m.ActivityView })),
);
const AdminView = lazy(() =>
  import('./views/AdminView').then((m) => ({ default: m.AdminView })),
);
const DocsView = lazy(() =>
  import('./views/DocsView').then((m) => ({ default: m.DocsView })),
);
const CommandPalette = lazy(() =>
  import('./components/CommandPalette').then((m) => ({ default: m.CommandPalette })),
);
const StandaloneConnectModal = lazy(() =>
  import('./components/StandaloneConnectModal').then((m) => ({
    default: m.StandaloneConnectModal,
  })),
);
const ModelDetailDrawer = lazy(() =>
  import('./components/ModelDetailDrawer').then((m) => ({ default: m.ModelDetailDrawer })),
);

function ViewLoadingFallback({ label }: { label: string }) {
  return (
    <div className="view-container">
      <div className="view-suspense" role="status" aria-live="polite">
        <span className="view-suspense__dot" aria-hidden="true" />
        <span>{label}</span>
      </div>
    </div>
  );
}

const INITIAL_HEALTH: GatewayHealth = {
  status: 'unknown',
  routableEndpoints: null,
  activeProviders: null,
  totalModels: null,
  routingStrategy: null,
  uptimeSeconds: null,
  uptimeText: null,
  version: null,
  providers: [],
  checkedAt: 0,
};

const INITIAL_ACTIVITY: ActivityData = {
  totalRequests: 0,
  totalTokens: 0,
  totalSpendUsd: 0,
  avgLatencyMs: null,
  records: [],
  rankings: [],
  serverSupported: false,
};

const INITIAL_AUTH_CONFIG: AuthConfig = {
  oidcEnabled: false,
  providerName: 'SSO',
  loginUrl: '/auth/login',
  logoutUrl: '/auth/logout',
  apiKeyFallbackEnabled: true,
  samlEnabled: false,
  samlProviderName: 'SAML SSO',
  samlLoginUrl: '/auth/saml/login',
  samlMetadataUrl: '/auth/saml/metadata',
};

function createRoomRecord(
  modelIds: string[] = ['', ''],
  variant: RoutingVariant = '',
  title = '',
): ChatRoom {
  const now = Date.now();
  const ids = modelIds.length > 0 ? modelIds.slice(0, 4) : ['', ''];
  return {
    id: `room_${now.toString(36)}_${Math.random().toString(36).slice(2, 6)}`,
    title,
    createdAt: now,
    updatedAt: now,
    panes: ids.map((modelId, idx) => ({
      id: `pane_${now.toString(36)}_${idx + 1}`,
      modelId,
      variant,
      messages: [],
      isStreaming: false,
    })),
  };
}

function makeInitialParams(): ChatParameters {
  return {
    systemPrompt: '',
    temperature: null,
    topP: null,
    maxTokens: 2048,
    reasoningEffort: 'auto',
    variant: '',
    regionTag: '',
    sessionAffinity: true,
    sessionId: createSessionId(),
  };
}

export function App() {
  const inIframe = isEmbeddedInHost();

  const [hubContext, setHubContext] = useState<HostContextInfo>(() => ({
    mode: inIframe ? 'host' : 'standalone',
    ready: !inIframe,
    projectId: null,
    userId: null,
    projectRoles: [],
    locale: detectBrowserLocale(),
    initError: null,
  }));
  const [initAttempt, setInitAttempt] = useState(0);

  const [locale, setLocale] = useState<Locale>(() => detectBrowserLocale());
  const [t, setT] = useState<TranslationStrings | null>(() => getCachedLocale(locale));
  const [theme, setTheme] = useState<ThemeMode>(() => resolveInitialTheme());
  // The open view lives in the URL hash (#/models), so a link or a reload opens the same view.
  // Not the path: /models, /providers and the like are API routes of the gateway itself.
  const [activeView, setActiveViewState] = useState<ViewId>(() => viewFromLocation(window.location));
  const setActiveView = useCallback((view: ViewId) => {
    setActiveViewState(view);
    const hash = hashOfView(view);
    if (window.location.hash !== hash) {
      window.history.pushState(null, '', hash || window.location.pathname + window.location.search);
    }
  }, []);
  useEffect(() => {
    const follow = () => setActiveViewState(viewFromLocation(window.location));
    window.addEventListener('hashchange', follow);
    window.addEventListener('popstate', follow);
    return () => {
      window.removeEventListener('hashchange', follow);
      window.removeEventListener('popstate', follow);
    };
  }, []);
  const [standaloneConfig, setStandaloneConfig] = useState<StandaloneConfig>(() =>
    loadStandaloneConfig(),
  );

  // Standalone Auth Lifecycle
  const [authStatus, setAuthStatus] = useState<'checking' | 'authenticated' | 'unauthenticated'>(
    () => (inIframe ? 'authenticated' : 'checking'),
  );
  const [standaloneAuthMode, setStandaloneAuthMode] = useState<'oidc' | 'apikey'>('oidc');
  const [authConfig, setAuthConfig] = useState<AuthConfig>(INITIAL_AUTH_CONFIG);
  const [authUser, setAuthUser] = useState<AuthUser | null>(null);
  const [authError, setAuthError] = useState<string | null>(() => consumeAuthErrorFromUrl());

  const [paletteOpen, setPaletteOpen] = useState(false);
  const [connectOpen, setConnectOpen] = useState(false);
  const [inspectedModel, setInspectedModel] = useState<NormalizedModel | null>(null);

  const [models, setModels] = useState<NormalizedModel[]>([]);
  const [modelsLoading, setModelsLoading] = useState(false);
  const [modelsError, setModelsError] = useState<string | null>(null);

  const [providers, setProviders] = useState<ProviderEntry[]>([]);
  const [providersLoading, setProvidersLoading] = useState(false);
  const [providersError, setProvidersError] = useState<string | null>(null);

  const [health, setHealth] = useState<GatewayHealth>(INITIAL_HEALTH);

  const [serverActivity, setServerActivity] = useState<ActivityData>(INITIAL_ACTIVITY);
  const [credits, setCredits] = useState<CreditsData | null>(null);
  const [activityLoading, setActivityLoading] = useState(false);
  const [activityError, setActivityError] = useState<string | null>(null);
  const [sessionRuns, setSessionRuns] = useState<ActivityRequestRecord[]>([]);

  const [rooms, setRooms] = useState<ChatRoom[]>(() => [createRoomRecord()]);
  const [activeRoomId, setActiveRoomId] = useState<string>(() => '');
  const [params, setParams] = useState<ChatParameters>(makeInitialParams);
  const [refreshTick, setRefreshTick] = useState(0);

  const currentActiveRoomId =
    rooms.some((r) => r.id === activeRoomId) ? activeRoomId : (rooms[0]?.id ?? '');

  const effectiveAuthMode: AuthMode = inIframe ? 'host' : standaloneAuthMode;
  const isUnlocked = inIframe ? hubContext.ready : authStatus === 'authenticated';
  const activeBaseUrl = resolveActiveBaseUrl(effectiveAuthMode, standaloneConfig);

  const handleSessionExpired = () => {
    if (inIframe) return;
    setAuthUser(null);
    setAuthStatus('unauthenticated');
    setAuthError(t?.login.sessionExpired ?? '');
    setModels([]);
    setProviders([]);
    setServerActivity(INITIAL_ACTIVITY);
    setSessionRuns([]);
  };

  const apiCtx: ApiClientContext = {
    mode: effectiveAuthMode,
    standaloneConfig,
    onUnauthorized: handleSessionExpired,
  };

  // Sync <html lang> and dynamically load only the active locale chunk
  useEffect(() => {
    document.documentElement.lang = locale;
    const cached = getCachedLocale(locale);
    if (cached) {
      setT(cached);
      return;
    }
    let cancelled = false;
    void loadLocale(locale).then((strings) => {
      if (!cancelled) {
        setT(strings);
      }
    });
    return () => {
      cancelled = true;
    };
  }, [locale]);

  // Sync theme to documentElement + sessionStorage
  const handleToggleTheme = () => {
    setTheme((prev) => {
      const next: ThemeMode = prev === 'dark' ? 'light' : 'dark';
      persistTheme(next);
      return next;
    });
  };

  // Initialize the host console context when embedded (src/integration)
  useEffect(() => {
    if (!inIframe) return;
    let cancelled = false;
    setHubContext((prev) => ({ ...prev, ready: false, initError: null }));

    initializeHostContext().then((ctx) => {
      if (cancelled) return;
      setHubContext(ctx);
      if (ctx.ready) {
        setLocale(ctx.locale);
      }
    });

    return () => {
      cancelled = true;
    };
  }, [inIframe, initAttempt]);

  // Standalone OIDC / API Key boot check
  useEffect(() => {
    if (inIframe) return;
    let cancelled = false;
    setAuthStatus('checking');

    Promise.all([fetchAuthConfig(), fetchAuthMe()]).then(async ([cfg, me]) => {
      if (cancelled) return;
      setAuthConfig(cfg);
      if (me) {
        setAuthUser(me);
        setStandaloneAuthMode('oidc');
        setAuthStatus('authenticated');
        setAuthError(null);
      } else if (standaloneConfig.apiKey.trim()) {
        const keyMe = await fetchAuthMe(standaloneConfig.apiKey, standaloneConfig.baseUrl);
        if (cancelled) return;
        setAuthUser(keyMe);
        setStandaloneAuthMode('apikey');
        setAuthStatus('authenticated');
      } else {
        setAuthUser(null);
        setAuthStatus('unauthenticated');
      }
    });

    return () => {
      cancelled = true;
    };
  }, [inIframe]);

  // Global ⌘K / Ctrl+K shortcut for Command Palette (only when authenticated)
  useEffect(() => {
    if (!isUnlocked) return;
    const handleKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        setPaletteOpen((prev) => !prev);
      }
    };
    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [isUnlocked]);

  // Load live models, gateway health, and credits once unlocked/authenticated.
  // Secondary tab feeds (providers, activity) are deferred until those views are active.
  useEffect(() => {
    if (!isUnlocked) return;

    const ctx: ApiClientContext = {
      mode: effectiveAuthMode,
      standaloneConfig,
      onUnauthorized: handleSessionExpired,
    };
    let cancelled = false;

    setModelsLoading(true);
    setModelsError(null);
    fetchModels(ctx)
      .then((list) => {
        if (cancelled) return;
        setModels(list);
        setModelsLoading(false);
        setRooms((prevRooms) =>
          prevRooms.map((room, rIdx) => {
            const allEmpty = room.panes.every((p) => !p.modelId);
            if (!allEmpty || rIdx !== 0 || list.length === 0) return replaceNonChatPaneModels(room, list);
            const defaults = pickDefaultPaneModels(list);
            if (defaults.length === 0) return room;
            return {
              ...room,
              panes: defaults.map((modelId, idx) => ({
                id: `pane-init-${idx + 1}`,
                modelId,
                variant: '',
                messages: [],
                isStreaming: false,
              })),
            };
          }),
        );
      })
      .catch((err) => {
        if (cancelled) return;
        setModels([]);
        setModelsError(err instanceof Error ? err.message : 'Failed to load models');
        setModelsLoading(false);
      });

    Promise.allSettled([fetchGatewayHealth(ctx), fetchCredits(ctx)]).then(
      ([healthRes, credRes]) => {
        if (cancelled) return;
        if (healthRes.status === 'fulfilled') {
          setHealth(healthRes.value);
        } else {
          setHealth({ ...INITIAL_HEALTH, status: 'offline', checkedAt: Date.now() });
        }
        if (credRes.status === 'fulfilled') {
          setCredits(credRes.value);
        } else {
          setCredits(null);
        }
      },
    );

    return () => {
      cancelled = true;
    };
  }, [
    isUnlocked,
    effectiveAuthMode,
    standaloneConfig.baseUrl,
    standaloneConfig.apiKey,
    refreshTick,
  ]);

  // Deferred providers fetch: only runs when visiting the Providers view or refreshing it
  const isProvidersView = activeView === 'providers';
  useEffect(() => {
    if (!isUnlocked || !isProvidersView) return;

    const ctx: ApiClientContext = {
      mode: effectiveAuthMode,
      standaloneConfig,
      onUnauthorized: handleSessionExpired,
    };
    let cancelled = false;

    setProvidersLoading(true);
    setProvidersError(null);
    fetchProviders(ctx)
      .then((list) => {
        if (cancelled) return;
        setProviders(list);
        setProvidersLoading(false);
      })
      .catch((err) => {
        if (cancelled) return;
        setProviders([]);
        setProvidersError(err instanceof Error ? err.message : 'Failed to load providers');
        setProvidersLoading(false);
      });

    return () => {
      cancelled = true;
    };
  }, [
    isUnlocked,
    isProvidersView,
    effectiveAuthMode,
    standaloneConfig.baseUrl,
    standaloneConfig.apiKey,
    refreshTick,
  ]);

  // Deferred activity fetch: only runs when visiting the Activity view or refreshing it
  const isActivityView = activeView === 'activity';
  useEffect(() => {
    if (!isUnlocked || !isActivityView) return;

    const ctx: ApiClientContext = {
      mode: effectiveAuthMode,
      standaloneConfig,
      onUnauthorized: handleSessionExpired,
    };
    let cancelled = false;

    setActivityLoading(true);
    setActivityError(null);
    fetchActivity(ctx, { limit: 100 })
      .then((data) => {
        if (cancelled) return;
        setServerActivity(data);
        if (data.serverSupported && data.records.length > 0) {
          setSessionRuns([]);
        }
        setActivityLoading(false);
      })
      .catch((err) => {
        if (cancelled) return;
        setServerActivity(INITIAL_ACTIVITY);
        setActivityError(err instanceof Error ? err.message : 'Failed to load activity');
        setActivityLoading(false);
      });

    return () => {
      cancelled = true;
    };
  }, [
    isUnlocked,
    isActivityView,
    effectiveAuthMode,
    standaloneConfig.baseUrl,
    standaloneConfig.apiKey,
    refreshTick,
  ]);

  const handleConnectApiKey = (next: StandaloneConfig) => {
    saveStandaloneConfig(next);
    setStandaloneConfig(next);
    setAuthUser(null);
    setStandaloneAuthMode('apikey');
    setAuthError(null);
    setAuthStatus('authenticated');
    if (next.apiKey.trim()) {
      void fetchAuthMe(next.apiKey, next.baseUrl).then((me) => {
        setAuthUser(me);
      });
    }
  };

  const handleSaveStandalone = (next: StandaloneConfig) => {
    saveStandaloneConfig(next);
    setStandaloneConfig(next);
    if (!next.apiKey.trim()) {
      void handleSignOut();
      return;
    }
    void fetchAuthMe(next.apiKey, next.baseUrl).then((me) => {
      setAuthUser(me);
    });
  };

  const handleSignOut = async () => {
    if (effectiveAuthMode === 'oidc') {
      await logoutOidcSession(authConfig.logoutUrl);
    }
    clearStandaloneConfig();
    setStandaloneConfig({ baseUrl: standaloneConfig.baseUrl, apiKey: '' });
    setAuthUser(null);
    setAuthError(null);
    setModels([]);
    setProviders([]);
    setHealth(INITIAL_HEALTH);
    setServerActivity(INITIAL_ACTIVITY);
    setCredits(null);
    setSessionRuns([]);
    const freshRoom = createRoomRecord();
    setRooms([freshRoom]);
    setActiveRoomId(freshRoom.id);
    setAuthStatus('unauthenticated');
  };

  const handleCreateRoom = (modelIds?: string[], variant: RoutingVariant = '') => {
    const resolvedIds =
      modelIds && modelIds.length > 0
        ? modelIds
        : pickDefaultPaneModels(models);
    const room = createRoomRecord(
      resolvedIds.length > 0 ? resolvedIds : ['', ''],
      variant,
    );
    setRooms((prev) => [room, ...prev]);
    setActiveRoomId(room.id);
  };

  const handleDeleteRoom = (roomId: string) => {
    setRooms((prev) => {
      const next = prev.filter((r) => r.id !== roomId);
      if (next.length === 0) {
        const fresh = createRoomRecord(pickDefaultPaneModels(models));
        setActiveRoomId(fresh.id);
        return [fresh];
      }
      if (roomId === currentActiveRoomId) {
        setActiveRoomId(next[0].id);
      }
      return next;
    });
  };

  const handleUpdateRoomPanes = (
    roomId: string,
    updater: (prev: ChatPane[]) => ChatPane[],
    autoTitle?: string,
  ) => {
    setRooms((prev) =>
      prev.map((room) => {
        if (room.id !== roomId) return room;
        return {
          ...room,
          title: autoTitle && !room.title ? autoTitle : room.title,
          updatedAt: Date.now(),
          panes: updater(room.panes),
        };
      }),
    );
  };

  const handleOpenModelInChat = (modelId: string) => {
    setRooms((prev) =>
      prev.map((room) => {
        if (room.id !== currentActiveRoomId) return room;
        if (room.panes.length === 0) {
          return {
            ...room,
            panes: [{ id: 'pane-1', modelId, variant: '', messages: [], isStreaming: false }],
          };
        }
        if (room.panes.some((p) => p.modelId === modelId)) return room;
        return {
          ...room,
          panes: room.panes.map((pane, idx) => (idx === 0 ? { ...pane, modelId } : pane)),
        };
      }),
    );
    setActiveView('chat');
  };

  const handleAddModelToCompare = (modelId: string) => {
    setRooms((prev) =>
      prev.map((room) => {
        if (room.id !== currentActiveRoomId) return room;
        if (room.panes.some((p) => p.modelId === modelId)) return room;
        const emptyIdx = room.panes.findIndex((p) => !p.modelId);
        if (emptyIdx >= 0) {
          return {
            ...room,
            panes: room.panes.map((p, idx) => (idx === emptyIdx ? { ...p, modelId } : p)),
          };
        }
        if (room.panes.length >= 4) {
          return {
            ...room,
            panes: room.panes.map((p, idx) =>
              idx === room.panes.length - 1 ? { ...p, modelId } : p,
            ),
          };
        }
        return {
          ...room,
          panes: [
            ...room.panes,
            {
              id: `pane-${Date.now().toString(36)}`,
              modelId,
              variant: '',
              messages: [],
              isStreaming: false,
            },
          ],
        };
      }),
    );
    setActiveView('chat');
  };

  const handleOpenCompareBatch = (modelIds: string[]) => {
    if (modelIds.length === 0) return;
    const active = rooms.find((r) => r.id === currentActiveRoomId);
    const activeHasMessages = active?.panes.some((p) => p.messages.length > 0);
    if (active && !activeHasMessages) {
      handleUpdateRoomPanes(active.id, () =>
        modelIds.slice(0, 4).map((modelId, idx) => ({
          id: `cmp-${Date.now().toString(36)}-${idx + 1}`,
          modelId,
          variant: '',
          messages: [],
          isStreaming: false,
        })),
      );
    } else {
      handleCreateRoom(modelIds.slice(0, 4));
    }
    setActiveView('chat');
  };

  const handleRunComparePreset = (preset: ComparePresetKind) => {
    const picked = pickComparePresetModels(models, preset);
    const variant: RoutingVariant =
      preset === 'fast'
        ? ':fast'
        : preset === 'cost'
          ? ':floor'
          : preset === 'reasoning'
            ? ':thinking'
            : '';

    const active = rooms.find((r) => r.id === currentActiveRoomId);
    const activeHasMessages = active?.panes.some((p) => p.messages.length > 0);
    if (active && !activeHasMessages && picked.length > 0) {
      handleUpdateRoomPanes(active.id, () =>
        picked.map((modelId, idx) => ({
          id: `preset-${preset}-${idx + 1}`,
          modelId,
          variant,
          messages: [],
          isStreaming: false,
        })),
      );
    } else if (picked.length > 0) {
      handleCreateRoom(picked, variant);
    }
    setActiveView('chat');
  };

  const handleRecordSessionRun = (record: ActivityRequestRecord) => {
    setSessionRuns((prev) => [record, ...prev].slice(0, 200));
  };

  const handleRefreshAll = () => {
    setRefreshTick((n) => n + 1);
  };

  // 0. Wait for the active locale chunk so zero untranslated keys flash on first paint
  if (!t) {
    return (
      <div className="app-shell">
        <div className="init-screen">
          <div className="init-card init-card--centered">
            <OgemMark size={24} className="topnav__mark" />
          </div>
        </div>
      </div>
    );
  }

  // 1. Iframe handshake pending or failed screen
  if (inIframe && !hubContext.ready) {
    return (
      <div className="app-shell">
        <div className="init-screen">
          <div className="init-card">
            <div className="inline-icon-label">
              <OgemMark size={20} className="topnav__mark" />
              <h1 className="modal-dialog__title">ogem</h1>
            </div>
            {hubContext.initError ? (
              <>
                <div className="connect-strip__msg">
                  <AlertCircle size={16} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.connect.iframeErrorTitle}</span>
                </div>
                <div className="msg-error">{hubContext.initError}</div>
                <div>
                  <button
                    type="button"
                    className="btn btn--primary"
                    onClick={() => setInitAttempt((n) => n + 1)}
                  >
                    <RefreshCw size={14} strokeWidth={1.75} aria-hidden="true" />
                    <span>{t.connect.retry}</span>
                  </button>
                </div>
              </>
            ) : (
              <p className="params-hint">{t.connect.iframeConnecting}</p>
            )}
          </div>
        </div>
      </div>
    );
  }

  // 2. Standalone session boot check
  if (!inIframe && authStatus === 'checking') {
    return (
      <div className="app-shell">
        <div className="init-screen">
          <div className="init-card init-card--centered">
            <OgemMark size={24} className="topnav__mark" />
            <p className="params-hint mono">{t.login.checkingSession}</p>
          </div>
        </div>
      </div>
    );
  }

  // 3. Standalone unauthenticated Enterprise SSO Gate (ZERO workbench leaked!)
  if (!inIframe && authStatus === 'unauthenticated') {
    return (
      <Suspense
        fallback={
          <div className="app-shell">
            <div className="init-screen">
              <div className="init-card init-card--centered">
                <OgemMark size={24} className="topnav__mark" />
              </div>
            </div>
          </div>
        }
      >
        <LoginGate
          authConfig={authConfig}
          authError={authError}
          standaloneConfig={standaloneConfig}
          locale={locale}
          onChangeLocale={setLocale}
          theme={theme}
          onToggleTheme={handleToggleTheme}
          t={t}
          onConnectApiKey={handleConnectApiKey}
        />
      </Suspense>
    );
  }

  // 4. Authenticated Production Workbench
  return (
    <div className="app-shell">
      <TopNav
        activeView={activeView}
        onSelectView={setActiveView}
        locale={locale}
        onChangeLocale={setLocale}
        theme={theme}
        onToggleTheme={handleToggleTheme}
        t={t}
        healthStatus={health.status}
        authMode={effectiveAuthMode}
        authUser={authUser}
        projectId={hubContext.projectId}
        onOpenPalette={() => setPaletteOpen(true)}
        onOpenConnect={() => setConnectOpen(true)}
        onSignOut={() => void handleSignOut()}
      />

      <main className="app-main">
        <Suspense fallback={<ViewLoadingFallback label={t.admin.loading} />}>
          {activeView === 'chat' && (
            <ChatView
              models={models}
              rooms={rooms}
              activeRoomId={currentActiveRoomId}
              onSelectRoom={setActiveRoomId}
              onCreateRoom={handleCreateRoom}
              onDeleteRoom={handleDeleteRoom}
              onUpdateRoomPanes={handleUpdateRoomPanes}
              onRunMatchup={handleRunComparePreset}
              params={params}
              setParams={setParams}
              apiCtx={apiCtx}
              baseUrl={activeBaseUrl}
              t={t}
              onRecordSessionRun={handleRecordSessionRun}
            />
          )}

          {activeView === 'models' && (
            <ModelsView
              models={models}
              loading={modelsLoading}
              error={modelsError}
              t={t}
              onInspectModel={(model) => setInspectedModel(model)}
              onOpenInChat={handleOpenModelInChat}
              onOpenCompareBatch={handleOpenCompareBatch}
            />
          )}

          {activeView === 'providers' && (
            <ProvidersView
              providers={providers}
              models={models}
              health={health}
              loading={providersLoading}
              error={providersError}
              t={t}
              onRefresh={handleRefreshAll}
            />
          )}

          {activeView === 'activity' && (
            <ActivityView
              serverActivity={serverActivity}
              sessionRuns={sessionRuns}
              credits={credits}
              loading={activityLoading}
              error={activityError}
              t={t}
              onRefresh={handleRefreshAll}
              onGoToPlayground={() => setActiveView('chat')}
            />
          )}

          {activeView === 'admin' && (
            <AdminView
              apiCtx={apiCtx}
              authUser={authUser}
              t={t}
              onGoToChat={() => setActiveView('chat')}
            />
          )}

          {activeView === 'docs' && (
            <DocsView
              activeBaseUrl={activeBaseUrl}
              models={models}
              params={params}
              locale={locale}
              t={t}
            />
          )}
        </Suspense>
      </main>

      <Footer
        baseUrl={activeBaseUrl}
        endpointCount={health.routableEndpoints}
        locale={locale}
        onChangeLocale={setLocale}
        t={t}
      />

      {paletteOpen && (
        <Suspense fallback={null}>
          <CommandPalette
            open={paletteOpen}
            onClose={() => setPaletteOpen(false)}
            models={models}
            showAdmin={canAccessAdmin(authUser)}
            t={t}
            onSelectView={setActiveView}
            onInspectModel={(model) => {
              setActiveView('models');
              setInspectedModel(model);
            }}
            onOpenModelInChat={handleOpenModelInChat}
            onRunComparePreset={handleRunComparePreset}
          />
        </Suspense>
      )}

      {effectiveAuthMode === 'apikey' && connectOpen && (
        <Suspense fallback={null}>
          <StandaloneConnectModal
            open={connectOpen}
            config={standaloneConfig}
            t={t}
            onSave={handleSaveStandalone}
            onDisconnect={() => void handleSignOut()}
            onClose={() => setConnectOpen(false)}
          />
        </Suspense>
      )}

      {inspectedModel && (
        <Suspense fallback={null}>
          <ModelDetailDrawer
            model={inspectedModel}
            onClose={() => setInspectedModel(null)}
            apiCtx={apiCtx}
            baseUrl={activeBaseUrl}
            defaultParams={params}
            t={t}
            onOpenInChat={handleOpenModelInChat}
            onAddToCompare={handleAddModelToCompare}
          />
        </Suspense>
      )}
    </div>
  );
}
export default App;
