import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// The host console integration (src/integration/types.ts). Ogem builds the
// standalone one; a distribution sets OGEM_UI_INTEGRATION to its own module.
const hostIntegration =
  process.env.OGEM_UI_INTEGRATION ||
  fileURLToPath(new URL('./src/integration/standalone.ts', import.meta.url));

export default defineConfig({
  base: './',
  resolve: {
    alias: { '@host': hostIntegration },
  },
  plugins: [
    react({
      babel: {
        plugins: [['babel-plugin-react-compiler', {}]],
      },
    }),
  ],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    target: 'es2022',
  },
});
