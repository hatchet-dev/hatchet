import {
  buildRedirectFrontendHref,
  domainRedirectSkipStorageKey,
  parseRedirectFrontendOrigin,
} from './redirect-frontend-host';
import assert from 'node:assert/strict';
import { test } from 'node:test';

test('parseRedirectFrontendOrigin accepts full URL', () => {
  const u = parseRedirectFrontendOrigin('https://cloud.hatchet.run');
  assert.ok(u);
  assert.equal(u.origin, 'https://cloud.hatchet.run');
});

test('parseRedirectFrontendOrigin defaults host-only to https', () => {
  const u = parseRedirectFrontendOrigin('cloud.hatchet.run');
  assert.ok(u);
  assert.equal(u.origin, 'https://cloud.hatchet.run');
});

test('parseRedirectFrontendOrigin returns null for empty', () => {
  assert.equal(parseRedirectFrontendOrigin(''), null);
  assert.equal(parseRedirectFrontendOrigin('   '), null);
});

test('buildRedirectFrontendHref preserves path query and hash', () => {
  const origin = parseRedirectFrontendOrigin('https://cloud.hatchet.run');
  assert.ok(origin);
  const loc = { pathname: '/t/foo/runs', search: '?q=1', hash: '#a' };
  const expected = 'https://cloud.hatchet.run/t/foo/runs?q=1#a';
  assert.equal(buildRedirectFrontendHref(origin, loc, null), expected);
  assert.equal(buildRedirectFrontendHref(origin, loc, '/other'), expected);
});

test('buildRedirectFrontendHref uses the saved target on auth pages', () => {
  const origin = parseRedirectFrontendOrigin('https://cloud.hatchet.run');
  assert.ok(origin);
  const loc = { pathname: '/auth/login', search: '', hash: '' };

  assert.equal(
    buildRedirectFrontendHref(origin, loc, '/cli/authorize?port=4567&state=s'),
    'https://cloud.hatchet.run/cli/authorize?port=4567&state=s',
  );
  assert.equal(
    buildRedirectFrontendHref(origin, loc, null),
    'https://cloud.hatchet.run/auth/login',
  );
});

test('buildRedirectFrontendHref never leaves the target origin', () => {
  const origin = parseRedirectFrontendOrigin('https://cloud.hatchet.run');
  assert.ok(origin);
  const loc = { pathname: '/auth/login', search: '', hash: '' };

  for (const saved of ['//evil.example/x', 'https://evil.example/x']) {
    const href = buildRedirectFrontendHref(origin, loc, saved);
    assert.equal(new URL(href).origin, origin.origin);
  }
});

test('domainRedirectSkipStorageKey is stable per origin', () => {
  assert.equal(
    domainRedirectSkipStorageKey('https://cloud.hatchet.run'),
    'hatchet:domain-redirect-skip:https://cloud.hatchet.run',
  );
});
