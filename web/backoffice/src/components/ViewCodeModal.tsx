import { useEffect, useState } from 'react';
import { Check, Copy, X } from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { ChatParameters, OpenAIMessagePayload } from '../types';
import { type CodeSnippetLang, generateCodeSnippet } from '../lib/snippets';
import { HighlightedCode } from './CodeBlock';

interface ViewCodeModalProps {
  open: boolean;
  onClose: () => void;
  baseUrl: string;
  modelId: string;
  messages: OpenAIMessagePayload[];
  params: ChatParameters;
  t: TranslationStrings;
}

const TABS: Array<{ id: CodeSnippetLang; label: string }> = [
  { id: 'python', label: 'Python' },
  { id: 'typescript', label: 'TypeScript' },
  { id: 'curl', label: 'cURL' },
  { id: 'anthropic', label: 'Anthropic' },
];

export function ViewCodeModal({
  open,
  onClose,
  baseUrl,
  modelId,
  messages,
  params,
  t,
}: ViewCodeModalProps) {
  const [lang, setLang] = useState<CodeSnippetLang>('python');
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    if (!open) return;
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', handleKey);
    return () => window.removeEventListener('keydown', handleKey);
  }, [open, onClose]);

  if (!open) return null;

  const snippet = generateCodeSnippet(lang, {
    baseUrl,
    modelId,
    messages,
    params,
  });

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(snippet);
      setCopied(true);
      setTimeout(() => setCopied(false), 1600);
    } catch {
      // Clipboard unavailable
    }
  };

  return (
    <div
      className="overlay-scrim"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className="modal-dialog modal-dialog--wide"
        role="dialog"
        aria-modal="true"
        aria-labelledby="view-code-title"
      >
        <div className="modal-dialog__head">
          <div>
            <h2 id="view-code-title" className="modal-dialog__title">
              {t.viewCode.title}
            </h2>
            <p className="modal-dialog__subtitle">{t.viewCode.subtitle}</p>
          </div>
          <button
            type="button"
            className="btn btn--ghost btn--icon-sm"
            onClick={onClose}
            aria-label={t.viewCode.close}
          >
            <X size={16} strokeWidth={1.75} aria-hidden="true" />
          </button>
        </div>

        <div className="modal-dialog__body">
          <div className="graphite-code-panel">
            <div className="graphite-code-tabs">
              <div className="graphite-tabs-list" role="tablist">
                {TABS.map((tab) => (
                  <button
                    key={tab.id}
                    type="button"
                    role="tab"
                    aria-selected={lang === tab.id}
                    className={
                      lang === tab.id ? 'graphite-tab graphite-tab--active' : 'graphite-tab'
                    }
                    onClick={() => {
                      setLang(tab.id);
                      setCopied(false);
                    }}
                  >
                    {tab.label}
                  </button>
                ))}
              </div>
              <button type="button" className="code-block__copy" onClick={handleCopy}>
                {copied ? (
                  <Check size={12} strokeWidth={1.75} aria-hidden="true" />
                ) : (
                  <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
                )}
                <span>{copied ? t.viewCode.copied : t.viewCode.copy}</span>
              </button>
            </div>
            <pre className="graphite-pre">
              <HighlightedCode code={snippet} lang={lang} />
            </pre>
          </div>
        </div>

        <div className="modal-dialog__footer">
          <button type="button" className="btn" onClick={onClose}>
            {t.viewCode.close}
          </button>
        </div>
      </div>
    </div>
  );
}
