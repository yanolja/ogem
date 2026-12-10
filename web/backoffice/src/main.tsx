import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { applyThemeToDocument, resolveInitialTheme } from './lib/theme';
import './styles/tokens.css';
import './styles/base.css';
import './styles/app.css';
import { App } from './App';

applyThemeToDocument(resolveInitialTheme());

const rootEl = document.getElementById('root');
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}
