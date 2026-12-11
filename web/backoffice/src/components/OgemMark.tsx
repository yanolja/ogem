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
