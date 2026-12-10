import cloudflare from '@cloudflare/oxlint-config';
import { defineConfig } from 'oxlint';

// Temporarily off: each fails on existing code. They get enabled one per
// commit, with fixes, or stay off with a reason beside them.
const migrationPending = {
  'typescript/no-explicit-any': 'off',
  'typescript/no-unsafe-argument': 'off',
  'typescript/no-unsafe-assignment': 'off',
  'typescript/no-unsafe-call': 'off',
  'typescript/no-unsafe-member-access': 'off',
  'typescript/no-unsafe-return': 'off',
  'typescript/no-unsafe-type-assertion': 'off',
} as const;

export default defineConfig({
  extends: [cloudflare],
  env: cloudflare.env,
  ignorePatterns: [
    ...cloudflare.ignorePatterns,
    'dist/**',
    '**/generated/**',
    '.storybook/public/**',
    'storybook-static/**',
    'playwright-report/**',
    'test-results/**',
  ],
  settings: { react: { version: '18.3.1' } },
  // `import` is a built-in Oxlint plugin name, so the ESLint one needs an alias.
  jsPlugins: [
    { name: 'import-js', specifier: 'eslint-plugin-import' },
    'eslint-plugin-storybook',
    '@tanstack/eslint-plugin-router',
  ],
  rules: {
    // Apostrophes and quotes render fine in JSX text, and tsc already rejects
    // a stray `>` or `}`.
    'react/no-unescaped-entities': 'off',
    // Omitting a key with a conditional spread is clearer than building the
    // object in statements.
    'quality/no-conditional-empty-object-spread': 'off',
    'no-console': ['error', { allow: ['warn', 'error'] }],
    'typescript/array-type': ['error', { default: 'array' }],
    // `== null` is the check for null or undefined.
    eqeqeq: ['error', 'always', { null: 'ignore' }],
    // Its fix, top-level await, holds up every module importing the file and
    // so delays app startup. It also misfires on Zod's `.catch()`.
    'unicorn/prefer-top-level-await': 'off',
    // Narrowing `Response`, `URLSearchParams`, WebAuthn responses and our own
    // error classes has no better check.
    '@nkzw/no-instanceof': 'off',
    // Log metadata, analytics properties and JSON schemas hold arbitrary JSON,
    // so `Record<string, unknown>` is already their honest type.
    'quality/no-unsafe-dictionary-type': 'off',
    // A filter then a map reads better than the single pass it asks for.
    'quality/no-array-filter-map': 'off',
    // Both only report code React Compiler would skip, and the app doesn't use
    // the compiler.
    'react/incompatible-library': 'off',
    'react/preserve-manual-memoization': 'off',
    // False positives whose safe fix removes casts tsc needs:
    // https://github.com/oxc-project/tsgolint/issues/1212,
    // https://github.com/oxc-project/tsgolint/issues/1361
    'typescript/no-unnecessary-type-assertion': 'off',
    '@tanstack/router/create-route-property-order': 'error',
    '@tanstack/router/route-param-names': 'error',
    '@tanstack/router/no-unselected-router-state': 'error',
    'import-js/no-extraneous-dependencies': [
      'error',
      {
        devDependencies: [
          'vite.config.ts',
          'playwright.config.ts',
          'vitest.config.ts',
          'oxlint.config.ts',
          'e2e/**/*.{ts,tsx}',
          '.storybook/**/*.{ts,tsx}',
          'src/**/*.test.{ts,tsx}',
          'src/**/*.stories.{ts,tsx}',
          'src/**/*.fixtures.{ts,tsx}',
        ],
      },
    ],
    ...migrationPending,
  },
  overrides: [
    {
      // The preset sets these rules in its own TypeScript override, which
      // would drop options given in the top-level rules.
      files: ['**/*.{ts,tsx}'],
      rules: {
        // These report failures through the router and the query cache, and
        // only reject when a query sets `throwOnError`.
        'typescript/no-floating-promises': [
          'error',
          {
            allowForKnownSafeCalls: [
              {
                from: 'package',
                package: '@tanstack/router-core',
                name: 'UseNavigateResult',
              },
              {
                from: 'package',
                package: '@tanstack/query-core',
                name: ['invalidateQueries', 'resetQueries', 'cancelQueries'],
              },
            ],
          },
        ],
        // React ignores what event handlers return.
        'typescript/no-misused-promises': [
          'error',
          { checksVoidReturn: { attributes: false } },
        ],
        // https://tanstack.com/router/latest/docs/eslint/eslint-plugin-router
        'typescript/only-throw-error': [
          'error',
          {
            allow: [
              {
                from: 'package',
                package: '@tanstack/router-core',
                name: 'Redirect',
              },
              {
                from: 'package',
                package: '@tanstack/router-core',
                name: 'NotFoundError',
              },
            ],
          },
        ],
      },
    },
    // eslint-plugin-storybook's recommended rules and file scopes.
    {
      files: ['**/*.stories.{ts,tsx}'],
      rules: {
        'storybook/await-interactions': 'error',
        'storybook/context-in-play-function': 'error',
        'storybook/default-exports': 'error',
        'storybook/hierarchy-separator': 'error',
        'storybook/no-redundant-story-name': 'error',
        'storybook/no-renderer-packages': 'error',
        'storybook/prefer-pascal-case': 'error',
        'storybook/story-exports': 'error',
        'storybook/use-storybook-expect': 'error',
        'storybook/use-storybook-testing-library': 'error',
        // Play functions assert on spied methods, as the preset allows in tests.
        'typescript/unbound-method': 'off',
      },
    },
    {
      // Playwright fixtures call `use()`, which isn't a React hook. Support
      // helpers aren't `*.spec.ts`, so they don't get the preset's test rules.
      files: ['e2e/**'],
      rules: {
        'react/rules-of-hooks': 'off',
        'typescript/no-explicit-any': 'off',
        'typescript/no-non-null-assertion': 'off',
        'typescript/no-unsafe-argument': 'off',
        'typescript/no-unsafe-assignment': 'off',
        'typescript/no-unsafe-member-access': 'off',
        'typescript/only-throw-error': 'off',
        'typescript/unbound-method': 'off',
      },
    },
    {
      // Tests cast fixtures and stubs, and pass invalid input with `as never`.
      files: ['**/*.test.{ts,tsx}', 'e2e/**'],
      rules: {
        'quality/no-chained-type-assertions': 'off',
        'typescript/no-unsafe-type-assertion': 'off',
      },
    },
    {
      // Tests capture a hook's latest return value from inside the render, and
      // keep helpers next to the cases that use them. The node:test runner
      // awaits the promises `test()`, `it()` and `describe()` return.
      files: ['**/*.test.{ts,tsx}'],
      rules: {
        'react/globals': 'off',
        'typescript/no-floating-promises': 'off',
        'unicorn/consistent-function-scoping': 'off',
      },
    },
    {
      files: ['.storybook/main.{js,cjs,mjs,ts}'],
      rules: { 'storybook/no-uninstalled-addons': 'error' },
    },
    {
      // shadcn components import Radix as `* as XPrimitive`; keep them close
      // to what the shadcn CLI generates.
      files: ['src/components/v1/ui/**'],
      rules: { 'import/no-namespace': 'off' },
    },
    // The preset re-enables some of these in its own file overrides.
    { files: ['**/*'], rules: migrationPending },
  ],
});
