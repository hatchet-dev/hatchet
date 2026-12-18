import {
  cancelEnrollment,
  checkBrowserAccess,
  createEnrollment,
  getEnrollment,
  getInstallation,
  reissueEnrollment,
} from './api';
import {
  apiOrigin,
  cloudSetupUrl,
  enrollmentSchema,
  enrollmentSearch,
  fingerprint,
  setupDefaults,
} from './enrollment';
import api, { controlPlaneApi, controlPlaneMetaQuery } from '@/lib/api/api';
import queryClient from '@/query-client';
import assert from 'node:assert/strict';
import { afterEach, test } from 'node:test';

const publicKey = '__79_Pv6-fj39vX08_Lx8O_u7ezr6uno5-bl5OPi4eA';
const organization = '11111111-1111-4111-8111-111111111111';
const shard = '22222222-2222-4222-8222-222222222222';
const tenant = '33333333-3333-4333-8333-333333333333';
const apiUrl = 'https://api.example:8443';
const input = {
  publicKey,
  apiUrl,
  grpcHostPort: 'grpc.example:443',
  shardName: 'private-cluster',
};

afterEach(() => queryClient.clear());

test('key-only OSS links still work and Cloud fingerprints the raw bytes', async () => {
  assert.equal(
    cloudSetupUrl(publicKey),
    `https://cloud.hatchet.run/cloud-enrollment?publicKey=${publicKey}`,
  );
  assert.equal(await fingerprint(publicKey), '1865c00831e73f7e');
  for (const bad of [
    publicKey.slice(1),
    `${publicKey}=`,
    `${publicKey.slice(0, -1)}B`,
    `${publicKey}&next=other`,
  ]) {
    assert.throws(() => cloudSetupUrl(bad));
    assert.equal(
      enrollmentSearch.parse({ publicKey: bad }).publicKey,
      undefined,
    );
  }
  assert.deepEqual(
    enrollmentSearch.parse({ organization, shard, token: 'unused' }),
    { organization, shard },
  );
});

test('OSS passes only validated SDK destinations in the fragment, not the request URL', () => {
  const installation = { ...input, token: 'unused' };
  const url = new URL(cloudSetupUrl(publicKey, installation));
  assert.equal(url.search, `?publicKey=${publicKey}`);
  assert.equal(url.hash.includes('unused'), false);
  assert.deepEqual(setupDefaults(url.hash), {
    apiUrl,
    grpcHostPort: input.grpcHostPort,
  });
  assert.deepEqual(setupDefaults(url.hash.slice(1)), setupDefaults(url.hash));
  assert.deepEqual(setupDefaults(''), {});
});

test('malformed or missing hints leave the matching field empty without losing valid defaults', () => {
  const url = new URL(
    cloudSetupUrl(publicKey, {
      apiUrl: 'https://user:password@api.example',
      grpcHostPort: '[fd00::1]:7070',
    }),
  );
  assert.equal(url.href.includes('password'), false);
  assert.deepEqual(setupDefaults(url.hash), { grpcHostPort: '[fd00::1]:7070' });
  const tampered = setupDefaults(
    '#apiUrl=https://api.example/&grpcHostPort=bad:99999&token=unused',
  );
  assert.equal(tampered.apiUrl, 'https://api.example');
  assert.equal(tampered.grpcHostPort, undefined);
  assert.equal('token' in tampered, false);
});

test('approval requires a nonblank shard name of at most 128 characters after trimming', () => {
  for (const shardName of [undefined, '', ' \t ', 'x'.repeat(129)]) {
    assert.equal(
      enrollmentSchema.safeParse({ ...input, shardName }).success,
      false,
    );
  }
  const name = 'x'.repeat(128);
  assert.equal(
    enrollmentSchema.parse({ ...input, shardName: ` ${name} ` }).shardName,
    name,
  );
});

test('approval requires an HTTPS origin and host:port', () => {
  const parsed = enrollmentSchema.parse({ ...input, apiUrl: `${apiUrl}/` });
  assert.equal(parsed.apiUrl, apiUrl);
  for (const address of [
    'http://api.example',
    'https://user@api.example',
    `${apiUrl}/subpath`,
    `${apiUrl}#fragment`,
    `${apiUrl}?key=foo`,
  ]) {
    assert.equal(apiOrigin(address), undefined);
    assert.equal(
      enrollmentSchema.safeParse({ ...input, apiUrl: address }).success,
      false,
    );
  }
  for (const grpcHostPort of [
    'https://grpc.example:443',
    'grpc.example',
    'grpc.example:65536',
  ]) {
    assert.equal(
      enrollmentSchema.safeParse({ ...input, grpcHostPort }).success,
      false,
    );
  }
});

