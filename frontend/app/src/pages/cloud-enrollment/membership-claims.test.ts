import { membershipClaimsQuery } from './membership-claims';
import { controlPlaneApi } from '@/lib/api/api';
import assert from 'node:assert/strict';
import { test } from 'node:test';

const user = {
  metadata: {
    id: '11111111-1111-4111-8111-111111111111',
    createdAt: '',
    updatedAt: '',
  },
  emailVerified: true,
};
const tenant = {
  id: '22222222-2222-4222-8222-222222222222',
  role: 'OWNER',
  region: 'self-hosted:private',
};

test('claim lists are restricted to verified Cloud users, with tenant lists only for self-hosted tenant owners', () => {
  const mine = membershipClaimsQuery(true, user);
  const managed = membershipClaimsQuery(true, user, tenant);
  assert.equal(mine.enabled, true);
  assert.equal(mine.refetchInterval, undefined);
  assert.equal(managed.enabled, true);
  assert.notDeepEqual(mine.queryKey, managed.queryKey);
  for (const scope of [undefined, tenant]) {
    assert.equal(membershipClaimsQuery(false, user, scope).enabled, false);
    assert.equal(membershipClaimsQuery(true, undefined, scope).enabled, false);
    const unverified = membershipClaimsQuery(
      true,
      { ...user, emailVerified: false },
      scope,
    );
    assert.equal(unverified.enabled, false);
    assert.notDeepEqual(
      unverified.queryKey,
      membershipClaimsQuery(true, user, scope).queryKey,
    );
  }
  assert.equal(
    membershipClaimsQuery(true, user, { ...tenant, role: 'ADMIN' }).enabled,
    false,
  );
  assert.equal(
    membershipClaimsQuery(true, user, { ...tenant, region: 'aws:us-east-1' })
      .enabled,
    false,
  );
});

test('reject invalid claim identifiers, misleading API addresses and missing permission scope', async (t) => {
  const claim = {
    id: '33333333-3333-4333-8333-333333333333',
    tenantId: tenant.id,
    organizationName: 'Example',
    tenantName: 'Development',
    apiUrl: 'https://api.example.test',
    email: 'member@example.test',
    role: 'MEMBER',
    canViewPayloads: false,
    claiming: false,
  };
  const query = membershipClaimsQuery(true, user);
  let row = {};
  t.mock.method(controlPlaneApi.instance, 'get', () => ({
    data: { rows: [row] },
  }));
  for (const invalid of [
    { id: '../' },
    { tenantId: '../' },
    { apiUrl: 'https://api.example.test@other.example.test' },
    { canViewPayloads: undefined },
    { role: 'UNKNOWN' },
  ]) {
    row = { ...claim, ...invalid };
    await assert.rejects(query.queryFn());
  }
  row = claim;
  assert.deepEqual(await query.queryFn(), [claim]);
});
