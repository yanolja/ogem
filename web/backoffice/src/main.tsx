import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { loadLocale } from './i18n';
import { detectBrowserLocale } from './lib/host';
import { applyThemeToDocument, resolveInitialTheme } from './lib/theme';
import './styles/tokens.css';
import './styles/base.css';
import './styles/app.css';
import { App } from './App';

applyThemeToDocument(resolveInitialTheme());
// Start fetching only the active locale chunk immediately in parallel with app boot.
void loadLocale(detectBrowserLocale());

const rootEl = document.getElementById('root');
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}
