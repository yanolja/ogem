import { useState } from 'react';
import { Check, Copy } from 'lucide-react';
import { tokenizeCode } from '../lib/highlight';

interface CodeBlockProps {
  code: string;
  lang: string;
  copyLabel: string;
  copiedLabel: string;
  hideHeader?: boolean;
  className?: string;
}

export function HighlightedCode({ code, lang }: { code: string; lang: string }) {
  const tokens = tokenizeCode(code, lang);
  return (
    <code>
      {tokens.map((tok, idx) =>
        tok.kind === 'plain' ? (
          <span key={idx}>{tok.value}</span>
        ) : (
          <span key={idx} className={`tok-${tok.kind}`}>
            {tok.value}
          </span>
        ),
      )}
    </code>
  );
}

export function CodeBlock({
  code,
  lang,
  copyLabel,
  copiedLabel,
  hideHeader = false,
  className,
}: CodeBlockProps) {
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
      setTimeout(() => setCopied(false), 1600);
    } catch {
      // Clipboard unavailable
    }
  };

  return (
    <div className={className ? `code-block ${className}` : 'code-block'}>
      {!hideHeader && (
        <div className="code-block__bar">
          <span className="code-block__lang">{lang || 'text'}</span>
          <button type="button" className="code-block__copy" onClick={handleCopy}>
            {copied ? (
              <Check size={12} strokeWidth={1.75} aria-hidden="true" />
            ) : (
              <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
            )}
            <span>{copied ? copiedLabel : copyLabel}</span>
          </button>
        </div>
      )}
      <pre className="code-block__pre">
        <HighlightedCode code={code} lang={lang} />
      </pre>
    </div>
  );
}
