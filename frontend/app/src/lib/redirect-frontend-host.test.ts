import {
  buildRedirectFrontendHref,
  domainRedirectSkipStorageKey,
  enrollmentDashboardUrl,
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
  const href = buildRedirectFrontendHref(origin, {
    pathname: '/t/foo/runs',
    search: '?q=1',
    hash: '#a',
  });
  assert.equal(href, 'https://cloud.hatchet.run/t/foo/runs?q=1#a');
});

test('domainRedirectSkipStorageKey is stable per origin', () => {
  assert.equal(
    domainRedirectSkipStorageKey('https://cloud.hatchet.run'),
    'hatchet:domain-redirect-skip:https://cloud.hatchet.run',
  );
});

const dashboard = 'https://dashboard.example';
const tenant = '/tenants/33333333-3333-4333-8333-333333333333';

test('bound dashboards preserve tenant bookmarks without forwarding local URL state', () => {
  const loc = new URL(
    `https://local.test/oss${tenant}/runs/123?token=secret#private`,
  );
  assert.equal(
    enrollmentDashboardUrl(dashboard, loc, '/oss')?.href,
    `${dashboard}${tenant}/runs/123`,
  );
});

test('signed-out, setup and non-tenant paths land at the imported dashboard root', () => {
  for (const path of [
    '/auth/magic-link?token=secret',
    '/auth/login',
    '/cloud-enrollment',
    `${tenant}/settings/cloud-enrollment`,
    '//other.example',
  ]) {
    const loc = new URL('https://local.test' + path);
    assert.equal(enrollmentDashboardUrl(dashboard, loc)?.href, `${dashboard}/`);
  }
});

test('enrollment rejects self redirects and non-origin destinations', () => {
  const loc = new URL('https://local.test/auth/login');
  for (const raw of [
    loc.origin,
    'http://cloud.test',
    'https://*.example',
    'https://user@dashboard.example',
    dashboard + '/path',
    'not a URL',
  ]) {
    assert.equal(enrollmentDashboardUrl(raw, loc), null);
  }
});
