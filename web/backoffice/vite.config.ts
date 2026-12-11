import { readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { brotliCompressSync, constants as zlibConstants, gzipSync } from 'node:zlib';
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';

// The host console integration (src/integration/types.ts). Ogem builds the
// standalone one; a distribution sets OGEM_UI_INTEGRATION to its own module.
const hostIntegration =
  process.env.OGEM_UI_INTEGRATION ||
  fileURLToPath(new URL('./src/integration/standalone.ts', import.meta.url));

const COMPRESSIBLE_EXTENSIONS = new Set(['.js', '.css', '.html', '.svg']);
const MIN_COMPRESS_BYTES = 1024;

function precompressAssetsPlugin(): Plugin {
  let outDir = 'dist';

  function walkAndCompress(dir: string): void {
    for (const entry of readdirSync(dir, { withFileTypes: true })) {
      const fullPath = join(dir, entry.name);
      if (entry.isDirectory()) {
        walkAndCompress(fullPath);
        continue;
      }
      if (!entry.isFile() || !COMPRESSIBLE_EXTENSIONS.has(extname(entry.name).toLowerCase())) {
        continue;
      }
      const size = statSync(fullPath).size;
      if (size <= MIN_COMPRESS_BYTES) {
        continue;
      }
      const raw = readFileSync(fullPath);
      const br = brotliCompressSync(raw, {
        params: {
          [zlibConstants.BROTLI_PARAM_MODE]: zlibConstants.BROTLI_MODE_TEXT,
          [zlibConstants.BROTLI_PARAM_QUALITY]: 11,
          [zlibConstants.BROTLI_PARAM_SIZE_HINT]: raw.length,
        },
      });
      if (br.length < raw.length) {
        writeFileSync(`${fullPath}.br`, br);
      }
      const gz = gzipSync(raw, { level: 9 });
      if (gz.length < raw.length) {
        writeFileSync(`${fullPath}.gz`, gz);
      }
    }
  }

  return {
    name: 'precompress-assets',
    apply: 'build',
    configResolved(config) {
      outDir = resolve(config.root, config.build.outDir);
    },
    closeBundle() {
      walkAndCompress(outDir);
    },
  };
}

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
    precompressAssetsPlugin(),
  ],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    target: 'es2022',
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (/[\\/]node_modules[\\/](react|react-dom|scheduler)[\\/]/.test(id)) {
            return 'vendor-react';
          }
          if (/[\\/]node_modules[\\/]lucide-react[\\/]/.test(id)) {
            return 'vendor-icons';
          }
          return undefined;
        },
      },
    },
  },
});
