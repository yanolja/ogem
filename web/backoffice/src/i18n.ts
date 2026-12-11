import type { Locale } from './types';

export interface TranslationStrings {
  nav: {
    chat: string;
    models: string;
    providers: string;
    activity: string;
    admin: string;
    docs: string;
    searchPlaceholder: string;
    searchShort: string;
    standaloneConnect: string;
    connected: string;
    disconnected: string;
    projectPrefix: string;
    themeToDark: string;
    themeToLight: string;
    signOut: string;
    connectionSettings: string;
    signedInViaOidc: string;
    signedInViaKey: string;
    orgPrefix: string;
    rolePrefix: string;
    roles: {
      platform_admin: string;
      org_admin: string;
      team_admin: string;
      auditor: string;
      member: string;
      viewer: string;
      service_account: string;
    };
  };
  login: {
    title: string;
    subtitle: string;
    checkingSession: string;
    ssoButtonPrefix: string;
    ssoButtonSuffix: string;
    ssoHint: string;
    orDivider: string;
    apiKeyToggle: string;
    apiKeySubmit: string;
    apiKeyVerifying: string;
    apiKeyBadge: string;
    sessionExpired: string;
    footnote: string;
    showKey: string;
    hideKey: string;
  };
  palette: {
    placeholder: string;
    empty: string;
    groupModels: string;
    groupCompare: string;
    groupNav: string;
    openInChat: string;
    inspectModel: string;
    compareFrontierTitle: string;
    compareFrontierDesc: string;
    compareFastTitle: string;
    compareFastDesc: string;
    compareCostTitle: string;
    compareCostDesc: string;
    compareReasoningTitle: string;
    compareReasoningDesc: string;
    hintNavigate: string;
    hintSelect: string;
    hintClose: string;
  };
  connect: {
    title: string;
    subtitle: string;
    baseUrlLabel: string;
    baseUrlPlaceholder: string;
    apiKeyLabel: string;
    apiKeyPlaceholder: string;
    sessionNotice: string;
    save: string;
    disconnect: string;
    cancel: string;
    bannerText: string;
    bannerAction: string;
    iframeConnecting: string;
    iframeErrorTitle: string;
    retry: string;
    openInConsole: string;
    openInConsoleHint: string;
  };
  chat: {
    title: string;
    newRoom: string;
    untitledRoom: string;
    roomsSection: string;
    matchupsSection: string;
    toggleSidebar: string;
    exportMarkdown: string;
    exported: string;
    addModel: string;
    syncPrompts: string;
    clearAll: string;
    settings: string;
    viewCode: string;
    selectModel: string;
    searchModels: string;
    noModelsLoaded: string;
    emptyPaneTitle: string;
    emptyPaneHint: string;
    launchpadTitle: string;
    launchpadSubtitle: string;
    composerPlaceholder: string;
    send: string;
    stop: string;
    retry: string;
    regenerate: string;
    copy: string;
    copied: string;
    attachImage: string;
    removeImage: string;
    removePane: string;
    deleteRoom: string;
    turnsUnit: string;
    thinkingLabel: string;
    thinkingStreaming: string;
    variantDefault: string;
    paneCountLimit: string;
    paramsTitle: string;
    systemPrompt: string;
    systemPromptPlaceholder: string;
    temperature: string;
    topP: string;
    modelDefault: string;
    maxTokens: string;
    reasoningEffort: string;
    routingSection: string;
    routingVariant: string;
    regionTag: string;
    regionNone: string;
    sessionAffinity: string;
    sessionAffinityHint: string;
    newSession: string;
    sendSingleHint: string;
    budgetExceeded: string;
    matchupFrontier: string;
    matchupFast: string;
    matchupCost: string;
    matchupReasoning: string;
    starterPrompts: Array<{ category: string; label: string; preview: string; prompt: string }>;
  };
  models: {
    title: string;
    subtitle: string;
    searchPlaceholder: string;
    filtersButton: string;
    resetFilters: string;
    sidebarModalities: string;
    sidebarContext: string;
    sidebarPricing: string;
    sidebarCapabilities: string;
    sidebarProviders: string;
    modText: string;
    modImage: string;
    modAudio: string;
    ctxAny: string;
    priceAny: string;
    priceFree: string;
    priceUnder05: string;
    priceUnder2: string;
    priceUnder5: string;
    allProviders: string;
    filterVision: string;
    filterTools: string;
    filterReasoning: string;
    filterFree: string;
    sortLabel: string;
    sortPriceAsc: string;
    sortPriceDesc: string;
    sortContextDesc: string;
    sortNameAsc: string;
    viewList: string;
    viewGrid: string;
    colModel: string;
    colProvider: string;
    colContext: string;
    colInputPrice: string;
    colOutputPrice: string;
    colCapabilities: string;
    colActions: string;
    actionChat: string;
    notChatModel: string;
    actionCompare: string;
    actionComparing: string;
    compareBarSelected: string;
    compareBarClear: string;
    compareBarOpen: string;
    compareBarMaxHint: string;
    emptyTitle: string;
    emptyHint: string;
    clearFilters: string;
    countSuffix: string;
    freeLabel: string;
    inLabel: string;
    outLabel: string;
    ctxLabel: string;
    drawerSpecs: string;
    drawerContext: string;
    drawerMaxOutput: string;
    drawerModality: string;
    drawerInputPrice: string;
    drawerOutputPrice: string;
    drawerCachePrice: string;
    drawerLiveEndpoints: string;
    drawerParams: string;
    drawerEstimator: string;
    drawerEstimatorUnavailable: string;
    estimatorDailyReqs: string;
    estimatorAvgInput: string;
    estimatorAvgOutput: string;
    estimatorDailySpend: string;
    estimatorMonthlySpend: string;
    estimatorMonthlyTokens: string;
    estimatorCacheNote: string;
    drawerEndpoints: string;
    drawerEndpointsLoading: string;
    drawerEndpointsEmpty: string;
    drawerEndpointsError: string;
    drawerOpenChat: string;
    drawerAddCompare: string;
    drawerSnippets: string;
    epProvider: string;
    epRegion: string;
    epStatus: string;
    epContext: string;
    epPricing: string;
    epLimits: string;
    epZdr: string;
  };
  providers: {
    title: string;
    subtitle: string;
    activeSectionTitle: string;
    activeSectionDesc: string;
    catalogSectionTitle: string;
    catalogSectionDesc: string;
    statEndpoints: string;
    statActiveProviders: string;
    statStrategy: string;
    statUptime: string;
    filterActive: string;
    filterAll: string;
    allCategories: string;
    searchPlaceholder: string;
    colProvider: string;
    colCategory: string;
    colStatus: string;
    colRegions: string;
    colCircuit: string;
    colModels: string;
    colCapabilities: string;
    statusLive: string;
    statusAvailable: string;
    circuitClosed: string;
    emptyTitle: string;
    emptyHint: string;
    refresh: string;
    catEnterprise: string;
    catInference: string;
    catAggregator: string;
    catRegional: string;
    catLocal: string;
  };
  activity: {
    title: string;
    subtitle: string;
    refresh: string;
    statRequests: string;
    statTokens: string;
    statSpend: string;
    statAvgLatency: string;
    creditsLabel: string;
    unlimited: string;
    chartVolumeTitle: string;
    chartShareTitle: string;
    chartProvidersTitle: string;
    metricRequests: string;
    metricTokens: string;
    metricSpend: string;
    otherModels: string;
    rankingsTitle: string;
    rankingsEmpty: string;
    colRank: string;
    colRankModel: string;
    colRankShare: string;
    colRankRequests: string;
    colRankTokens: string;
    colRankCost: string;
    colRankLatency: string;
    logsTitle: string;
    searchLogsPlaceholder: string;
    filterModel: string;
    filterProvider: string;
    filterStatus: string;
    statusAll: string;
    statusOk: string;
    statusErr: string;
    allModels: string;
    allProviders: string;
    colTime: string;
    colModel: string;
    colProviderRegion: string;
    colTokens: string;
    colCost: string;
    colLatency: string;
    colStatus: string;
    traceId: string;
    traceTimestamp: string;
    tracePromptTokens: string;
    traceCompletionTokens: string;
    traceGatewayOverhead: string;
    traceCache: string;
    emptyTitle: string;
    emptyHint: string;
    emptyCta: string;
    sessionBadge: string;
  };
  docs: {
    title: string;
    subtitle: string;
    bandEyebrow: string;
    bandTitle: string;
    bandDesc: string;
    endpointModeGateway: string;
    endpointModeDirect: string;
    endpointLabel: string;
    copyCode: string;
    copied: string;
    variantsTitle: string;
    variantsDesc: string;
    colVariant: string;
    colBehavior: string;
    colExample: string;
    headersTitle: string;
    headersDesc: string;
    colHeader: string;
    colPurpose: string;
    colValue: string;
    endpointsTitle: string;
    endpointsDesc: string;
    endpointsDescGateway: string;
    colMethod: string;
    colPath: string;
    colSummary: string;
  };
  viewCode: {
    title: string;
    subtitle: string;
    close: string;
    copy: string;
    copied: string;
  };
  admin: {
    title: string;
    subtitle: string;
    accessDeniedTitle: string;
    accessDeniedHint: string;
    backToChat: string;
    readOnlyBadge: string;
    refresh: string;
    cancel: string;
    save: string;
    create: string;
    edit: string;
    delete: string;
    confirmDelete: string;
    close: string;
    copy: string;
    copied: string;
    loading: string;
    all: string;
    none: string;
    unlimited: string;
    active: string;
    inactive: string;
    blocked: string;
    enabled: string;
    disabled: string;
    durableNoticeTitle: string;
    durableNoticeBody: string;
    tabs: {
      keys: string;
      orgs: string;
      governance: string;
      operations: string;
    };
    keys: {
      title: string;
      subtitle: string;
      createButton: string;
      searchPlaceholder: string;
      filterOrg: string;
      filterTeam: string;
      filterStatus: string;
      statTotal: string;
      statActive: string;
      statBlocked: string;
      statSpend: string;
      colName: string;
      colKey: string;
      colScope: string;
      colModels: string;
      colBudget: string;
      colStatus: string;
      colRequests: string;
      colLastUsed: string;
      colActions: string;
      allModels: string;
      neverUsed: string;
      emptyTitle: string;
      emptyHint: string;
      secretBannerTitle: string;
      secretBannerRotatedTitle: string;
      secretBannerWarn: string;
      dismissBanner: string;
      createModalTitle: string;
      editModalTitle: string;
      fieldName: string;
      fieldNamePlaceholder: string;
      fieldDescription: string;
      fieldDescriptionPlaceholder: string;
      fieldOrg: string;
      fieldTeam: string;
      fieldModels: string;
      fieldModelsPlaceholder: string;
      fieldBudget: string;
      fieldBudgetDuration: string;
      fieldMaxRpm: string;
      fieldMaxTpm: string;
      fieldExpiresAt: string;
      fieldActive: string;
      durationNone: string;
      durationDaily: string;
      durationWeekly: string;
      durationMonthly: string;
      duration24h: string;
      actionEdit: string;
      actionRotate: string;
      actionBlock: string;
      actionUnblock: string;
      actionResetBudget: string;
      actionDelete: string;
      rotateModalTitle: string;
      rotateModalHint: string;
      gracePeriodLabel: string;
      graceNone: string;
      grace1h: string;
      grace24h: string;
      grace7d: string;
      blockModalTitle: string;
      blockReasonLabel: string;
      blockReasonPlaceholder: string;
      resetBudgetConfirm: string;
      deleteConfirm: string;
    };
    orgTeam: {
      orgsTab: string;
      teamsTab: string;
      usersTab: string;
      searchPlaceholder: string;
      newOrg: string;
      newTeam: string;
      newUser: string;
      editOrg: string;
      editTeam: string;
      editUser: string;
      colName: string;
      colSlug: string;
      colOrg: string;
      colTeam: string;
      colEmail: string;
      colRole: string;
      colBudget: string;
      colLimits: string;
      colModels: string;
      colStatus: string;
      colActions: string;
      fieldName: string;
      fieldSlug: string;
      fieldDescription: string;
      fieldOrg: string;
      fieldTeam: string;
      fieldEmail: string;
      fieldRole: string;
      fieldSsoSub: string;
      fieldBudgetUsd: string;
      fieldBudgetDuration: string;
      fieldMaxRpm: string;
      fieldMaxTpm: string;
      fieldAllowedModels: string;
      fieldStatus: string;
      statusActive: string;
      statusSuspended: string;
      emptyOrgs: string;
      emptyTeams: string;
      emptyUsers: string;
      deleteOrgConfirm: string;
      deleteTeamConfirm: string;
      deleteUserConfirm: string;
    };
    governance: {
      spendTitle: string;
      spendSubtitle: string;
      inMemoryFallback: string;
      groupByLabel: string;
      groupDay: string;
      groupModel: string;
      groupProvider: string;
      groupTeam: string;
      groupOrg: string;
      groupKey: string;
      filterProviderPlaceholder: string;
      filterModelPlaceholder: string;
      statRequests: string;
      statSpend: string;
      statTokens: string;
      statCacheHit: string;
      statAvgLatency: string;
      breakdownTitle: string;
      logsTitle: string;
      colTime: string;
      colModel: string;
      colProvider: string;
      colScope: string;
      colTokens: string;
      colCost: string;
      colLatency: string;
      colStatus: string;
      emptySpend: string;
      auditTitle: string;
      auditSubtitle: string;
      verifyChainButton: string;
      verifyingChain: string;
      chainVerified: string;
      chainBroken: string;
      chainNotDurable: string;
      entriesChecked: string;
      lastHash: string;
      brokenAt: string;
      filterCategory: string;
      filterAction: string;
      filterResult: string;
      colSeq: string;
      colEvent: string;
      colActor: string;
      colResource: string;
      colResult: string;
      colHash: string;
      diffBefore: string;
      diffAfter: string;
      diffDetails: string;
      prevHash: string;
      entryHash: string;
      emptyAudit: string;
    };
    ops: {
      pricingTitle: string;
      pricingSubtitle: string;
      syncNow: string;
      syncing: string;
      pricingModels: string;
      pricingCatalogModels: string;
      pricingEtag: string;
      pricingLastSync: string;
      pricingSyncCount: string;
      pricingDisabled: string;
      cooldownsTitle: string;
      cooldownsSubtitle: string;
      clearAllCooldowns: string;
      clearCooldown: string;
      colScope: string;
      colProvider: string;
      colTarget: string;
      colRemaining: string;
      colFailures: string;
      colReason: string;
      emptyCooldowns: string;
      payloadTitle: string;
      payloadSubtitle: string;
      payloadRuleCount: string;
      phaseDefault: string;
      phaseOverride: string;
      phaseReplace: string;
      phaseFilter: string;
      colRuleName: string;
      colRulePhase: string;
      colRuleDirection: string;
      colRuleMatchers: string;
      colRuleTargets: string;
      emptyPayloadRules: string;
      spoolTitle: string;
      spoolSubtitle: string;
      spoolDisabled: string;
      spoolEntries: string;
      spoolDiskUsage: string;
      spoolMode: string;
      spoolModeAll: string;
      spoolModeErrors: string;
      spoolClearAll: string;
      spoolClearConfirm: string;
      spoolFilterStatus: string;
      spoolStatusAll: string;
      spoolInspect: string;
      spoolDrawerTitle: string;
      spoolRequestHeaders: string;
      spoolRequestBody: string;
      spoolResponseHeaders: string;
      spoolResponseBody: string;
      spoolTruncated: string;
      emptySpool: string;
      oauthTitle: string;
      oauthSubtitle: string;
      oauthDisabledBadge: string;
      oauthDisabledHint: string;
      oauthAddAccount: string;
      oauthStrategy: string;
      oauthActiveAccounts: string;
      oauthProviderHealth: string;
      colAccount: string;
      colProviderCol: string;
      colOauthStatus: string;
      colPriority: string;
      colExpires: string;
      colRefreshed: string;
      colOauthActions: string;
      actionRefreshToken: string;
      actionEnable: string;
      actionDisable: string;
      actionRemove: string;
      removeAccountConfirm: string;
      emptyOauthAccounts: string;
      oauthModalTitle: string;
      oauthFlowPkce: string;
      oauthFlowDevice: string;
      oauthProviderLabel: string;
      oauthAccountLabel: string;
      oauthAccountLabelPlaceholder: string;
      oauthProxyUrl: string;
      oauthStartPkce: string;
      oauthAuthorizeStep: string;
      oauthOpenAuthorizeUrl: string;
      oauthCallbackLabel: string;
      oauthCallbackPlaceholder: string;
      oauthCompletePkce: string;
      oauthStartDevice: string;
      oauthDeviceCodeLabel: string;
      oauthOpenVerifyUrl: string;
      oauthPollDevice: string;
      oauthPolling: string;
      oauthPendingMsg: string;
      oauthCompletedMsg: string;
    };
  };
  footer: {
    endpointsUnit: string;
    offline: string;
  };
}

