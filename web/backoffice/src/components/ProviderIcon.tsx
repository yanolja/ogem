import { canonicalizeProvider } from '../lib/providers';

interface ProviderIconProps {
  provider: string;
  size?: number;
  monochrome?: boolean;
  className?: string;
}

export function OgemMark({ size = 20, className }: { size?: number; className?: string }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      aria-hidden="true"
      className={className ? `ogem-mark ${className}` : 'ogem-mark'}
    >
      <path
        d="M12 2.75L20.25 7.5V16.5L12 21.25L3.75 16.5V7.5L12 2.75Z"
        stroke="currentColor"
        strokeWidth="1.9"
        strokeLinejoin="round"
      />
      <path
        d="M12 7.25L16.25 9.75V14.25L12 16.75L7.75 14.25V9.75L12 7.25Z"
        fill="currentColor"
      />
      <path
        d="M12 2.75V7.25M20.25 7.5L16.25 9.75M20.25 16.5L16.25 14.25M12 21.25V16.75M3.75 16.5L7.75 14.25M3.75 7.5L7.75 9.75"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

export function ProviderIcon({
  provider,
  size = 16,
  monochrome = false,
  className,
}: ProviderIconProps) {
  const canonical = canonicalizeProvider(provider);
  const cls = [
    'provider-icon',
    monochrome ? 'provider-icon--mono' : `provider-icon--${canonical}`,
    className || '',
  ]
    .filter(Boolean)
    .join(' ');

  switch (canonical) {
    case 'openai':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M12 3.2c1.9 0 3.55 1.08 4.35 2.66a4.85 4.85 0 0 1 3.7 4.71c0 1.48-.67 2.81-1.72 3.7a4.85 4.85 0 0 1-2.55 6.08 4.84 4.84 0 0 1-3.78-.12 4.85 4.85 0 0 1-4.35-2.66 4.85 4.85 0 0 1-3.7-4.71c0-1.48.67-2.81 1.72-3.7a4.85 4.85 0 0 1 2.55-6.08c1.25-.44 2.62-.34 3.78.12Z"
            stroke="currentColor"
            strokeWidth="1.7"
            strokeLinejoin="round"
          />
          <polygon
            points="12,8.3 15.2,10.15 15.2,13.85 12,15.7 8.8,13.85 8.8,10.15"
            stroke="currentColor"
            strokeWidth="1.65"
            strokeLinejoin="round"
          />
          <path
            d="M12 8.3V4.4M15.2 10.15l3.3-1.9M15.2 13.85l3.3 1.9M12 15.7v3.9M8.8 13.85l-3.3 1.9M8.8 10.15l-3.3-1.9"
            stroke="currentColor"
            strokeWidth="1.5"
            strokeLinecap="round"
          />
        </svg>
      );

    case 'anthropic':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M4.2 19L9.8 5h2.55l5.6 14h-2.55l-1.2-3.25H7.95L6.75 19H4.2Zm4.6-5.35h4.55L11.08 7.55 8.8 13.65Z"
            fill="currentColor"
          />
          <path d="M14.3 5h2.45l5.05 14h-2.45L14.3 5Z" fill="currentColor" opacity="0.72" />
        </svg>
      );

    case 'google':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M12 2.5C13.15 7.9 16.1 10.85 21.5 12C16.1 13.15 13.15 16.1 12 21.5C10.85 16.1 7.9 13.15 2.5 12C7.9 10.85 10.85 7.9 12 2.5Z"
            fill="currentColor"
          />
        </svg>
      );

    case 'openrouter':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M3.5 12h4.2c1.8 0 2.9-.7 4.2-2.6l1.3-1.9c1-1.4 2.1-2 3.8-2h3"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
          <path
            d="M3.5 12h4.2c1.8 0 2.9.7 4.2 2.6l1.3 1.9c1 1.4 2.1 2 3.8 2h3"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
          <path
            d="M17.5 3l3 2.5-3 2.5M17.5 16l3 2.5-3 2.5"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      );

    case 'xai':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M4.5 19.5L11.4 10.2L4.9 4.5H8.5L13.15 8.7L17.4 4.5H20L14.55 10.2L20.1 19.5H16.6L12.75 12.9L7.6 19.5H4.5Z"
            fill="currentColor"
          />
        </svg>
      );

    case 'mistral':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <rect x="3" y="4.5" width="3.6" height="3.2" fill="currentColor" />
          <rect x="17.4" y="4.5" width="3.6" height="3.2" fill="currentColor" />
          <rect x="3" y="7.7" width="7.2" height="3.2" fill="currentColor" />
          <rect x="13.8" y="7.7" width="7.2" height="3.2" fill="currentColor" />
          <rect x="3" y="10.9" width="18" height="3.2" fill="currentColor" opacity="0.88" />
          <rect x="3" y="14.1" width="3.6" height="5.2" fill="currentColor" />
          <rect x="10.2" y="14.1" width="3.6" height="3.2" fill="currentColor" opacity="0.72" />
          <rect x="17.4" y="14.1" width="3.6" height="5.2" fill="currentColor" />
        </svg>
      );

    case 'meta':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M7.2 7.5c-2.6 0-4.45 2.4-4.45 5.1 0 2.25 1.35 3.9 3.35 3.9 1.85 0 3.25-1.35 4.8-4.1l1.1-1.95c1.55-2.75 2.95-4.1 4.8-4.1 2 0 3.45 1.65 3.45 3.9 0 2.7-1.85 5.1-4.45 5.1-1.85 0-3.25-1.35-4.7-3.95l-1.2-2.1C8.6 7.95 7.9 7.5 7.2 7.5Z"
            stroke="currentColor"
            strokeWidth="2.1"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      );

    case 'deepseek':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M3.5 14.5c2.2-5.4 6.7-8.5 12-8.5 1.8 0 3.3.4 4.5 1.1-1.6 1.2-2.2 2.8-1.9 4.5.3 1.7 1.4 2.7 2.4 3.4-2.1 2.2-5.3 3.5-8.9 3.5-3.4 0-6.2-1.4-8.1-4Z"
            stroke="currentColor"
            strokeWidth="1.85"
            strokeLinejoin="round"
          />
          <circle cx="13.5" cy="11.5" r="1.4" fill="currentColor" />
          <path d="M7.5 15.2c1.8.8 4.4.8 6.4-.2" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      );

    case 'groq':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M15.8 5.2A7.5 7.5 0 1 0 19.5 12h-7.2v2.4h4.5a4.9 4.9 0 1 1-1.4-6.9"
            stroke="currentColor"
            strokeWidth="2.2"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      );

    case 'cohere':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <rect x="4" y="4.5" width="13.5" height="6.8" rx="3.4" fill="currentColor" />
          <rect x="6.5" y="12.7" width="13.5" height="6.8" rx="3.4" fill="currentColor" opacity="0.65" />
        </svg>
      );

    case 'bedrock':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M12 3L20 7.4L12 11.8L4 7.4L12 3Z"
            stroke="currentColor"
            strokeWidth="1.85"
            strokeLinejoin="round"
          />
          <path
            d="M4 12L12 16.4L20 12"
            stroke="currentColor"
            strokeWidth="1.85"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
          <path
            d="M4 16.5L12 20.9L20 16.5"
            stroke="currentColor"
            strokeWidth="1.85"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      );

    case 'qwen':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <polygon
            points="12,3 19.8,7.5 19.8,16.5 12,21 4.2,16.5 4.2,7.5"
            stroke="currentColor"
            strokeWidth="1.85"
            strokeLinejoin="round"
          />
          <circle cx="12" cy="12" r="3.4" stroke="currentColor" strokeWidth="1.85" />
          <path d="M14.5 14.5L18.5 18.5" stroke="currentColor" strokeWidth="1.85" strokeLinecap="round" />
        </svg>
      );

    case 'perplexity':
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M12 3V21M5.5 6.5L12 11.5L18.5 6.5M5.5 17.5L12 12.5L18.5 17.5M5.5 6.5V17.5M18.5 6.5V17.5"
            stroke="currentColor"
            strokeWidth="1.75"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      );

    default:
      return (
        <svg width={size} height={size} viewBox="0 0 24 24" fill="none" aria-hidden="true" className={cls}>
          <path
            d="M12 3.25L19.6 7.62V16.38L12 20.75L4.4 16.38V7.62L12 3.25Z"
            stroke="currentColor"
            strokeWidth="1.8"
            strokeLinejoin="round"
          />
          <circle cx="12" cy="12" r="2.6" fill="currentColor" />
        </svg>
      );
  }
}
