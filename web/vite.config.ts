import { themeFirstPaint } from '@kenn-io/kit-ui/vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { globSync, readdirSync, readFileSync } from 'node:fs';
import { basename, join } from 'node:path';
import pdfjs from 'pdfjs-dist/package.json';
import { defineConfig } from 'vitest/config';
import { themeOptions } from './src/lib/theme/options';

// These files need a fresh module cache. A module mock cannot replace a module
// that an earlier file loaded, and a helper that registers its own hooks
// registers them only when it is first loaded. CronField.svelte keeps the first
// time zone list it reads, so a file that fakes the list must not share it.
const needsOwnModules = /\bvi\.(mock|doMock|resetModules)\(|\bvi\.spyOn\(Intl, 'supportedValuesOf'\)/;
const registersHooks = /^\s*(before|after)(Each|All)\(/m;
const read = (file: string) => readFileSync(file, 'utf8');
const hookHelpers = globSync('src/**/*.test-support.ts')
  .filter((file) => registersHooks.test(read(file)))
  .map((file) => `/${basename(file, '.ts')}'`);
const isolatedTests = globSync('src/**/*.test.ts')
  .filter((file) => {
    const source = read(file);
    return needsOwnModules.test(source) || hookHelpers.some((helper) => source.replaceAll('"', "'").includes(helper));
  })
  .map((file) => file.replaceAll('\\', '/'));

// Watch mode does not sort edited or new files again, so there every file keeps
// its own environment.
const watching = !process.argv.includes('run') || process.argv.some((arg) => /^(-w|--watch)/.test(arg));

export default defineConfig({
  plugins: [
    svelte(),
    themeFirstPaint(themeOptions),
    {
      name: 'pdfjs-resources',
      generateBundle(_, bundle) {
        // PDF.js constructs these URLs at runtime, so Vite can't infer them for the release manifest.
        const entry = Object.values(bundle).find((chunk) => chunk.type === 'chunk' && chunk.isEntry);
        if (!entry || entry.type !== 'chunk' || !entry.viteMetadata) throw new Error('Missing web entry');
        for (const folder of ['cmaps', 'standard_fonts', 'wasm']) {
          const directory = join('node_modules/pdfjs-dist', folder);
          for (const name of readdirSync(directory)) {
            const fileName = `pdfjs/${pdfjs.version}/${folder}/${name}`;
            this.emitFile({ type: 'asset', fileName, source: readFileSync(join(directory, name)) });
            entry.viteMetadata.importedAssets.add(fileName);
          }
        }
      }
    }
  ],
  define: {
    // For browsers that cannot list time zones: the list of the runtime that
    // built the app.
    __BUILD_TIME_ZONES__: JSON.stringify(Intl.supportedValuesOf('timeZone'))
  },
  build: {
    manifest: true
  },
  preview: {
    headers: {
      // Mirrors shellCSP in internal/web/handler.go so Playwright runs
      // exercise the same policy intersection the daemon enforces on
      // sandboxed srcdoc mail frames. Keep the two in sync.
      'Content-Security-Policy':
        "default-src 'self'; img-src 'self' data: blob: https: http:; media-src 'self' blob:; script-src 'self'; style-src 'self'; style-src-attr 'unsafe-inline'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
    }
  },
  resolve: {
    conditions: ['browser']
  },
  ssr: {
    // kit-ui publishes Svelte source. Keep it and its icon components inside
    // Vite's transform pipeline when Vitest runs in its server environment.
    noExternal: ['@kenn-io/kit-ui', '@lucide/svelte']
  },
  test: {
    environment: 'jsdom',
    // A file that resets modules loads kit-ui again, which is slow on a busy machine.
    testTimeout: 15_000,
    // Loading jsdom and the components again for each file took most of the run.
    projects: [
      { extends: true, test: { name: 'shared', isolate: watching, include: ['src/**/*.test.ts'], exclude: isolatedTests } },
      { extends: true, test: { name: 'isolated', include: isolatedTests } }
    ],
    setupFiles: ['./src/test/setup.ts'],
    exclude: ['tests/**', 'node_modules/**', 'dist/**'],
    // In GitHub Actions, retry a failed test twice and record every result in
    // a JSON report that CI uploads, so a test that passed on retry stays
    // visible as flaky. The tree reporter lists each test under its file.
    // Naming reporters drops Vitest's automatic github-actions annotations, so
    // keep them explicitly.
    ...(process.env.GITHUB_ACTIONS === 'true' && {
      retry: 2,
      reporters: ['tree', 'github-actions', ['json', { outputFile: 'test-results/vitest/unit.json' }]]
    })
  }
});
