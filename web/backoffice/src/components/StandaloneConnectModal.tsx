import { useEffect, useState } from 'react';
import { ExternalLink, ShieldCheck, X } from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { StandaloneConfig } from '../types';
import { CONSOLE_URL, DEFAULT_OGEM_BASE_URL } from '../lib/nexthub';

interface StandaloneConnectModalProps {
  open: boolean;
  config: StandaloneConfig;
  t: TranslationStrings;
  onSave: (config: StandaloneConfig) => void;
  onDisconnect: () => void;
  onClose: () => void;
}

export function StandaloneConnectModal({
  open,
  config,
  t,
  onSave,
  onDisconnect,
  onClose,
}: StandaloneConnectModalProps) {
  const [baseUrl, setBaseUrl] = useState(config.baseUrl || DEFAULT_OGEM_BASE_URL);
  const [apiKey, setApiKey] = useState(config.apiKey || '');

  useEffect(() => {
    if (!open) return;
    setBaseUrl(config.baseUrl || DEFAULT_OGEM_BASE_URL);
    setApiKey(config.apiKey || '');
  }, [open, config.baseUrl, config.apiKey]);

  useEffect(() => {
    if (!open) return;
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', handleKey);
    return () => window.removeEventListener('keydown', handleKey);
  }, [open, onClose]);

  if (!open) return null;

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    onSave({
      baseUrl: baseUrl.trim() || DEFAULT_OGEM_BASE_URL,
      apiKey: apiKey.trim(),
    });
    onClose();
  };

  return (
    <div
      className="overlay-scrim"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className="modal-dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby="connect-modal-title"
      >
        <div className="modal-dialog__head">
          <div>
            <h2 id="connect-modal-title" className="modal-dialog__title">
              {t.connect.title}
            </h2>
            <p className="modal-dialog__subtitle">{t.connect.subtitle}</p>
          </div>
          <button
            type="button"
            className="btn btn--ghost btn--icon-sm"
            onClick={onClose}
            aria-label={t.connect.cancel}
          >
            <X size={16} strokeWidth={1.75} aria-hidden="true" />
          </button>
        </div>

        <form onSubmit={handleSubmit}>
          <div className="modal-dialog__body">
            {CONSOLE_URL && (
              <div className="msg-block--user">
                <div className="switch-row">
                  <span className="params-hint">{t.connect.openInConsoleHint}</span>
                  <a
                    href={CONSOLE_URL}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="btn btn--sm btn--primary"
                  >
                    <ExternalLink size={13} strokeWidth={1.75} aria-hidden="true" />
                    <span>{t.connect.openInConsole}</span>
                  </a>
                </div>
              </div>
            )}

            <div className="params-group">
              <label htmlFor="standalone-base-url" className="params-label">
                {t.connect.baseUrlLabel}
              </label>
              <input
                id="standalone-base-url"
                type="url"
                className="input mono"
                value={baseUrl}
                onChange={(e) => setBaseUrl(e.target.value)}
                placeholder={t.connect.baseUrlPlaceholder}
                required
              />
            </div>

            <div className="params-group">
              <label htmlFor="standalone-api-key" className="params-label">
                {t.connect.apiKeyLabel}
              </label>
              <input
                id="standalone-api-key"
                type="password"
                className="input mono"
                value={apiKey}
                onChange={(e) => setApiKey(e.target.value)}
                placeholder={t.connect.apiKeyPlaceholder}
                autoComplete="off"
              />
            </div>

            <div className="connect-strip__msg">
              <ShieldCheck size={15} strokeWidth={1.75} aria-hidden="true" />
              <span className="params-hint">{t.connect.sessionNotice}</span>
            </div>
          </div>

          <div className="modal-dialog__footer">
            {config.apiKey && (
              <button
                type="button"
                className="btn btn--danger"
                onClick={() => {
                  onDisconnect();
                  onClose();
                }}
              >
                {t.connect.disconnect}
              </button>
            )}
            <button type="button" className="btn" onClick={onClose}>
              {t.connect.cancel}
            </button>
            <button type="submit" className="btn btn--primary">
              {t.connect.save}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