test('enrollment requests use scoped paths and never send the bootstrap token back', async (t) => {
  const issued = {
    shardId: shard,
    token: 'one-time',
    expiresAt: '2030-01-01T00:00:00Z',
  };
  const installation = {
    publicKey,
    apiUrl,
    grpcHostPort: input.grpcHostPort,
    fingerprint: '1865c00831e73f7e',
    status: 'standalone',
  };
  const status = {
    status: 'connected',
    apiUrl,
    tenantId: tenant,
    expiresAt: issued.expiresAt,
  };
  const path = `/api/v1/control-plane/organizations/${organization}/shards`;
  const calls: unknown[] = [];
  t.mock.method(api.instance, 'get', (url: string) => {
    calls.push(['get', url]);
    return { data: installation };
  });
  t.mock.method(
    controlPlaneApi.instance,
    'post',
    (url: string, body?: unknown) => {
      calls.push(['post', url, body]);
      return { data: url.endsWith('/cancel') ? undefined : issued };
    },
  );
  t.mock.method(controlPlaneApi.instance, 'get', (url: string) => {
    calls.push(['get', url]);
    return { data: { ...status, token: issued.token } };
  });
  const approval = enrollmentSchema.parse({
    ...input,
    shardName: ` ${input.shardName} `,
    region: 'aws:us-west-2',
  });
  assert.deepEqual(await getInstallation(tenant), installation);
  assert.deepEqual(await createEnrollment(organization, approval), issued);
  assert.deepEqual(await getEnrollment(organization, shard), status);
  assert.deepEqual(await reissueEnrollment(organization, shard), issued);
  await cancelEnrollment(organization, shard);
  assert.deepEqual(calls, [
    ['get', `/api/v1/tenants/${tenant}/cloud-enrollment`],
    ['post', path, input],
    ['get', `${path}/${shard}`],
    ['post', `${path}/${shard}/reissue`, undefined],
    ['post', `${path}/${shard}/cancel`, undefined],
  ]);
});

test('browser check uses the scoped exchange, omits cookies and rejects redirects and unrelated tenants', async (t) => {
  queryClient.setQueryData(controlPlaneMetaQuery.queryKey, { data: {} });
  const exchange = t.mock.method(
    controlPlaneApi,
    'exchangeTokenCreate',
    async (_tenantId: string) => ({
      data: {
        apiUrl,
        token: 'scoped',
        expiresAt: new Date(Date.now() + 600_000).toISOString(),
      },
    }),
  );
  let returnedId = tenant;
  let offline = false;
  const fetch = t.mock.method(globalThis, 'fetch', async (request: Request) => {
    assert.equal(request.url, `${apiUrl}/api/v1/tenants/${tenant}`);
    assert.equal(request.credentials, 'omit');
    assert.equal(request.redirect, 'error');
    assert.equal(request.headers.get('Authorization'), 'Bearer scoped');
    assert.equal(request.headers.get('X-Exchange-Token'), 'true');
    if (offline) {
      throw new TypeError('Failed to fetch');
    }
    return Response.json({ metadata: { id: returnedId } });
  });
  await checkBrowserAccess(tenant, apiUrl);
  assert.equal(exchange.mock.calls[0].arguments[0], tenant);
  returnedId = organization;
  await assert.rejects(checkBrowserAccess(tenant, apiUrl), /Unexpected tenant/);
  offline = true;
  await assert.rejects(checkBrowserAccess(tenant, apiUrl), /Network Error/);
  await assert.rejects(
    checkBrowserAccess(tenant, 'https://different.example'),
    /Unapproved/,
  );
  await assert.rejects(
    checkBrowserAccess(tenant, 'http://api.example'),
    /Invalid/,
  );
  await assert.rejects(checkBrowserAccess('../', apiUrl), /Invalid/);
  assert.equal(fetch.mock.callCount(), 3);
});
