import cloudflare from '@cloudflare/oxlint-config';
import { defineConfig } from 'oxlint';

// Temporarily off: each fails on existing code. They get enabled one per
// commit, with fixes, or stay off with a reason beside them.
const migrationPending = {
  '@nkzw/no-instanceof': 'off',
  '@nkzw/require-use-effect-arguments': 'off',
  eqeqeq: 'off',
  'import/consistent-type-specifier-style': 'off',
  'import/no-namespace': 'off',
  'no-case-declarations': 'off',
  'no-console': 'off',
  'no-promise-executor-return': 'off',
  'no-unsafe-optional-chaining': 'off',
  'no-unused-vars': 'off',
  'object-shorthand': 'off',
  'quality/no-array-filter-map': 'off',
  'quality/no-chained-type-assertions': 'off',
  'quality/no-conditional-empty-object-spread': 'off',
  'quality/no-known-value-widening': 'off',
  'quality/no-object-parameters': 'off',
  'quality/no-reflect-get': 'off',
  'quality/no-unknown-returns': 'off',
  'quality/no-unsafe-dictionary-type': 'off',
  'react/button-has-type': 'off',
  'react/globals': 'off',
  'react/immutability': 'off',
  'react/incompatible-library': 'off',
  'react/no-unescaped-entities': 'off',
  'react/preserve-manual-memoization': 'off',
  'react/purity': 'off',
  'react/refs': 'off',
  'react/rules-of-hooks': 'off',
  'react/set-state-in-effect': 'off',
  'react/static-components': 'off',
  'typescript/array-type': 'off',
  'typescript/consistent-type-imports': 'off',
  'typescript/no-empty-object-type': 'off',
  'typescript/no-explicit-any': 'off',
  'typescript/no-floating-promises': 'off',
  'typescript/no-import-type-side-effects': 'off',
  'typescript/no-misused-promises': 'off',
  'typescript/no-non-null-assertion': 'off',
  'typescript/no-unnecessary-type-assertion': 'off',
  'typescript/no-unsafe-argument': 'off',
  'typescript/no-unsafe-assignment': 'off',
  'typescript/no-unsafe-call': 'off',
  'typescript/no-unsafe-member-access': 'off',
  'typescript/no-unsafe-return': 'off',
  'typescript/no-unsafe-type-assertion': 'off',
  'typescript/only-throw-error': 'off',
  'typescript/unbound-method': 'off',
  'typescript/use-unknown-in-catch-callback-variable': 'off',
  'unicorn/catch-error-name': 'off',
  'unicorn/consistent-function-scoping': 'off',
  'unicorn/no-array-fill-with-reference-type': 'off',
  'unicorn/numeric-separators-style': 'off',
  'unicorn/prefer-array-some': 'off',
  'unicorn/prefer-at': 'off',
  'unicorn/prefer-native-coercion-functions': 'off',
  'unicorn/prefer-number-properties': 'off',
  'unicorn/prefer-string-raw': 'off',
  'unicorn/prefer-string-replace-all': 'off',
  'unicorn/prefer-top-level-await': 'off',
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
  ],
  options: {
    // The existing disable comments name ESLint rules, some of which now
    // report under another name or not at all. Re-enabled with the cleanup.
    reportUnusedDisableDirectives: 'off',
  },
  rules: {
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
      },
    },
    {
      files: ['.storybook/main.{js,cjs,mjs,ts}'],
      rules: { 'storybook/no-uninstalled-addons': 'error' },
    },
    // The preset re-enables some of these in its own file overrides.
    { files: ['**/*'], rules: migrationPending },
  ],
});
