import type { TranslationStrings } from '../i18n';
import type { Locale } from '../types';

interface FooterProps {
  baseUrl: string;
  endpointCount: number | null;
  locale: Locale;
  onChangeLocale: (locale: Locale) => void;
  t: TranslationStrings;
}

export function Footer({ baseUrl, endpointCount, locale, onChangeLocale, t }: FooterProps) {
  return (
    <footer className="app-footer">
      <div className="app-footer__inner">
        <div className="app-footer__group">
          <span className="app-footer__wordmark">ogem</span>
          <span className="app-footer__sep" aria-hidden="true">
            ·
          </span>
          <span className="app-footer__url" title={baseUrl}>
            {baseUrl}
          </span>
          <span className="app-footer__sep" aria-hidden="true">
            ·
          </span>
          <span className="tabular">
            {endpointCount !== null
              ? `${endpointCount} ${t.footer.endpointsUnit}`
              : t.footer.offline}
          </span>
        </div>

        <div className="app-footer__group">
          <button
            type="button"
            className="app-footer__lang-btn"
            onClick={() => onChangeLocale(locale === 'ko' ? 'en' : 'ko')}
          >
            {locale === 'ko' ? 'KO / EN' : 'EN / KO'}
          </button>
        </div>
      </div>
    </footer>
  );
}
