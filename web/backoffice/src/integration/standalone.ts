import type { HostIntegration } from './types';

// Ogem on its own: never embedded, no host console, no gateway in front.
const standalone: HostIntegration = {
  name: '',
  isEmbedded: () => false,
  init: async () => ({
    mode: 'standalone',
    ready: true,
    projectId: null,
    userId: null,
    projectRoles: [],
    locale: typeof navigator !== 'undefined' && (navigator.language || '').toLowerCase().startsWith('en') ? 'en' : 'ko',
    initError: null,
  }),
  authHeaders: async () => ({}),
  embeddedChatUrl: () => null,
  gateway: null,
  consoleUrl: '',
};

export default standalone;
