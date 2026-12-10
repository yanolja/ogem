import type { Locale } from './types';

export interface TranslationStrings {
  nav: {
    chat: string;
    models: string;
    providers: string;
    activity: string;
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
    sessionNotice: '키는 현재 브라우저 탭의 sessionStorage에만 임시 보관되며 NEXT Hub 콘솔 내부에서는 자동으로 비활성화됩니다.',
    save: '연결 적용',
    disconnect: '연결 해제',
    cancel: '취소',
    bannerText: '독립 실행 모드입니다. 게이트웨이 주소와 API 키를 연결하세요.',
    bannerAction: '게이트웨이 연결',
    iframeConnecting: 'NEXT Hub 콘솔 컨텍스트를 불러오는 중…',
    iframeErrorTitle: 'NEXT Hub 인증 컨텍스트 초기화에 실패했습니다',
    retry: '다시 시도',
    openInConsole: 'NEXT Hub 콘솔에서 열기 (SSO)',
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
    budgetExceeded: '활성 NEXT Hub 프로젝트의 월 예산 한도에 도달했습니다 (HTTP 402). 프로젝트 예산을 증액한 뒤 다시 시도해 주세요.',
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
    bandDesc: 'NEXT Hub 게이트웨이 또는 직접 런타임 주소를 선택해 바로 실행 가능한 코드를 복사하세요.',
    endpointModeGateway: 'NEXT Hub 게이트웨이',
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
    endpointsDescGateway: 'NEXT Hub 게이트웨이로는 이 서비스에 등록된 오퍼레이션만 부를 수 있습니다.',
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
    sessionNotice: 'Credentials are kept only in this tab’s sessionStorage and are never used inside NEXT Hub Console.',
    save: 'Apply Connection',
    disconnect: 'Disconnect',
    cancel: 'Cancel',
    bannerText: 'Running in standalone mode. Connect an Ogem base URL and API key.',
    bannerAction: 'Connect Gateway',
    iframeConnecting: 'Waiting for NEXT Hub Console context…',
    iframeErrorTitle: 'Failed to initialize NEXT Hub backoffice context',
    retry: 'Retry',
    openInConsole: 'Open in NEXT Hub Console (SSO)',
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
    budgetExceeded: 'Monthly budget limit reached for the active NEXT Hub project (HTTP 402). Request a budget increase to continue.',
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
    bandDesc: 'Switch between NEXT Hub Gateway and direct runtime endpoints to copy syntax-highlighted snippets.',
    endpointModeGateway: 'NEXT Hub Gateway',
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
    endpointsDescGateway: 'Through the NEXT Hub gateway, only the operations registered for this service answer.',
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
  footer: {
    endpointsUnit: 'endpoints',
    offline: 'standby',
  },
};

export function getTranslations(locale: Locale): TranslationStrings {
  return locale === 'en' ? en : ko;
}
