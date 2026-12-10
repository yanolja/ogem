/// <reference types="vite/client" />

interface ImportMetaEnv {
  readonly VITE_OGEM_BASE_URL?: string;
  readonly VITE_CONSOLE_ORIGINS?: string;
  readonly VITE_NEXTHUB_API_URL?: string;
  readonly VITE_SERVICE_NAME?: string;
}

interface ImportMeta {
  readonly env: ImportMetaEnv;
}
