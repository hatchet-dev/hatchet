import { apiOrigin, endpointDefaults, publicKeySchema } from './enrollment';
import type { enrollmentSchema } from './enrollment';
import api, { controlPlaneApi } from '@/lib/api/api';
import axios from 'axios';
import { z } from 'zod';

const installationSchema = endpointDefaults.extend({
  publicKey: publicKeySchema,
  fingerprint: z.string().regex(/^[a-f0-9]{16}$/),
  status: z.enum(['standalone', 'importing', 'bound']),
});

const issuedSchema = z.object({
  shardId: z.string().uuid(),
  expiresAt: z.string().datetime({ offset: true }),
  token: z.string().min(1),
});

export type IssuedToken = z.infer<typeof issuedSchema>;

// Allowlist the fields that can enter the polling cache.
const statusSchema = z.object({
  status: z.enum([
    'waiting',
    'importing',
    'bound',
    'connected',
    'expired',
    'cancelled',
    'conflict',
  ]),
  apiUrl: z.string(),
  tenantId: z.string().optional(),
  expiresAt: z.string(),
});

export type EnrollmentStatus = z.infer<typeof statusSchema>;

const shardsPath = (organization: string) =>
  `/api/v1/control-plane/organizations/${organization}/shards`;

export async function getInstallation(tenant: string) {
  const response = await api.instance.get(
    `/api/v1/tenants/${tenant}/cloud-enrollment`,
  );
  return installationSchema.parse(response.data);
}

export async function createEnrollment(
  organization: string,
  input: z.infer<typeof enrollmentSchema>,
) {
  const response = await controlPlaneApi.instance.post(
    shardsPath(organization),
    input,
  );
  return issuedSchema.parse(response.data);
}

export async function getEnrollment(organization: string, shard: string) {
  const response = await controlPlaneApi.instance.get(
    `${shardsPath(organization)}/${shard}`,
  );
  return statusSchema.parse(response.data);
}

export async function cancelEnrollment(organization: string, shard: string) {
  await controlPlaneApi.instance.post(
    `${shardsPath(organization)}/${shard}/cancel`,
  );
}

export async function reissueEnrollment(organization: string, shard: string) {
  const response = await controlPlaneApi.instance.post(
    `${shardsPath(organization)}/${shard}/reissue`,
  );
  return issuedSchema.parse(response.data);
}

export async function checkBrowserAccess(tenantId: string, apiUrl: string) {
  const approved = apiOrigin(apiUrl);
  if (!approved || !z.string().uuid().safeParse(tenantId).success) {
    throw new Error('Invalid enrollment destination');
  }

  const { data } = await api.tenantGet(tenantId, {
    xTenantId: tenantId,
    timeout: 15_000,
    fetchOptions: { redirect: 'error' },
    // Check the actual destination *after* the exchange interceptor chooses it.
    // A separate preflight could approve a different token than the one used.
    adapter: (request) => {
      if (
        apiOrigin(request.baseURL ?? '') !== approved ||
        request.withCredentials !== false ||
        request.headers.get('X-Exchange-Token') !== 'true' ||
        !request.headers.has('Authorization')
      ) {
        throw new Error('Unapproved exchange destination');
      }
      return axios.getAdapter('fetch')(request);
    },
  });
  if (data.metadata?.id !== tenantId) {
    throw new Error('Unexpected tenant');
  }
}
