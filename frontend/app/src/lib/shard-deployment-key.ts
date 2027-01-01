import type {
  OrganizationAvailableShard,
  ShardStatusPageName,
} from '@/lib/api/generated/control-plane/data-contracts';

/**
 * Builds the compact API selector used when creating tenants.
 * Managed shards use `provider:region[:shardName]`. Bound installations use
 * their stable ID so display names can contain spaces and punctuation.
 */
export function shardDeploymentKey(shard: OrganizationAvailableShard): string {
  if (shard.shardId) {
    return `self-hosted:${shard.shardId}`;
  }
  if (shard.provider) {
    const base = `${shard.provider}:${shard.region}`;
    return shard.shardName ? `${base}:${shard.shardName}` : base;
  }
  return shard.shardName ? `${shard.region}:${shard.shardName}` : shard.region;
}

export function shardDeploymentLabel(
  shard: OrganizationAvailableShard,
): string {
  return (
    formatShardDeploymentKey(shardDeploymentKey(shard), shard.shardName) ??
    shard.region
  );
}

export function tenantDeploymentRegion(
  shards: OrganizationAvailableShard[],
  selected?: string,
): string | undefined {
  if (
    selected &&
    shards.some((shard) => shardDeploymentKey(shard) === selected)
  ) {
    return selected;
  }
  // A removed installation must never silently fall back to a managed region.
  if (selected?.startsWith('self-hosted:')) {
    return undefined;
  }
  const managed = shards.find((shard) => !shard.shardId);
  return managed && shardDeploymentKey(managed);
}

/**
 * Human-readable label for a compact deployment target or tenant `region` string.
 * Unnamed: `aws:us-west-2` -> `us-west-2`. Named: `aws:us-west-2:west` -> `us-west-2 / west`.
 * On the status page: `aws:us-west-2` -> `us-west-2 / cedar`.
 */
export function formatShardDeploymentKey(
  region: string | undefined,
  installationName?: string,
  statusPageName?: ShardStatusPageName,
): string | undefined {
  if (!region) {
    return undefined;
  }

  const selfHostedPrefix = 'self-hosted:';
  if (region.startsWith(selfHostedPrefix)) {
    return `Self-hosted / ${installationName ?? region.slice(selfHostedPrefix.length)}`;
  }

  const parts = region.split(':');
  if (parts.length >= 3) {
    const cloudRegion = parts[1];
    const shardName = parts.slice(2).join(':');
    return `${cloudRegion} / ${shardName}`;
  }
  if (parts.length === 2) {
    return statusPageName
      ? `${parts[1]} / ${statusPageName.toLowerCase()}`
      : parts[1];
  }
  return region;
}