const ko: TranslationStrings = {
  nav: {
    chat: '채팅',
    models: '모델',
    providers: '프로바이더',
    activity: '사용량',
    admin: '관리자',
    docs: '가이드',
    searchPlaceholder: '모델, 프로바이더, 작업 검색…',
    searchShort: '검색',
    standaloneConnect: '연결 설정',
    connected: '연결됨',
    disconnected: '미연결',
    projectPrefix: '프로젝트',
    themeToDark: '다크 모드로 전환',
    themeToLight: '라이트 모드로 전환',
    signOut: '로그아웃',
    connectionSettings: '연결 설정',
    signedInViaOidc: 'SSO 세션',
    signedInViaKey: 'API Key 연결',
    orgPrefix: '조직',
    rolePrefix: '권한',
    roles: {
      platform_admin: '플랫폼 관리자',
      org_admin: '조직 관리자',
      team_admin: '팀 관리자',
      auditor: '감사자',
      member: '멤버',
      viewer: '뷰어',
      service_account: '서비스 계정',
    },
  },
  login: {
    title: 'ogem 워크벤치 로그인',
    subtitle: '통합 멀티 프로바이더 AI 게이트웨이의 모델 탐색, 비교, 실시간 관측에 접근하세요.',
    checkingSession: '인증 세션 확인 중…',
    ssoButtonPrefix: '',
    ssoButtonSuffix: '로 계속하기',
    ssoHint: '사내 SSO 계정을 통해 API 키 입력 없이 안전하게 워크벤치를 이용할 수 있습니다.',
    orDivider: '또는',
    apiKeyToggle: 'API Key로 직접 연결',
    apiKeySubmit: '게이트웨이 연결',
    apiKeyVerifying: '키 검증 중…',
    apiKeyBadge: '셀프호스트 · 로컬 개발용',
    sessionExpired: '인증 세션이 만료되었습니다. 다시 로그인해 주세요.',
    footnote: '브라우저 탭 세션 범위로만 인증이 유지되며 탭을 닫으면 초기화됩니다.',
    showKey: '키 표시',
    hideKey: '키 숨기기',
  },
  palette: {
    placeholder: '모델 이름, 비교 프리셋, 화면 이동을 입력하세요…',
    empty: '일치하는 항목이 없습니다.',
    groupModels: '모델',
    groupCompare: '빠른 비교 프리셋',
    groupNav: '화면 이동',
    openInChat: '채팅에서 열기',
    inspectModel: '상세 보기',
    compareFrontierTitle: '프론티어 쇼다운',
    compareFrontierDesc: '상위 제공사 주력 모델 3개를 나란히 비교',
    compareFastTitle: '초저지연 (:fast)',
    compareFastDesc: 'TTFT 우선 라우팅으로 응답 속도 비교',
    compareCostTitle: '가성비 최적 (:floor)',
    compareCostDesc: '최저가 엔드포인트 기준으로 품질과 비용 비교',
    compareReasoningTitle: '추론 모델 비교',
    compareReasoningDesc: '확장 추론 지원 모델들의 사고 과정과 답안 비교',
    hintNavigate: '이동',
    hintSelect: '선택',
    hintClose: '닫기',
  },
  connect: {
    title: 'Ogem 게이트웨이 연결',
    subtitle: '독립 실행 모드에서 사용할 엔드포인트와 API 키를 관리합니다.',
    baseUrlLabel: 'Ogem Base URL',
    baseUrlPlaceholder: 'https://ogem.example.com 또는 http://localhost:8080',
    apiKeyLabel: 'API Key (Bearer 토큰)',
    apiKeyPlaceholder: 'ogem-sk-… 또는 Virtual Key',
    sessionNotice: '키는 현재 브라우저 탭의 sessionStorage에만 임시 보관되며 호스트 콘솔 안에서는 쓰지 않습니다.',
    save: '연결 적용',
    disconnect: '연결 해제',
    cancel: '취소',
    bannerText: '독립 실행 모드입니다. 게이트웨이 주소와 API 키를 연결하세요.',
    bannerAction: '게이트웨이 연결',
    iframeConnecting: '콘솔 컨텍스트를 불러오는 중…',
    iframeErrorTitle: '콘솔 인증 컨텍스트 초기화에 실패했습니다',
    retry: '다시 시도',
    openInConsole: '콘솔에서 열기 (SSO)',
    openInConsoleHint: 'API 키 없이 사내 SSO로 바로 채팅·사용량을 사용할 수 있습니다.',
  },
  chat: {
    title: '멀티 모델 룸',
    newRoom: '새 룸 만들기',
    untitledRoom: '새 비교 룸',
    roomsSection: '세션 룸 기록',
    matchupsSection: '빠른 모델 매치업',
    toggleSidebar: '사이드바 전환',
    exportMarkdown: 'Markdown 내보내기',
    exported: '저장됨',
    addModel: '모델 추가',
    syncPrompts: '동기화',
    clearAll: '초기화',
    settings: '파라미터',
    viewCode: '코드',
    selectModel: '모델 선택',
    searchModels: '모델 ID 또는 프로바이더 검색…',
    noModelsLoaded: '사용 가능한 모델이 없습니다.',
    emptyPaneTitle: '응답 대기 중',
    emptyPaneHint: '아래 입력창에 프롬프트를 보내면 스트리밍과 텔레메트리가 표시됩니다.',
    launchpadTitle: '여러 모델을 동시에 비교해 보세요',
    launchpadSubtitle: '아래 프롬프트를 클릭하면 선택된 모든 모델에 즉시 병렬 스트리밍됩니다.',
    composerPlaceholder: '메시지를 입력하세요… (Enter 전송 · Shift+Enter 줄바꿈)',
    send: '전송',
    stop: '중지',
    retry: '재시도',
    regenerate: '다시 생성',
    copy: '복사',
    copied: '복사됨',
    attachImage: '이미지',
    removeImage: '이미지 제거',
    removePane: '패널 닫기',
    deleteRoom: '룸 삭제',
    turnsUnit: '턴',
    thinkingLabel: '추론 과정',
    thinkingStreaming: '추론 중…',
    variantDefault: '기본',
    paneCountLimit: '최대 4개 모델 동시 비교',
    paramsTitle: '생성 및 Ogem 라우팅 설정',
    systemPrompt: '시스템 프롬프트',
    systemPromptPlaceholder: '모든 모델에 공통 적용할 지침을 입력하세요…',
    temperature: 'Temperature',
    topP: 'Top-P',
    modelDefault: '모델 기본값',
    maxTokens: '최대 출력 토큰',
    reasoningEffort: '추론 강도',
    routingSection: 'Ogem 라우팅 제어',
    routingVariant: '라우팅 변형',
    regionTag: '리전 태그 (X-Ogem-Tags)',
    regionNone: '지정 안 함 (자동)',
    sessionAffinity: '세션 어피니티 (X-Session-ID)',
    sessionAffinityHint: '프롬프트 캐시 적중률을 높이기 위해 턴 간 동일 업스트림에 고정합니다.',
    newSession: '세션 ID 재발급',
    sendSingleHint: '동기화 꺼짐: 첫 번째 패널에만 전송됩니다.',
    budgetExceeded: '프로젝트의 월 예산 한도에 도달했습니다 (HTTP 402). 예산을 늘린 뒤 다시 시도해 주세요.',
    matchupFrontier: '프론티어 쇼다운',
    matchupFast: '초저지연 (:fast)',
    matchupCost: '가성비 최적 (:floor)',
    matchupReasoning: '추론 모델 비교',
    starterPrompts: [
      {
        category: '호스피탈리티 카피',
        label: '글로벌 숙소 프로모션 3톤 영문 번역',
        preview: '루프탑 스파 & 조식 패키지를 간결·프리미엄·친근 3가지 영문 카피로 현지화',
        prompt:
          '다음 숙소 프로모션 문구를 자연스러운 글로벌 영문 카피 3가지 톤(간결함·프리미엄·친근함)으로 번역하고, 각 톤의 핵심 설득 포인트를 표로 정리해 주세요:\n"도심 속 프라이빗 루프탑 스파와 조식 2인이 포함된 주말 특가 패키지"',
      },
      {
        category: '데이터 엔지니어링',
        label: '예약 매출 Top 10 SQL & 복합 인덱스 설계',
        preview: 'PostgreSQL 최근 30일 호텔별 확정 매출 조회 쿼리와 최적 인덱스 제안',
        prompt:
          '예약 테이블 `bookings(id, hotel_id, user_id, checkin_date, status, total_amount)`에서 최근 30일 호텔별 확정 매출 상위 10개를 조회하는 PostgreSQL 쿼리와 권장 복합 인덱스(부분 인덱스 포함)를 코드와 함께 설명해 주세요.',
      },
      {
        category: '구조화 추출',
        label: '긴급 고객 문의 엄격 JSON 스키마 추출',
        preview: '체크인 인원 변경 요청에서 intent, urgency, booking_id를 순수 JSON으로 파싱',
        prompt:
          '아래 고객 문의에서 `intent`, `urgency` (`low`|`medium`|`high`), `booking_id`, `requested_change`, `summary` 필드를 포함한 순수 JSON 코드 블록만 출력해 주세요:\n"내일 체크인인데 예약번호 YNJ-20261210-8841 인원 2명에서 3명으로 변경 가능한지 급히 확인 부탁드립니다."',
      },
      {
        category: '시스템 아키텍처',
        label: '성수기 멀티 리전 LLM 페일오버 설계',
        preview: '서킷 브레이커, 레이턴시 라우팅, 프롬프트 캐시 어피니티 설계 체크리스트',
        prompt:
          '성수기 트래픽이 10배 급증하는 글로벌 여행 플랫폼에서 멀티 프로바이더 AI 게이트웨이의 리전 페일오버, 서킷 브레이커 임계치, 세션 어피니티 기반 프롬프트 캐시 전략을 간결한 아키텍처 체크리스트로 설계해 주세요.',
      },
    ],
  },
  models: {
    title: '모델 탐색기',
    subtitle: 'Ogem 게이트웨이에서 라우팅 가능한 모델의 컨텍스트, 단가, 모달리티, 라이브 엔드포인트를 비교하세요.',
    searchPlaceholder: '모델 ID, 이름, 프로바이더 검색…',
    filtersButton: '필터',
    resetFilters: '필터 초기화',
    sidebarModalities: '입력 모달리티',
    sidebarContext: '컨텍스트 길이',
    sidebarPricing: '입력 단가 (1M 토큰)',
    sidebarCapabilities: '지원 기능',
    sidebarProviders: '프로바이더',
    modText: '텍스트',
    modImage: '이미지',
    modAudio: '오디오',
    ctxAny: '전체',
    priceAny: '전체',
    priceFree: '무료',
    priceUnder05: '≤ $0.50/M',
    priceUnder2: '≤ $2/M',
    priceUnder5: '≤ $5/M',
    allProviders: '전체 프로바이더',
    filterVision: '비전',
    filterTools: '도구 호출',
    filterReasoning: '추론',
    filterFree: '무료',
    sortLabel: '정렬',
    sortPriceAsc: '가격 낮은 순',
    sortPriceDesc: '가격 높은 순',
    sortContextDesc: '컨텍스트 큰 순',
    sortNameAsc: '이름 A–Z',
    viewList: '리스트',
    viewGrid: '그리드',
    colModel: '모델',
    colProvider: '프로바이더',
    colContext: '컨텍스트',
    colInputPrice: '입력 $/1M',
    colOutputPrice: '출력 $/1M',
    colCapabilities: '지원 기능',
    colActions: '작업',
    actionChat: '채팅',
    notChatModel: '채팅 모델이 아닙니다 (임베딩·이미지·음성 모델)',
    actionCompare: '비교',
    actionComparing: '선택됨',
    compareBarSelected: '개 모델 비교 선택됨',
    compareBarClear: '선택 해제',
    compareBarOpen: '멀티 모델 채팅에서 열기',
    compareBarMaxHint: '최대 4개',
    emptyTitle: '조건에 맞는 모델이 없습니다',
    emptyHint: '검색어나 왼쪽 사이드바 필터를 조정해 보세요.',
    clearFilters: '필터 초기화',
    countSuffix: '개 모델',
    freeLabel: '무료',
    inLabel: '입력',
    outLabel: '출력',
    ctxLabel: '컨텍스트',
    drawerSpecs: '모델 사양',
    drawerContext: '컨텍스트 길이',
    drawerMaxOutput: '최대 출력',
    drawerModality: '모달리티',
    drawerInputPrice: '입력 단가 / 1M',
    drawerOutputPrice: '출력 단가 / 1M',
    drawerCachePrice: '캐시 읽기 / 1M',
    drawerLiveEndpoints: '라이브 엔드포인트',
    drawerParams: '지원 파라미터',
    drawerEstimator: '월간 예상 비용 계산기',
    drawerEstimatorUnavailable: '이 모델의 단가 메타데이터가 제공되지 않아 예상 비용을 계산할 수 없습니다.',
    estimatorDailyReqs: '일일 요청 수',
    estimatorAvgInput: '요청당 평균 입력 토큰',
    estimatorAvgOutput: '요청당 평균 출력 토큰',
    estimatorDailySpend: '일 예상 비용',
    estimatorMonthlySpend: '월 예상 비용 (30일)',
    estimatorMonthlyTokens: '월 총 토큰',
    estimatorCacheNote: '캐시 적중 시 입력 단가',
    drawerEndpoints: '라이브 프로바이더 / 리전 엔드포인트',
    drawerEndpointsLoading: '엔드포인트 조회 중…',
    drawerEndpointsEmpty: '등록된 세부 엔드포인트 정보가 없습니다.',
    drawerEndpointsError: '엔드포인트 목록을 불러오지 못했습니다.',
    drawerOpenChat: '채팅에서 열기',
    drawerAddCompare: '비교 패널에 추가',
    drawerSnippets: '빠른 호출 스니펫',
    epProvider: '프로바이더',
    epRegion: '리전 / 태그',
    epStatus: '상태',
    epContext: '컨텍스트',
    epPricing: '입력 / 출력 ($/1M)',
    epLimits: '제한 / ZDR',
    epZdr: 'ZDR',
  },
  providers: {
    title: '프로바이더 & 라우팅 상태',
    subtitle: '현재 게이트웨이에 연결된 활성 프로바이더 상태와 내장 카탈로그를 확인합니다.',
    activeSectionTitle: '활성 구성 프로바이더',
    activeSectionDesc: '현재 게이트웨이에서 실시간 트래픽을 라우팅 중인 프로바이더와 리전, 서킷 브레이커 상태입니다.',
    catalogSectionTitle: '전체 내장 프로바이더 카탈로그',
    catalogSectionDesc: 'Ogem이 기본 어댑터·프리셋으로 지원하는 전체 프로바이더 목록입니다.',
    statEndpoints: '라우팅 가능 엔드포인트',
    statActiveProviders: '활성 프로바이더',
    statStrategy: '라우팅 전략',
    statUptime: '게이트웨이 업타임',
    filterActive: '활성 (구성됨)',
    filterAll: '전체 내장',
    allCategories: '전체 분류',
    searchPlaceholder: '프로바이더 이름 또는 슬러그 검색…',
    colProvider: '프로바이더',
    colCategory: '분류',
    colStatus: '상태',
    colRegions: '리전 / 엔드포인트',
    colCircuit: '서킷 브레이커',
    colModels: '모델 수',
    colCapabilities: '지원 기능',
    statusLive: '활성',
    statusAvailable: '사용 가능',
    circuitClosed: '정상 (Closed)',
    emptyTitle: '조건에 맞는 프로바이더가 없습니다',
    emptyHint: '검색어 또는 분류 필터를 초기화해 보세요.',
    refresh: '새로고침',
    catEnterprise: '엔터프라이즈',
    catInference: '추론 엔진',
    catAggregator: '애그리게이터',
    catRegional: '리저널',
    catLocal: '로컬',
  },
  activity: {
    title: '사용량 랭킹 & 액티비티',
    subtitle: '게이트웨이 요청 집계와 실시간 플레이그라운드 실행 텔레메트리를 분석합니다.',
    refresh: '새로고침',
    statRequests: '총 요청 수',
    statTokens: '총 토큰 수',
    statSpend: '총 사용 금액',
    statAvgLatency: '평균 지연 시간',
    creditsLabel: '크레딧 한도',
    unlimited: '무제한',
    chartVolumeTitle: '요청 및 토큰 추이',
    chartShareTitle: '모델 점유율 분포',
    chartProvidersTitle: '프로바이더별 지연 및 비용',
    metricRequests: '요청',
    metricTokens: '토큰',
    metricSpend: '비용',
    otherModels: '기타 모델',
    rankingsTitle: '모델 리더보드',
    rankingsEmpty: '집계된 모델 호출 기록이 아직 없습니다.',
    colRank: '순위',
    colRankModel: '모델',
    colRankShare: '점유율',
    colRankRequests: '요청',
    colRankTokens: '토큰',
    colRankCost: '비용',
    colRankLatency: '평균 지연',
    logsTitle: '요청 트레이스 로그',
    searchLogsPlaceholder: '모델, 프로바이더, 리전, ID 검색…',
    filterModel: '모델 필터',
    filterProvider: '프로바이더 필터',
    filterStatus: '상태 필터',
    statusAll: '전체 상태',
    statusOk: '정상 (2xx)',
    statusErr: '오류 (4xx/5xx)',
    allModels: '전체 모델',
    allProviders: '전체 프로바이더',
    colTime: '시각',
    colModel: '모델',
    colProviderRegion: '프로바이더 / 리전',
    colTokens: '토큰 (입력/출력)',
    colCost: '비용',
    colLatency: '지연 · GW',
    colStatus: '상태',
    traceId: '요청 ID',
    traceTimestamp: '실행 시각',
    tracePromptTokens: '입력 토큰',
    traceCompletionTokens: '출력 토큰',
    traceGatewayOverhead: '게이트웨이 오버헤드',
    traceCache: '캐시 상태',
    emptyTitle: '아직 기록된 요청이 없습니다',
    emptyHint: '채팅 룸에서 테스트 프롬프트를 실행하면 실시간 추이 차트, 모델 점유율, 요청 트레이스가 즉시 기록됩니다.',
    emptyCta: '채팅에서 테스트 프롬프트 실행',
    sessionBadge: '세션',
  },
  docs: {
    title: '빠른 시작 & API 레퍼런스',
    subtitle: '기존 OpenAI·Anthropic SDK 코드에서 base_url만 변경해 Ogem 게이트웨이에 바로 연동할 수 있습니다.',
    bandEyebrow: 'QUICKSTART · LIVE CONFIG',
    bandTitle: '단 하나의 엔드포인트로 모든 LLM 프로바이더 호출',
    bandDesc: 'API 게이트웨이 또는 직접 런타임 주소를 골라 바로 실행할 수 있는 코드를 복사하세요.',
    endpointModeGateway: 'API 게이트웨이',
    endpointModeDirect: '직접 런타임',
    endpointLabel: '활성 엔드포인트',
    copyCode: '복사',
    copied: '복사됨',
    variantsTitle: '모델 라우팅 변형 (Model Variants)',
    variantsDesc: '모델 ID 뒤에 접미사를 붙여 코드 변경 없이 라우팅 정책을 전환합니다.',
    colVariant: '접미사',
    colBehavior: '라우팅 동작',
    colExample: '사용 예시',
    headersTitle: 'Ogem 제어 및 관측 헤더',
    headersDesc: '리전 고정, 세션 캐시 어피니티, 응답 텔레메트리에 사용하는 표준 헤더입니다.',
    colHeader: '헤더',
    colPurpose: '용도',
    colValue: '값 예시',
    endpointsTitle: '지원 API 엔드포인트',
    endpointsDesc: 'OpenRouter 호환 /api/v1/* 및 표준 OpenAI·Anthropic 경로를 동일하게 제공합니다.',
    endpointsDescGateway: '게이트웨이로는 이 서비스에 등록된 오퍼레이션만 부를 수 있습니다.',
    colMethod: '메서드',
    colPath: '경로',
    colSummary: '설명',
  },
  viewCode: {
    title: '현재 설정으로 코드 생성',
    subtitle: '선택된 모델, 시스템 프롬프트, 대화 메시지 및 라우팅 헤더가 반영된 실행 코드입니다.',
    close: '닫기',
    copy: '복사',
    copied: '복사됨',
  },
  admin: {
    title: '엔터프라이즈 제어판',
    subtitle: '가상 API 키, 조직·팀·사용자 거버넌스, 비용·감사 로그 및 실시간 게이트웨이 운영을 관리합니다.',
    accessDeniedTitle: '관리자 권한이 필요합니다',
    accessDeniedHint: '현재 계정은 제어판에 접근할 수 있는 RBAC 권한을 보유하고 있지 않습니다.',
    backToChat: '채팅으로 돌아가기',
    readOnlyBadge: '읽기 전용',
    refresh: '새로고침',
    cancel: '취소',
    save: '저장',
    create: '생성',
    edit: '수정',
    delete: '삭제',
    confirmDelete: '정말 삭제하시겠습니까?',
    close: '닫기',
    copy: '복사',
    copied: '복사됨',
    loading: '불러오는 중…',
    all: '전체',
    none: '없음',
    unlimited: '무제한',
    active: '활성',
    inactive: '비활성',
    blocked: '차단됨',
    enabled: '활성화',
    disabled: '비활성화',
    durableNoticeTitle: '영구 SQL 저장소 미구성 상태입니다',
    durableNoticeBody: '조직, 팀, 사용자 및 무결성 감사 로그 영구 저장을 사용하려면 게이트웨이 설정에 database (SQLite 또는 PostgreSQL)를 구성하세요.',
    tabs: {
      keys: '가상 키',
      orgs: '조직 · 팀 · 사용자',
      governance: '비용 & 감사 로그',
      operations: '운영 & 진단',
    },
    keys: {
      title: '가상 API 키 관리',
      subtitle: '조직·팀별 모델 허용 목록, 예산 한도, RPM/TPM 제한 및 키 회전 수명주기를 제어합니다.',
      createButton: '새 가상 키 발급',
      searchPlaceholder: '이름, 키 접두사, 조직·팀 ID 검색…',
      filterOrg: '조직 필터',
      filterTeam: '팀 필터',
      filterStatus: '상태 필터',
      statTotal: '전체 키',
      statActive: '활성 키',
      statBlocked: '차단된 키',
      statSpend: '누적 사용 금액',
      colName: '이름',
      colKey: '키 / 접두사',
      colScope: '조직 / 팀',
      colModels: '허용 모델',
      colBudget: '예산 사용량',
      colStatus: '상태',
      colRequests: '요청 수',
      colLastUsed: '최근 사용',
      colActions: '작업',
      allModels: '모든 모델',
      neverUsed: '미사용',
      emptyTitle: '등록된 가상 키가 없습니다',
      emptyHint: '새 가상 키를 발급해 팀 또는 서비스별 예산과 모델 접근 권한을 제어하세요.',
      secretBannerTitle: '새 가상 API 키가 발급되었습니다',
      secretBannerRotatedTitle: '키가 안전하게 회전되었습니다',
      secretBannerWarn: '이 원문 키는 보안상 지금 한 번만 표시됩니다. 창을 닫기 전에 안전한 비밀 저장소에 복사해 두세요.',
      dismissBanner: '확인 후 닫기',
      createModalTitle: '새 가상 API 키 발급',
      editModalTitle: '가상 키 수정',
      fieldName: '키 이름',
      fieldNamePlaceholder: '예: prod-search-service',
      fieldDescription: '설명',
      fieldDescriptionPlaceholder: '용도 또는 소유 서비스 설명…',
      fieldOrg: '조직 (Org)',
      fieldTeam: '팀 (Team)',
      fieldModels: '허용 모델 (쉼표 구분, 비우면 전체)',
      fieldModelsPlaceholder: 'gpt-4o, claude-sonnet-4-6',
      fieldBudget: '예산 한도 (USD)',
      fieldBudgetDuration: '예산 초기화 주기',
      fieldMaxRpm: '최대 RPM',
      fieldMaxTpm: '최대 TPM',
      fieldExpiresAt: '만료 일시 (선택)',
      fieldActive: '키 활성화',
      durationNone: '주기 없음 (누적)',
      durationDaily: '일간 (daily)',
      durationWeekly: '주간 (weekly)',
      durationMonthly: '월간 (monthly)',
      duration24h: '24시간 (24h)',
      actionEdit: '수정',
      actionRotate: '회전',
      actionBlock: '차단',
      actionUnblock: '차단 해제',
      actionResetBudget: '예산 초기화',
      actionDelete: '삭제',
      rotateModalTitle: '가상 키 회전 (무중단 유예 기간 지원)',
      rotateModalHint: '새 키를 즉시 발급합니다. 유예 기간을 설정하면 기존 키도 해당 기간 동안 함께 유효합니다.',
      gracePeriodLabel: '기존 키 유예 기간',
      graceNone: '즉시 만료 (0초)',
      grace1h: '1시간',
      grace24h: '24시간',
      grace7d: '7일',
      blockModalTitle: '가상 키 차단',
      blockReasonLabel: '차단 사유 (선택)',
      blockReasonPlaceholder: '예: 키 유출 의심 또는 예산 초과',
      resetBudgetConfirm: '이 키의 누적 예산 사용량을 $0.00으로 초기화할까요?',
      deleteConfirm: '이 가상 키를 영구 삭제할까요? 삭제 후에는 복구할 수 없습니다.',
    },
    orgTeam: {
      orgsTab: '조직',
      teamsTab: '팀',
      usersTab: '사용자',
      searchPlaceholder: '이름, 이메일, 슬러그 또는 ID 검색…',
      newOrg: '조직 추가',
      newTeam: '팀 추가',
      newUser: '사용자 추가',
      editOrg: '조직 수정',
      editTeam: '팀 수정',
      editUser: '사용자 수정',
      colName: '이름',
      colSlug: '슬러그 / ID',
      colOrg: '조직',
      colTeam: '팀',
      colEmail: '이메일',
      colRole: '역할',
      colBudget: '예산 사용량',
      colLimits: 'RPM / TPM',
      colModels: '허용 모델',
      colStatus: '상태',
      colActions: '작업',
      fieldName: '이름',
      fieldSlug: '슬러그 (선택)',
      fieldDescription: '설명',
      fieldOrg: '소속 조직',
      fieldTeam: '소속 팀',
      fieldEmail: '이메일',
      fieldRole: 'RBAC 역할',
      fieldSsoSub: 'SSO Subject (선택)',
      fieldBudgetUsd: '예산 (USD)',
      fieldBudgetDuration: '예산 주기',
      fieldMaxRpm: '최대 RPM',
      fieldMaxTpm: '최대 TPM',
      fieldAllowedModels: '허용 모델 (쉼표 구분)',
      fieldStatus: '상태',
      statusActive: '활성',
      statusSuspended: '정지',
      emptyOrgs: '등록된 조직이 없습니다.',
      emptyTeams: '등록된 팀이 없습니다.',
      emptyUsers: '등록된 사용자가 없습니다.',
      deleteOrgConfirm: '이 조직을 삭제할까요?',
      deleteTeamConfirm: '이 팀을 삭제할까요?',
      deleteUserConfirm: '이 사용자를 삭제할까요?',
    },
    governance: {
      spendTitle: '영구 비용 집계 & 로그',
      spendSubtitle: '기간·모델·프로바이더·조직·팀·키 단위로 사용량과 비용을 집계하고 세부 요청을 조회합니다.',
      inMemoryFallback: 'SQL 저장소가 비활성화되어 최근 인메모리 링 버퍼 기준으로 집계 중입니다.',
      groupByLabel: '집계 기준',
      groupDay: '일별',
      groupModel: '모델별',
      groupProvider: '프로바이더별',
      groupTeam: '팀별',
      groupOrg: '조직별',
      groupKey: '키별',
      filterProviderPlaceholder: '프로바이더 필터…',
      filterModelPlaceholder: '모델 필터…',
      statRequests: '총 요청 수',
      statSpend: '총 비용 (USD)',
      statTokens: '총 토큰',
      statCacheHit: '캐시 적중률',
      statAvgLatency: '평균 지연',
      breakdownTitle: '그룹별 비용 분포',
      logsTitle: '세부 비용 로그',
      colTime: '시각',
      colModel: '모델',
      colProvider: '프로바이더',
      colScope: '조직 / 팀 / 키',
      colTokens: '토큰',
      colCost: '비용',
      colLatency: '지연',
      colStatus: '상태',
      emptySpend: '조건에 맞는 비용 로그가 없습니다.',
      auditTitle: '위변조 방지 감사 로그 (SHA-256 체인)',
      auditSubtitle: '모든 제어판 변경 이력이 암호학적 해시 체인으로 연결되어 무결성을 검증할 수 있습니다.',
      verifyChainButton: '해시 체인 검증',
      verifyingChain: '검증 중…',
      chainVerified: '해시 체인 무결성 검증 통과',
      chainBroken: '해시 체인 무결성 손상 감지',
      chainNotDurable: 'SQL 저장소가 없어 영구 감사 체인이 비활성화되어 있습니다.',
      entriesChecked: '검증된 항목',
      lastHash: '최신 해시',
      brokenAt: '손상 위치',
      filterCategory: '카테고리 필터…',
      filterAction: '작업 필터…',
      filterResult: '결과 필터',
      colSeq: '순번',
      colEvent: '이벤트 / 작업',
      colActor: '수행자',
      colResource: '대상 리소스',
      colResult: '결과',
      colHash: '엔트리 해시',
      diffBefore: '변경 전 (Before)',
      diffAfter: '변경 후 (After)',
      diffDetails: '세부 정보 (Details)',
      prevHash: '이전 해시',
      entryHash: '현재 해시',
      emptyAudit: '기록된 감사 로그가 없습니다.',
    },
    ops: {
      pricingTitle: '원격 모델 단가 동기화',
      pricingSubtitle: '원격 카탈로그에서 모델 단가 및 컨텍스트 메타데이터를 주기적으로 동기화합니다.',
      syncNow: '지금 동기화',
      syncing: '동기화 중…',
      pricingModels: '적용 모델 수',
      pricingCatalogModels: '카탈로그 모델 수',
      pricingEtag: 'ETag',
      pricingLastSync: '마지막 동기화',
      pricingSyncCount: '동기화 횟수',
      pricingDisabled: '원격 단가 동기화가 비활성화되어 있습니다.',
      cooldownsTitle: '활성 라우팅 쿨다운',
      cooldownsSubtitle: '속도 제한(429) 또는 장애로 인해 일시 회피 중인 모델·계정 엔드포인트입니다.',
      clearAllCooldowns: '전체 해제',
      clearCooldown: '해제',
      colScope: '범위',
      colProvider: '프로바이더 / 리전',
      colTarget: '모델 / 계정',
      colRemaining: '남은 TTL',
      colFailures: '연속 실패',
      colReason: '사유',
      emptyCooldowns: '현재 쿨다운 상태인 엔드포인트가 없습니다.',
      payloadTitle: '선언형 페이로드 변환 규칙',
      payloadSubtitle: '요청·응답 본문에 결정론적 순서(default → override → replace → filter)로 적용되는 JSON 규칙입니다.',
      payloadRuleCount: '활성 규칙 수',
      phaseDefault: 'default',
      phaseOverride: 'override',
      phaseReplace: 'replace',
      phaseFilter: 'filter',
      colRuleName: '규칙 이름',
      colRulePhase: '단계',
      colRuleDirection: '방향',
      colRuleMatchers: '매처 (모델 · 프로바이더)',
      colRuleTargets: '대상 경로 / 파라미터',
      emptyPayloadRules: '구성된 페이로드 변환 규칙이 없습니다.',
      spoolTitle: '진단 오류 와이어 스풀',
      spoolSubtitle: '민감 정보가 마스킹된 오류 요청·응답 원문을 안전하게 점검합니다.',
      spoolDisabled: '진단 와이어 스풀이 비활성화되어 있습니다 (diagnostics.enabled: false).',
      spoolEntries: '저장 항목',
      spoolDiskUsage: '디스크 사용량',
      spoolMode: '캡처 모드',
      spoolModeAll: '전체 요청',
      spoolModeErrors: '오류 전용 (4xx/5xx)',
      spoolClearAll: '스풀 비우기',
      spoolClearConfirm: '저장된 모든 진단 와이어 캡처를 삭제할까요?',
      spoolFilterStatus: '상태 코드',
      spoolStatusAll: '전체 상태',
      spoolInspect: '와이어 점검',
      spoolDrawerTitle: '와이어 캡처 상세 (민감정보 마스킹됨)',
      spoolRequestHeaders: '요청 헤더',
      spoolRequestBody: '요청 본문',
      spoolResponseHeaders: '응답 헤더',
      spoolResponseBody: '응답 본문',
      spoolTruncated: '본문이 크기 제한으로 일부 잘렸습니다.',
      emptySpool: '기록된 오류 와이어 캡처가 없습니다.',
      oauthTitle: '컨슈머 OAuth 풀 (옵트인)',
      oauthSubtitle: '선택적으로 활성화할 수 있는 다중 계정 OAuth 구독 풀입니다. 토큰 원문은 API로 노출되지 않습니다.',
      oauthDisabledBadge: '비활성화됨 (엔터프라이즈 공식 API 모드)',
      oauthDisabledHint: '엔터프라이즈 기본값으로 꺼져 있습니다. 사용하려면 설정에서 oauth_pool.enabled: true 를 명시적으로 활성화하세요.',
      oauthAddAccount: '계정 연결',
      oauthStrategy: '선택 전략',
      oauthActiveAccounts: '활성 계정',
      oauthProviderHealth: '프로바이더별 계정 상태',
      colAccount: '계정 / 라벨',
      colProviderCol: '프로바이더',
      colOauthStatus: '상태',
      colPriority: '우선순위 / 가중치',
      colExpires: '토큰 만료',
      colRefreshed: '최근 갱신',
      colOauthActions: '작업',
      actionRefreshToken: '토큰 갱신',
      actionEnable: '활성화',
      actionDisable: '비활성화',
      actionRemove: '제거',
      removeAccountConfirm: '이 OAuth 계정을 풀에서 제거할까요?',
      emptyOauthAccounts: '연결된 OAuth 계정이 없습니다.',
      oauthModalTitle: 'OAuth 구독 계정 연결',
      oauthFlowPkce: 'PKCE 브라우저 인증',
      oauthFlowDevice: '디바이스 코드 인증',
      oauthProviderLabel: '프로바이더',
      oauthAccountLabel: '계정 라벨 (선택)',
      oauthAccountLabelPlaceholder: '예: team-sub-1',
      oauthProxyUrl: '프록시 URL (선택)',
      oauthStartPkce: '인증 URL 생성',
      oauthAuthorizeStep: '1) 아래 인증 페이지에서 로그인한 뒤 2) 리디렉션된 콜백 URL 또는 코드를 붙여넣으세요.',
      oauthOpenAuthorizeUrl: '인증 페이지 열기',
      oauthCallbackLabel: '콜백 URL 또는 인증 코드',
      oauthCallbackPlaceholder: 'http://localhost:.../callback?code=... 또는 코드 문자열',
      oauthCompletePkce: '인증 완료 및 계정 추가',
      oauthStartDevice: '디바이스 코드 발급',
      oauthDeviceCodeLabel: '사용자 인증 코드',
      oauthOpenVerifyUrl: '인증 사이트 열기',
      oauthPollDevice: '인증 완료 확인 (폴링)',
      oauthPolling: '확인 중…',
      oauthPendingMsg: '아직 브라우저 인증이 완료되지 않았습니다. 완료 후 다시 확인하세요.',
      oauthCompletedMsg: '계정이 성공적으로 연결되었습니다.',
    },
  },
  footer: {
    endpointsUnit: '개 엔드포인트',
    offline: '연결 대기',
  },
};

