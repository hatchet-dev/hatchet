/// <reference types="vite/client" />
interface ImportMetaEnv {
  readonly VITE_SENTRY_DSN: string | undefined;
  readonly VITE_PUBLIC_POSTHOG_KEY: string | undefined;
  readonly VITE_PUBLIC_POSTHOG_HOST: string | undefined;
}

interface ImportMeta {
  readonly env: ImportMetaEnv;
}
