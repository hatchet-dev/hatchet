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

export function cloudSetupUrl(publicKey: string) {
  const url = new URL('https://cloud.hatchet.run/cloud-enrollment');
  url.searchParams.set('publicKey', publicKeySchema.parse(publicKey));
  return url.href;
}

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

export const regions = [
  'aws:us-west-2',
  'aws:us-east-1',
  'aws:eu-west-1',
  'aws:ap-southeast-2',
] as const;

export const enrollmentSchema = z.object({
  publicKey: publicKeySchema,
  region: z.enum(regions, {
    errorMap: () => ({ message: 'Select a region.' }),
  }),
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
  shardName: z
    .string()
    .trim()
    .transform((name) => name || undefined),
});
