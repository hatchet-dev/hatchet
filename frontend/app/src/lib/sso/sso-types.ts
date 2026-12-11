import { z } from 'zod';

/* ============================================================================
 * Types & Interfaces
 * ========================================================================= */

export type ProviderKey =
  'Okta' | 'MicrosoftEntra' | 'Google' | 'OneLogin' | 'JumpCloud' | 'Generic';

export const idpInfoFromCustomerSchema = z.discriminatedUnion('idpType', [
  z.object({
    idpType: z.literal('Okta'),
    clientId: z.string(),
    clientSecret: z.string().optional(),
    ssoDomain: z.string(),
    usesPkce: z.boolean(),
  }),
  z.object({
    idpType: z.literal('MicrosoftEntra'),
    clientId: z.string(),
    clientSecret: z.string().optional(),
    tenantId: z.string(),
    usesPkce: z.boolean(),
  }),
  z.object({
    idpType: z.literal('Generic'),
    clientId: z.string(),
    clientSecret: z.string().optional(),
    authUrl: z.string(),
    tokenUrl: z.string(),
    userinfoUrl: z.string(),
    usesPkce: z.boolean(),
  }),
]);

export type IdpInfoFromCustomer = z.infer<typeof idpInfoFromCustomerSchema>;

export type Result<T> =
  | { ok: true; data: T }
  | {
      ok: false;
      error: { message?: string; status?: number; details?: unknown };
    };

export interface SsoApi {
  get(): Promise<Result<{ idpInfoFromCustomer?: IdpInfoFromCustomer }>>;
  upsert(params: {
    idpInfoFromCustomer: IdpInfoFromCustomer;
  }): Promise<Result<void>>;
  remove(): Promise<Result<void>>;
}

export interface SsoSetupFormProps {
  redirectUrl: string;
  api?: Partial<SsoApi>;
  onSuccess?: (data: IdpInfoFromCustomer | null) => void;
  initialStep?: 1 | 2;
  isEmbedded?: boolean;
  onFormChange?: (hasChanges: boolean) => void;
}

export interface SsoSetupProps {
  redirectUrl: string;
  api?: Partial<SsoApi>;
}

export enum SsoSetupStep {
  ProviderSelection = 1,
  Configuration = 2,
}