const en: TranslationStrings = {
  nav: {
    chat: 'Chat',
    models: 'Models',
    providers: 'Providers',
    activity: 'Activity',
    admin: 'Admin',
    docs: 'Docs',
    searchPlaceholder: 'Search models, providers, actions…',
    searchShort: 'Search',
    standaloneConnect: 'Connect',
    connected: 'Connected',
    disconnected: 'Disconnected',
    projectPrefix: 'Project',
    themeToDark: 'Switch to dark mode',
    themeToLight: 'Switch to light mode',
    signOut: 'Sign Out',
    connectionSettings: 'Connection Settings',
    signedInViaOidc: 'SSO Session',
    signedInViaKey: 'API Key Session',
    orgPrefix: 'Org',
    rolePrefix: 'Role',
    roles: {
      platform_admin: 'Platform Admin',
      org_admin: 'Org Admin',
      team_admin: 'Team Admin',
      auditor: 'Auditor',
      member: 'Member',
      viewer: 'Viewer',
      service_account: 'Service Account',
    },
  },
  login: {
    title: 'Sign in to ogem',
    subtitle: 'Access unified multi-provider model catalog, side-by-side playground, and live gateway telemetry.',
    checkingSession: 'Verifying session…',
    ssoButtonPrefix: 'Sign in with ',
    ssoButtonSuffix: '',
    ssoHint: 'Authenticate with your organization SSO session — no browser API keys required.',
    orDivider: 'or',
    apiKeyToggle: 'Connect with API Key',
    apiKeySubmit: 'Connect Gateway',
    apiKeyVerifying: 'Verifying key…',
    apiKeyBadge: 'Self-hosted · Local dev',
    sessionExpired: 'Your session has expired. Please sign in again.',
    footnote: 'Session-scoped authentication only · Cleared when the browser tab closes.',
    showKey: 'Show key',
    hideKey: 'Hide key',
  },
  palette: {
    placeholder: 'Type a model ID, compare preset, or view…',
    empty: 'No matching results.',
    groupModels: 'Models',
    groupCompare: 'Quick Compare Presets',
    groupNav: 'Navigation',
    openInChat: 'Open in Chat',
    inspectModel: 'Inspect',
    compareFrontierTitle: 'Frontier Showdown',
    compareFrontierDesc: 'Side-by-side comparison across top available providers',
    compareFastTitle: 'Ultra-Fast (:fast)',
    compareFastDesc: 'Prioritize fastest TTFT routing across active models',
    compareCostTitle: 'Cost-Optimal (:floor)',
    compareCostDesc: 'Compare quality vs spend using lowest-cost endpoints',
    compareReasoningTitle: 'Reasoning Showdown',
    compareReasoningDesc: 'Compare extended thinking models side by side',
    hintNavigate: 'Navigate',
    hintSelect: 'Select',
    hintClose: 'Close',
  },
  connect: {
    title: 'Connect to Ogem Gateway',
    subtitle: 'Manage the target Ogem endpoint and API key for standalone mode.',
    baseUrlLabel: 'Ogem Base URL',
    baseUrlPlaceholder: 'https://ogem.example.com or http://localhost:8080',
    apiKeyLabel: 'API Key (Bearer token)',
    apiKeyPlaceholder: 'ogem-sk-… or Virtual Key',
    sessionNotice: 'Credentials are kept only in this tab’s sessionStorage and are never used inside a host console.',
    save: 'Apply Connection',
    disconnect: 'Disconnect',
    cancel: 'Cancel',
    bannerText: 'Running in standalone mode. Connect an Ogem base URL and API key.',
    bannerAction: 'Connect Gateway',
    iframeConnecting: 'Waiting for the console context…',
    iframeErrorTitle: 'Failed to initialize the console context',
    retry: 'Retry',
    openInConsole: 'Open in the console (SSO)',
    openInConsoleHint: 'Sign in with organization SSO without managing browser API keys.',
  },
  chat: {
    title: 'Chat Room',
    newRoom: 'New Room',
    untitledRoom: 'Untitled Room',
    roomsSection: 'Session Rooms',
    matchupsSection: 'Quick Matchups',
    toggleSidebar: 'Toggle sidebar',
    exportMarkdown: 'Export MD',
    exported: 'Exported',
    addModel: 'Add Model',
    syncPrompts: 'Sync',
    clearAll: 'Clear',
    settings: 'Parameters',
    viewCode: 'Code',
    selectModel: 'Select model',
    searchModels: 'Search model ID or provider…',
    noModelsLoaded: 'No models available.',
    emptyPaneTitle: 'Ready for prompt',
    emptyPaneHint: 'Send a prompt below to stream responses with live TTFT, tok/s, cost, and gateway overhead.',
    launchpadTitle: 'Compare models side by side',
    launchpadSubtitle: 'Pick a prompt below to stream immediately across every selected model pane.',
    composerPlaceholder: 'Message models… (Enter to send · Shift+Enter for newline)',
    send: 'Send',
    stop: 'Stop',
    retry: 'Retry',
    regenerate: 'Regenerate',
    copy: 'Copy',
    copied: 'Copied',
    attachImage: 'Image',
    removeImage: 'Remove image',
    removePane: 'Close pane',
    deleteRoom: 'Delete room',
    turnsUnit: 'turns',
    thinkingLabel: 'Reasoning',
    thinkingStreaming: 'Thinking…',
    variantDefault: 'Default',
    paneCountLimit: 'Up to 4 parallel models',
    paramsTitle: 'Parameters & Ogem Routing',
    systemPrompt: 'System Prompt',
    systemPromptPlaceholder: 'Instructions applied across active panes…',
    temperature: 'Temperature',
    topP: 'Top-P',
    modelDefault: 'Model default',
    maxTokens: 'Max Output Tokens',
    reasoningEffort: 'Reasoning Effort',
    routingSection: 'Ogem Routing Controls',
    routingVariant: 'Routing Variant',
    regionTag: 'Region Tag (X-Ogem-Tags)',
    regionNone: 'Auto (no tag)',
    sessionAffinity: 'Session Affinity (X-Session-ID)',
    sessionAffinityHint: 'Pins turns to the same upstream endpoint to maximize prompt cache hits.',
    newSession: 'New session ID',
    sendSingleHint: 'Sync off: sends only to the first pane.',
    budgetExceeded: 'Monthly budget limit reached for the project (HTTP 402). Raise the budget to continue.',
    matchupFrontier: 'Frontier Showdown',
    matchupFast: 'Ultra-Fast (:fast)',
    matchupCost: 'Cost-Optimal (:floor)',
    matchupReasoning: 'Reasoning',
    starterPrompts: [
      {
        category: 'Hospitality Copy',
        label: 'Localize luxury stay promo in 3 tones',
        preview: 'Translate rooftop spa & breakfast promo into concise, editorial, and friendly English',
        prompt:
          'Translate this hospitality promotion into 3 natural English tones (concise, editorial luxury, friendly) and summarize the positioning angle of each in a Markdown table:\n"도심 속 프라이빗 루프탑 스파와 조식 2인이 포함된 주말 특가 패키지"',
      },
      {
        category: 'Database Engineering',
        label: 'Top 10 hotel revenue SQL + composite index',
        preview: 'PostgreSQL 30-day confirmed booking query and optimal partial composite index',
        prompt:
          'Write an optimal PostgreSQL query and recommended composite/partial index to fetch the top 10 hotels by confirmed booking revenue over the last 30 days from `bookings(id, hotel_id, user_id, checkin_date, status, total_amount)`.',
      },
      {
        category: 'Structured Extraction',
        label: 'Strict JSON from urgent guest inquiry',
        preview: 'Extract intent, urgency, booking_id, and requested change as pure JSON',
        prompt:
          'Extract pure JSON (code block only) with fields `intent`, `urgency` (`low`|`medium`|`high`), `booking_id`, `requested_change`, and `summary` from this message:\n"Checking in tomorrow under booking YNJ-20261210-8841 — can we urgently update occupancy from 2 to 3 guests?"',
      },
      {
        category: 'System Architecture',
        label: 'Peak-season multi-region LLM failover',
        preview: 'Circuit breakers, latency routing, and prompt-cache affinity checklist',
        prompt:
          'Design a concise engineering checklist for a global travel platform handling 10x peak traffic across a multi-provider AI gateway: region failover, circuit-breaker thresholds, and session-affinity prompt caching.',
      },
    ],
  },
  models: {
    title: 'Models Explorer',
    subtitle: 'Explore pricing, context windows, modalities, and live routed provider endpoints.',
    searchPlaceholder: 'Filter by model ID, name, or provider…',
    filtersButton: 'Filters',
    resetFilters: 'Reset filters',
    sidebarModalities: 'Input Modalities',
    sidebarContext: 'Context Length',
    sidebarPricing: 'Prompt Pricing',
    sidebarCapabilities: 'Capabilities',
    sidebarProviders: 'Providers',
    modText: 'Text',
    modImage: 'Image',
    modAudio: 'Audio',
    ctxAny: 'Any',
    priceAny: 'Any',
    priceFree: 'Free',
    priceUnder05: '≤ $0.50/M',
    priceUnder2: '≤ $2/M',
    priceUnder5: '≤ $5/M',
    allProviders: 'All providers',
    filterVision: 'Vision',
    filterTools: 'Tools',
    filterReasoning: 'Reasoning',
    filterFree: 'Free',
    sortLabel: 'Sort',
    sortPriceAsc: 'Price: Low → High',
    sortPriceDesc: 'Price: High → Low',
    sortContextDesc: 'Context Window',
    sortNameAsc: 'Name A–Z',
    viewList: 'List',
    viewGrid: 'Grid',
    colModel: 'Model',
    colProvider: 'Provider',
    colContext: 'Context',
    colInputPrice: 'Input $/1M',
    colOutputPrice: 'Output $/1M',
    colCapabilities: 'Capabilities',
    colActions: 'Actions',
    actionChat: 'Chat',
    notChatModel: 'Not a chat model (embedding, image or audio)',
    actionCompare: 'Compare',
    actionComparing: 'Selected',
    compareBarSelected: 'selected for compare',
    compareBarClear: 'Clear',
    compareBarOpen: 'Open in Multi-Model Chat',
    compareBarMaxHint: 'max 4',
    emptyTitle: 'No matching models',
    emptyHint: 'Adjust your search query or clear sidebar filters.',
    clearFilters: 'Clear filters',
    countSuffix: 'models',
    freeLabel: 'Free',
    inLabel: 'in',
    outLabel: 'out',
    ctxLabel: 'ctx',
    drawerSpecs: 'Model Specifications',
    drawerContext: 'Context Window',
    drawerMaxOutput: 'Max Output',
    drawerModality: 'Modality',
    drawerInputPrice: 'Input / 1M',
    drawerOutputPrice: 'Output / 1M',
    drawerCachePrice: 'Cache Read / 1M',
    drawerLiveEndpoints: 'Live Endpoints',
    drawerParams: 'Supported Parameters',
    drawerEstimator: 'Monthly Cost Estimator',
    drawerEstimatorUnavailable: 'Pricing metadata is not published for this model.',
    estimatorDailyReqs: 'Daily requests',
    estimatorAvgInput: 'Avg input tokens / req',
    estimatorAvgOutput: 'Avg output tokens / req',
    estimatorDailySpend: 'Est. daily spend',
    estimatorMonthlySpend: 'Est. monthly (30d)',
    estimatorMonthlyTokens: 'Monthly tokens',
    estimatorCacheNote: 'Cached input read rate',
    drawerEndpoints: 'Live Provider / Region Endpoints',
    drawerEndpointsLoading: 'Loading live endpoints…',
    drawerEndpointsEmpty: 'No individual endpoint descriptors returned.',
    drawerEndpointsError: 'Unable to load endpoint descriptors.',
    drawerOpenChat: 'Chat',
    drawerAddCompare: 'Compare',
    drawerSnippets: 'Quickstart Snippets',
    epProvider: 'Provider',
    epRegion: 'Region / Tag',
    epStatus: 'Status',
    epContext: 'Context',
    epPricing: 'In / Out ($/1M)',
    epLimits: 'Limits / ZDR',
    epZdr: 'ZDR',
  },
  providers: {
    title: 'Providers & Routing Health',
    subtitle: 'Inspect active configured gateway providers, circuit breakers, and built-in catalog coverage.',
    activeSectionTitle: 'Active Configured Providers',
    activeSectionDesc: 'Providers currently routing live traffic with real-time region and circuit-breaker status.',
    catalogSectionTitle: 'Full Built-in Provider Catalog',
    catalogSectionDesc: 'Every upstream provider supported natively or via built-in gateway presets.',
    statEndpoints: 'Routable Endpoints',
    statActiveProviders: 'Active Providers',
    statStrategy: 'Routing Strategy',
    statUptime: 'Gateway Uptime',
    filterActive: 'Active (Configured)',
    filterAll: 'All Built-in',
    allCategories: 'All categories',
    searchPlaceholder: 'Search provider name or slug…',
    colProvider: 'Provider',
    colCategory: 'Category',
    colStatus: 'Status',
    colRegions: 'Regions / Endpoints',
    colCircuit: 'Circuit Breaker',
    colModels: 'Models',
    colCapabilities: 'Capabilities',
    statusLive: 'Live',
    statusAvailable: 'Available',
    circuitClosed: 'Closed',
    emptyTitle: 'No providers match these filters',
    emptyHint: 'Clear your search query or select All categories.',
    refresh: 'Refresh',
    catEnterprise: 'Enterprise',
    catInference: 'Inference',
    catAggregator: 'Aggregator',
    catRegional: 'Regional',
    catLocal: 'Local',
  },
  activity: {
    title: 'Rankings & Activity',
    subtitle: 'Analyze live gateway traffic trends, model share distribution, latency, and request traces.',
    refresh: 'Refresh',
    statRequests: 'Total Requests',
    statTokens: 'Total Tokens',
    statSpend: 'Total Spend',
    statAvgLatency: 'Avg Latency',
    creditsLabel: 'Credit Budget',
    unlimited: 'Unlimited',
    chartVolumeTitle: 'Request & Token Volume',
    chartShareTitle: 'Model Market Share',
    chartProvidersTitle: 'Provider Latency & Cost',
    metricRequests: 'Requests',
    metricTokens: 'Tokens',
    metricSpend: 'Spend',
    otherModels: 'Other',
    rankingsTitle: 'Model Leaderboard',
    rankingsEmpty: 'No model usage recorded yet.',
    colRank: '#',
    colRankModel: 'Model',
    colRankShare: 'Share',
    colRankRequests: 'Requests',
    colRankTokens: 'Tokens',
    colRankCost: 'Spend',
    colRankLatency: 'Avg Latency',
    logsTitle: 'Request Trace Log',
    searchLogsPlaceholder: 'Search model, provider, region, ID…',
    filterModel: 'Filter model',
    filterProvider: 'Filter provider',
    filterStatus: 'Filter status',
    statusAll: 'All status',
    statusOk: '2xx OK',
    statusErr: '4xx / 5xx',
    allModels: 'All models',
    allProviders: 'All providers',
    colTime: 'Time',
    colModel: 'Model',
    colProviderRegion: 'Provider / Region',
    colTokens: 'Tokens (in/out)',
    colCost: 'Cost',
    colLatency: 'Latency · GW',
    colStatus: 'Status',
    traceId: 'Request ID',
    traceTimestamp: 'Timestamp',
    tracePromptTokens: 'Prompt tokens',
    traceCompletionTokens: 'Completion tokens',
    traceGatewayOverhead: 'Gateway overhead',
    traceCache: 'Cache status',
    emptyTitle: 'No requests recorded yet',
    emptyHint: 'Run a test prompt in the Chat Room to populate live volume charts, model market share, and request traces.',
    emptyCta: 'Run a test prompt in Chat',
    sessionBadge: 'Session',
  },
  docs: {
    title: 'Quickstart & API Reference',
    subtitle: 'Point any OpenAI or Anthropic SDK at Ogem by changing only the base URL and API key.',
    bandEyebrow: 'QUICKSTART · LIVE CONFIG',
    bandTitle: 'One endpoint. Every routed provider.',
    bandDesc: 'Switch between an API gateway and the direct runtime endpoint to copy syntax-highlighted snippets.',
    endpointModeGateway: 'API Gateway',
    endpointModeDirect: 'Direct Runtime',
    endpointLabel: 'Active Base URL',
    copyCode: 'Copy',
    copied: 'Copied',
    variantsTitle: 'Model Variants',
    variantsDesc: 'Append a suffix to any model ID to override routing behavior per request.',
    colVariant: 'Suffix',
    colBehavior: 'Routing Behavior',
    colExample: 'Example',
    headersTitle: 'Routing & Observability Headers',
    headersDesc: 'Control region residency, session cache affinity, and inspect per-request gateway headers.',
    colHeader: 'Header',
    colPurpose: 'Purpose',
    colValue: 'Example',
    endpointsTitle: 'Supported Endpoints',
    endpointsDesc: 'Drop-in OpenRouter (/api/v1/*), OpenAI, Anthropic, and Gemini paths served by Ogem.',
    endpointsDescGateway: 'Through the gateway, only the operations registered for this service answer.',
    colMethod: 'Method',
    colPath: 'Path',
    colSummary: 'Description',
  },
  viewCode: {
    title: 'Generated Request Code',
    subtitle: 'Live snippet reflecting your active model, system prompt, messages, and routing headers.',
    close: 'Close',
    copy: 'Copy',
    copied: 'Copied',
  },
  admin: {
    title: 'Enterprise Control Plane',
    subtitle: 'Manage virtual API keys, organizations, teams, users, durable spend & audit governance, and gateway operations.',
    accessDeniedTitle: 'Administrator permission required',
    accessDeniedHint: 'Your current account does not hold any RBAC permissions for the control plane.',
    backToChat: 'Back to Chat',
    readOnlyBadge: 'Read-only',
    refresh: 'Refresh',
    cancel: 'Cancel',
    save: 'Save',
    create: 'Create',
    edit: 'Edit',
    delete: 'Delete',
    confirmDelete: 'Are you sure you want to delete this item?',
    close: 'Close',
    copy: 'Copy',
    copied: 'Copied',
    loading: 'Loading…',
    all: 'All',
    none: 'None',
    unlimited: 'Unlimited',
    active: 'Active',
    inactive: 'Inactive',
    blocked: 'Blocked',
    enabled: 'Enabled',
    disabled: 'Disabled',
    durableNoticeTitle: 'Durable SQL persistence is not configured',
    durableNoticeBody: 'Configure database: (SQLite or PostgreSQL) in your gateway config to enable persistent organizations, teams, users, and hash-chained audit storage.',
    tabs: {
      keys: 'Virtual Keys',
      orgs: 'Orgs & Teams',
      governance: 'Spend & Audit',
      operations: 'Operations',
    },
    keys: {
      title: 'Virtual API Keys',
      subtitle: 'Issue scoped keys with model allowlists, USD budgets, RPM/TPM caps, rotation grace periods, and instant blocking.',
      createButton: 'Create Key',
      searchPlaceholder: 'Search by name, prefix, org or team ID…',
      filterOrg: 'Filter org',
      filterTeam: 'Filter team',
      filterStatus: 'Filter status',
      statTotal: 'Total Keys',
      statActive: 'Active',
      statBlocked: 'Blocked',
      statSpend: 'Tracked Spend',
      colName: 'Name',
      colKey: 'Key / Prefix',
      colScope: 'Org / Team',
      colModels: 'Models',
      colBudget: 'Budget Usage',
      colStatus: 'Status',
      colRequests: 'Requests',
      colLastUsed: 'Last Used',
      colActions: 'Actions',
      allModels: 'All models',
      neverUsed: 'Never',
      emptyTitle: 'No virtual keys found',
      emptyHint: 'Create a virtual key to enforce per-team budgets, rate limits, and model scoping.',
      secretBannerTitle: 'Virtual key created — copy it now',
      secretBannerRotatedTitle: 'Key rotated — copy the new secret now',
      secretBannerWarn: 'For security, this raw API key is shown only once and cannot be retrieved again after closing this banner.',
      dismissBanner: 'Done',
      createModalTitle: 'Create Virtual API Key',
      editModalTitle: 'Edit Virtual Key',
      fieldName: 'Key Name',
      fieldNamePlaceholder: 'e.g. prod-inference-svc',
      fieldDescription: 'Description',
      fieldDescriptionPlaceholder: 'Service or owner notes…',
      fieldOrg: 'Organization',
      fieldTeam: 'Team',
      fieldModels: 'Allowed Models (comma-separated, blank = all)',
      fieldModelsPlaceholder: 'gpt-4o, claude-sonnet-4-6',
      fieldBudget: 'Budget Limit (USD)',
      fieldBudgetDuration: 'Budget Reset Window',
      fieldMaxRpm: 'Max RPM',
      fieldMaxTpm: 'Max TPM',
      fieldExpiresAt: 'Expiration (optional)',
      fieldActive: 'Key active',
      durationNone: 'No reset (lifetime)',
      durationDaily: 'Daily',
      durationWeekly: 'Weekly',
      durationMonthly: 'Monthly',
      duration24h: '24 hours (24h)',
      actionEdit: 'Edit',
      actionRotate: 'Rotate',
      actionBlock: 'Block',
      actionUnblock: 'Unblock',
      actionResetBudget: 'Reset Budget',
      actionDelete: 'Delete',
      rotateModalTitle: 'Rotate Virtual Key',
      rotateModalHint: 'Mint a new key secret immediately. Optional grace period keeps the previous secret valid during cutover.',
      gracePeriodLabel: 'Grace Period',
      graceNone: 'Immediate cutover (0s)',
      grace1h: '1 hour',
      grace24h: '24 hours',
      grace7d: '7 days',
      blockModalTitle: 'Block Virtual Key',
      blockReasonLabel: 'Reason (optional)',
      blockReasonPlaceholder: 'e.g. Suspected leak or quota violation',
      resetBudgetConfirm: 'Reset accrued spend on this key to $0.00?',
      deleteConfirm: 'Permanently delete this virtual key? This cannot be undone.',
    },
    orgTeam: {
      orgsTab: 'Organizations',
      teamsTab: 'Teams',
      usersTab: 'Users',
      searchPlaceholder: 'Search by name, email, slug, or ID…',
      newOrg: 'New Organization',
      newTeam: 'New Team',
      newUser: 'New User',
      editOrg: 'Edit Organization',
      editTeam: 'Edit Team',
      editUser: 'Edit User',
      colName: 'Name',
      colSlug: 'Slug / ID',
      colOrg: 'Organization',
      colTeam: 'Team',
      colEmail: 'Email',
      colRole: 'Role',
      colBudget: 'Budget Usage',
      colLimits: 'RPM / TPM',
      colModels: 'Allowed Models',
      colStatus: 'Status',
      colActions: 'Actions',
      fieldName: 'Name',
      fieldSlug: 'Slug (optional)',
      fieldDescription: 'Description',
      fieldOrg: 'Organization',
      fieldTeam: 'Team',
      fieldEmail: 'Email',
      fieldRole: 'RBAC Role',
      fieldSsoSub: 'SSO Subject (optional)',
      fieldBudgetUsd: 'Budget (USD)',
      fieldBudgetDuration: 'Budget Window',
      fieldMaxRpm: 'Max RPM',
      fieldMaxTpm: 'Max TPM',
      fieldAllowedModels: 'Allowed Models (comma-separated)',
      fieldStatus: 'Status',
      statusActive: 'Active',
      statusSuspended: 'Suspended',
      emptyOrgs: 'No organizations registered yet.',
      emptyTeams: 'No teams registered yet.',
      emptyUsers: 'No users registered yet.',
      deleteOrgConfirm: 'Delete this organization?',
      deleteTeamConfirm: 'Delete this team?',
      deleteUserConfirm: 'Delete this user?',
    },
    governance: {
      spendTitle: 'Durable Spend Rollup & Logs',
      spendSubtitle: 'Aggregate spend, tokens, cache efficiency, and latency by day, model, provider, org, team, or key.',
      inMemoryFallback: 'SQL persistence is disabled; showing fallback aggregation from the in-memory activity ring.',
      groupByLabel: 'Group by',
      groupDay: 'Day',
      groupModel: 'Model',
      groupProvider: 'Provider',
      groupTeam: 'Team',
      groupOrg: 'Org',
      groupKey: 'Key',
      filterProviderPlaceholder: 'Filter provider…',
      filterModelPlaceholder: 'Filter model…',
      statRequests: 'Total Requests',
      statSpend: 'Total Spend',
      statTokens: 'Total Tokens',
      statCacheHit: 'Cache Hit Rate',
      statAvgLatency: 'Avg Latency',
      breakdownTitle: 'Spend Breakdown',
      logsTitle: 'Spend Log Entries',
      colTime: 'Time',
      colModel: 'Model',
      colProvider: 'Provider',
      colScope: 'Org / Team / Key',
      colTokens: 'Tokens',
      colCost: 'Cost',
      colLatency: 'Latency',
      colStatus: 'Status',
      emptySpend: 'No spend records match the active filters.',
      auditTitle: 'Tamper-Evident Audit Log (SHA-256 Chain)',
      auditSubtitle: 'Every control-plane mutation is cryptographically hash-chained for integrity verification.',
      verifyChainButton: 'Verify Hash Chain',
      verifyingChain: 'Verifying…',
      chainVerified: 'Cryptographic hash chain verified',
      chainBroken: 'Hash chain integrity violation detected',
      chainNotDurable: 'Durable SQL storage is not enabled for audit hash chaining.',
      entriesChecked: 'Entries checked',
      lastHash: 'Head hash',
      brokenAt: 'First broken entry',
      filterCategory: 'Filter category…',
      filterAction: 'Filter action…',
      filterResult: 'Result',
      colSeq: 'Seq',
      colEvent: 'Event / Action',
      colActor: 'Actor',
      colResource: 'Resource',
      colResult: 'Result',
      colHash: 'Entry Hash',
      diffBefore: 'Before JSON',
      diffAfter: 'After JSON',
      diffDetails: 'Details JSON',
      prevHash: 'Prev Hash',
      entryHash: 'Entry Hash',
      emptyAudit: 'No audit log entries recorded yet.',
    },
    ops: {
      pricingTitle: 'Remote Pricing Sync',
      pricingSubtitle: 'Synchronize upstream model pricing and context window catalogs with ETag caching.',
      syncNow: 'Sync Now',
      syncing: 'Syncing…',
      pricingModels: 'Live Models',
      pricingCatalogModels: 'Catalog Models',
      pricingEtag: 'ETag',
      pricingLastSync: 'Last Sync',
      pricingSyncCount: 'Sync Runs',
      pricingDisabled: 'Remote pricing sync is currently disabled.',
      cooldownsTitle: 'Active Routing Cooldowns',
      cooldownsSubtitle: 'Model- or account-scoped endpoints temporarily backing off after rate limits or failures.',
      clearAllCooldowns: 'Clear All',
      clearCooldown: 'Clear',
      colScope: 'Scope',
      colProvider: 'Provider / Region',
      colTarget: 'Model / Account',
      colRemaining: 'Remaining TTL',
      colFailures: 'Failures',
      colReason: 'Reason',
      emptyCooldowns: 'No active routing cooldowns.',
      payloadTitle: 'Declarative Payload Rules',
      payloadSubtitle: 'Read-only summary of JSON path transforms executed in deterministic phase order (default → override → replace → filter).',
      payloadRuleCount: 'Active Rules',
      phaseDefault: 'default',
      phaseOverride: 'override',
      phaseReplace: 'replace',
      phaseFilter: 'filter',
      colRuleName: 'Rule Name',
      colRulePhase: 'Phase',
      colRuleDirection: 'Direction',
      colRuleMatchers: 'Matchers',
      colRuleTargets: 'Target Paths / Params',
      emptyPayloadRules: 'No payload transformation rules configured.',
      spoolTitle: 'Diagnostics Error Wire Spool',
      spoolSubtitle: 'Inspect redacted request and response wire captures for failed upstream calls.',
      spoolDisabled: 'Diagnostics wire spool is disabled (diagnostics.enabled: false).',
      spoolEntries: 'Captured Entries',
      spoolDiskUsage: 'Disk Usage',
      spoolMode: 'Capture Mode',
      spoolModeAll: 'All requests',
      spoolModeErrors: 'Errors only (4xx/5xx)',
      spoolClearAll: 'Clear Spool',
      spoolClearConfirm: 'Clear all captured wire diagnostics from disk?',
      spoolFilterStatus: 'Status',
      spoolStatusAll: 'All statuses',
      spoolInspect: 'Inspect',
      spoolDrawerTitle: 'Redacted Wire Capture Detail',
      spoolRequestHeaders: 'Request Headers',
      spoolRequestBody: 'Request Body',
      spoolResponseHeaders: 'Response Headers',
      spoolResponseBody: 'Response Body',
      spoolTruncated: 'Body truncated to configured max_body_bytes.',
      emptySpool: 'No wire error captures stored.',
      oauthTitle: 'Consumer OAuth Pool (Opt-In)',
      oauthSubtitle: 'Optional multi-account subscription pool. Access and refresh tokens are encrypted at rest and never exposed via API.',
      oauthDisabledBadge: 'Disabled (Enterprise Official-API Mode)',
      oauthDisabledHint: 'Disabled by default for enterprise deployments. Set oauth_pool.enabled: true in gateway config to opt in.',
      oauthAddAccount: 'Add Account',
      oauthStrategy: 'Selection Strategy',
      oauthActiveAccounts: 'Active Accounts',
      oauthProviderHealth: 'Provider Health',
      colAccount: 'Account / Label',
      colProviderCol: 'Provider',
      colOauthStatus: 'Status',
      colPriority: 'Priority / Weight',
      colExpires: 'Token Expiry',
      colRefreshed: 'Last Refreshed',
      colOauthActions: 'Actions',
      actionRefreshToken: 'Refresh',
      actionEnable: 'Enable',
      actionDisable: 'Disable',
      actionRemove: 'Remove',
      removeAccountConfirm: 'Remove this OAuth account from the pool?',
      emptyOauthAccounts: 'No OAuth accounts connected yet.',
      oauthModalTitle: 'Connect OAuth Account',
      oauthFlowPkce: 'PKCE Browser Flow',
      oauthFlowDevice: 'Device Code Flow',
      oauthProviderLabel: 'Provider',
      oauthAccountLabel: 'Label (optional)',
      oauthAccountLabelPlaceholder: 'e.g. dev-sub-1',
      oauthProxyUrl: 'Proxy URL (optional)',
      oauthStartPkce: 'Generate Authorize URL',
      oauthAuthorizeStep: '1) Open the authorize URL and sign in, then 2) paste the callback URL or authorization code below.',
      oauthOpenAuthorizeUrl: 'Open Authorize URL',
      oauthCallbackLabel: 'Callback URL or Code',
      oauthCallbackPlaceholder: 'http://localhost:.../callback?code=... or raw code',
      oauthCompletePkce: 'Complete Login',
      oauthStartDevice: 'Request Device Code',
      oauthDeviceCodeLabel: 'User Verification Code',
      oauthOpenVerifyUrl: 'Open Verification Page',
      oauthPollDevice: 'Check Authorization',
      oauthPolling: 'Checking…',
      oauthPendingMsg: 'Authorization still pending — finish signing in and poll again.',
      oauthCompletedMsg: 'Account connected successfully.',
    },
  },
  footer: {
    endpointsUnit: 'endpoints',
    offline: 'standby',
  },
};

export function getTranslations(locale: Locale): TranslationStrings {
  return locale === 'en' ? en : ko;
}
