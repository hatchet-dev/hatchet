import {
  formatShardDeploymentKey,
  shardDeploymentKey,
  shardDeploymentLabel,
  tenantDeploymentRegion,
} from './shard-deployment-key';
import type { OrganizationAvailableShard } from '@/lib/api/generated/control-plane/data-contracts';
import { OrganizationAvailableShardClass } from '@/lib/api/generated/control-plane/data-contracts';
import assert from 'node:assert';
import { describe, test } from 'node:test';

const sharedShard = {
  provider: 'aws',
  region: 'us-west-2',
  shardClass: OrganizationAvailableShardClass.SHARED,
} as const;

const namedShard = {
  ...sharedShard,
  shardName: 'foo',
} as const;

const dedicatedShard = {
  ...sharedShard,
  shardClass: OrganizationAvailableShardClass.DEDICATED,
} as const;

const dedicatedNamedShard = {
  ...dedicatedShard,
  shardName: 'foo',
} as const;

describe('shard-deployment-key rendering', () => {
  test('shardDeploymentKey', () => {
    const cases: {
      name: string;
      shard: OrganizationAvailableShard;
      want: string;
    }[] = [
      {
        name: 'existing unnamed shared shard',
        shard: sharedShard,
        want: 'aws:us-west-2',
      },
      {
        name: 'named shared shard',
        shard: namedShard,
        want: 'aws:us-west-2:foo',
      },
      {
        name: 'existing unnamed dedicated shard',
        shard: dedicatedShard,
        want: 'aws:us-west-2',
      },
      {
        name: 'named dedicated shard',
        shard: dedicatedNamedShard,
        want: 'aws:us-west-2:foo',
      },
      {
        name: 'providerless fallback row',
        shard: { ...sharedShard, provider: '' },
        want: 'us-west-2',
      },
    ];

    for (const tc of cases) {
      assert.strictEqual(shardDeploymentKey(tc.shard), tc.want, tc.name);
    }
  });

  test('formatShardDeploymentKey', () => {
    const cases: {
      name: string;
      region: string | undefined;
      want: string | undefined;
    }[] = [
      {
        name: 'existing unnamed compact region',
        region: 'aws:us-west-2',
        want: 'us-west-2',
      },
      {
        name: 'named compact region',
        region: 'aws:us-west-2:west',
        want: 'us-west-2 / west',
      },
      {
        name: 'self-hosted shard',
        region: 'self-hosted:private-cluster',
        want: 'Self-hosted / private-cluster',
      },
      {
        name: 'self-hosted shard with a colon in its name',
        region: 'self-hosted:office:west',
        want: 'Self-hosted / office:west',
      },
      {
        name: 'region-only fallback',
        region: 'us-west-2',
        want: 'us-west-2',
      },
      {
        name: 'missing region',
        region: undefined,
        want: undefined,
      },
    ];

    for (const tc of cases) {
      assert.strictEqual(formatShardDeploymentKey(tc.region), tc.want, tc.name);
    }
  });
});

test('private placement requires an explicit choice and uses the installation ID', () => {
  const privateShard = {
    ...dedicatedShard,
    provider: '',
    region: 'self-hosted',
    shardId: 'b22ad868-5aa0-44e5-bf58-904213ac8111',
    shardName: 'Office: East',
  };
  const key = `self-hosted:${privateShard.shardId}`;
  assert.strictEqual(shardDeploymentKey(privateShard), key);
  assert.strictEqual(
    shardDeploymentLabel(privateShard),
    'Self-hosted / Office: East',
  );
  assert.strictEqual(tenantDeploymentRegion([privateShard]), undefined);
  assert.strictEqual(
    tenantDeploymentRegion([privateShard, sharedShard]),
    'aws:us-west-2',
  );
  assert.strictEqual(tenantDeploymentRegion([privateShard], key), key);
  assert.strictEqual(tenantDeploymentRegion([sharedShard], key), undefined);
  assert.strictEqual(
    tenantDeploymentRegion([sharedShard, namedShard], 'aws:us-west-2:foo'),
    'aws:us-west-2:foo',
  );
});
