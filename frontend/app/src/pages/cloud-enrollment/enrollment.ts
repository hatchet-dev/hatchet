import { z } from 'zod';

// An unpadded 32-byte key ends in four data bits and two zero bits.
export const publicKeySchema = z
  .string()
  .regex(/^[\w-]{42}[AEIMQUYcgkosw048]$/);

export const enrollmentSearch = z.object({
  publicKey: publicKeySchema.optional().catch(undefined),
  organization: z.string().uuid().optional().catch(undefined),
  shard: z.string().uuid().optional().catch(undefined),
});

export async function fingerprint(publicKey: string) {
  const encoded = publicKeySchema
    .parse(publicKey)
    .replaceAll('-', '+')
    .replaceAll('_', '/');
  const key = Uint8Array.from(atob(encoded), (char) => char.charCodeAt(0));
  const hash = await crypto.subtle.digest('SHA-256', key);
  return Array.from(new Uint8Array(hash, 0, 8), (byte) =>
    byte.toString(16).padStart(2, '0'),
  ).join('');
}

export function apiOrigin(value: string) {
  if (!/^https:\/\/[^\s/?#@\\]+\/?$/i.test(value)) {
    return undefined;
  }
  try {
    return new URL(value).origin;
  } catch {
    return undefined;
  }
}

export const maxShardNameLength = 128;

export const enrollmentSchema = z.object({
  publicKey: publicKeySchema,
  shardName: z
    .string()
    .trim()
    .min(1, 'Enter a shard name.')
    .max(
      maxShardNameLength,
      `Shard names must be ${maxShardNameLength} characters or fewer.`,
    ),
  apiUrl: z
    .string()
    .trim()
    .transform((value, ctx) => {
      const origin = apiOrigin(value);
      if (!origin) {
        ctx.addIssue({
          code: 'custom',
          message:
            'Enter the HTTPS API origin without a path, credentials or query.',
        });
        return z.NEVER;
      }
      return origin;
    }),
  grpcHostPort: z
    .string()
    .trim()
    .refine((value) => {
      const match = /^(?:[\w.-]+|\[[\da-f:]+\]):(\d{1,5})$/i.exec(value);
      return match && Number(match[1]) > 0 && Number(match[1]) <= 65_535;
    }, 'Enter the gRPC host and port, for example grpc.internal:443.'),
});

// Older installations send just a key. Ignore invalid hints independently so
// one missing address doesn't prevent setup or discard the other default.
export const endpointDefaults = z.object({
  apiUrl: enrollmentSchema.shape.apiUrl.optional().catch(undefined),
  grpcHostPort: enrollmentSchema.shape.grpcHostPort.optional().catch(undefined),
});

export function cloudSetupUrl(
  publicKey: string,
  defaults: z.infer<typeof endpointDefaults> = {},
) {
  const url = new URL('https://cloud.hatchet.run/cloud-enrollment');
  url.searchParams.set('publicKey', publicKeySchema.parse(publicKey));
  // Keep private hostnames out of HTTP request URLs until the owner approves.
  const hints = new URLSearchParams();
  const { apiUrl, grpcHostPort } = endpointDefaults.parse(defaults);
  if (apiUrl) {
    hints.set('apiUrl', apiUrl);
  }
  if (grpcHostPort) {
    hints.set('grpcHostPort', grpcHostPort);
  }
  url.hash = hints.toString();
  return url.href;
}

export function setupDefaults(hash: string) {
  const params = new URLSearchParams(hash.replace(/^#/, ''));
  return endpointDefaults.parse(Object.fromEntries(params));
}

// Older Chromium releases expose the combined permission. Other browsers may
// not implement either descriptor and enforce access at request time.
export async function localNetworkPermission(): Promise<
  PermissionState | undefined
> {
  for (const name of ['local-network', 'local-network-access']) {
    try {
      const result = await navigator.permissions.query({
        // @ts-expect-error The DOM library does not yet include local network permissions.
        name,
      });
      return result.state;
    } catch {
      // Unsupported permission name.
    }
  }
  return undefined;
}
