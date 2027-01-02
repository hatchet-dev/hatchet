import { controlPlaneApi, getApiErrorStatus } from './api';
import { isAxiosError } from 'axios';
import { useMemo } from 'react';
import { z } from 'zod';

// The YC deal routes are served outside the control plane's OpenAPI router (the
// webhook needs its raw body, and the onboarding has to answer signed-out and
// signed-in callers alike), so they are typed here by hand instead of being
// generated. They ride on the control-plane axios instance for its base URL,
// timeout, and MFA redirect interceptor.
const BASE = '/api/v1/control-plane/yc';

// The control plane requires this header, alongside an exact origin match, on
// every state-changing YC request: a cross-site form cannot set it.
const CSRF_HEADERS = { 'X-Hatchet-YC': '1' };

export type YCRedemptionStatus = 'PENDING' | 'VERIFIED' | 'APPLIED';

export type YCRedemption = {
  id: string;
  status: YCRedemptionStatus;
  email: string;
  firstName?: string;
  lastName?: string;
  companyName?: string;
  companyUrl?: string;
  companyBatch?: string;
  expiresAt: string;
  organizationId?: string;
  appliedAt?: string;
  // What the deal granted, once applied, in cents.
  creditCents?: number;
  // Which deal this is. A company from a batch outside the current window is
  // offered the alumni discount instead of the credits.
  offer: YCOffer;
  // What the alumni discount takes off, when that is the offer.
  discountPercent?: number;
};

export type YCOffer = 'CREDITS' | 'ALUMNI_DISCOUNT';

// What the redeemer is getting, named the way the flow says it.
export function getYCOfferLabel(redemption: YCRedemption): string {
  if (redemption.offer === 'ALUMNI_DISCOUNT') {
    return `${redemption.discountPercent ?? 20}% off Hatchet`;
  }

  return 'your YC credits';
}

// Whether this redemption is the alumni offer rather than the full deal.
export function isAlumniOffer(redemption: YCRedemption): boolean {
  return redemption.offer === 'ALUMNI_DISCOUNT';
}

export type YCOrganizationOption = {
  id: string;
  name: string;
  isOwner: boolean;
  // True when the organization already holds a YC deal, which is why the
  // picker can disable it rather than letting the apply fail.
  hasDeal: boolean;
  activeTenants: number;
};

export type YCOnboarding = {
  redemption: YCRedemption;
  organizations: YCOrganizationOption[];
  // Empty when the deal cookie is present but no one is signed in, which is
  // what happens after signing out mid-flow.
  signedInEmail?: string;
  requiresSso?: boolean;
};

// What an apply is for: the organization chosen, and the deal the page was
// showing when it was chosen.
export type YCApplyInput = {
  organization: string;
  redemption: string;
};

export type YCErrorCode =
  | 'disabled'
  | 'invalid_link'
  | 'expired_link'
  | 'domain_not_allowed'
  | 'sign_in_failed'
  | 'not_found'
  | 'signed_out'
  | 'invalid_request'
  | 'not_owner'
  | 'organization_has_deal'
  | 'already_applied'
  | 'apply_in_progress'
  | 'plan_change_in_progress'
  | 'stale_deal'
  | 'card_required'
  | 'credits_exist'
  | 'alumni_manual'
  | 'grant_failed';

const YC_ERROR_CODES = [
  'disabled',
  'invalid_link',
  'expired_link',
  'domain_not_allowed',
  'sign_in_failed',
  'not_found',
  'signed_out',
  'invalid_request',
  'not_owner',
  'organization_has_deal',
  'already_applied',
  'apply_in_progress',
  'plan_change_in_progress',
  'stale_deal',
  'card_required',
  'credits_exist',
  'alumni_manual',
  'grant_failed',
] as const satisfies readonly YCErrorCode[];

// The control plane answers these routes with {code, message}. The body is
// parsed rather than trusted: a proxy or an unexpected failure can put anything
// there.
const ycErrorBodySchema = z.object({
  code: z.string().optional(),
  message: z.string().optional(),
  // Present on card_required: where to add a card and switch plans.
  checkoutUrl: z.string().optional(),
});

function ycErrorBody(error: unknown) {
  if (!isAxiosError(error)) {
    return undefined;
  }

  const parsed = ycErrorBodySchema.safeParse(error.response?.data);

  return parsed.success ? parsed.data : undefined;
}

export function getYCErrorCode(error: unknown): YCErrorCode | undefined {
  const code = ycErrorBody(error)?.code;

  return YC_ERROR_CODES.find((known) => known === code);
}

export function getYCErrorMessage(error: unknown): string | undefined {
  return ycErrorBody(error)?.message;
}

// The checkout the control plane hands back with card_required, which the
// flow navigates to. Anything that is not an https URL (or a loopback one, for
// a local stack) is dropped rather than assigned: a javascript: string from a
// proxy or a mangled response would otherwise run in the signed-in origin.
export function getYCCheckoutURL(error: unknown): string | undefined {
  const raw = ycErrorBody(error)?.checkoutUrl;

  if (!raw) {
    return undefined;
  }

  let url: URL;

  try {
    // Absolute only: a checkout lives on the billing provider, so anything
    // that does not parse on its own is not one.
    url = new URL(raw);
  } catch {
    return undefined;
  }

  const loopback =
    url.hostname === 'localhost' ||
    url.hostname === '127.0.0.1' ||
    url.hostname === '[::1]';

  if (url.protocol === 'https:' || (url.protocol === 'http:' && loopback)) {
    return url.toString();
  }

  return undefined;
}

// Credits are granted in cents and shown whole: the amounts are round.
export function formatCredits(cents: number): string {
  return new Intl.NumberFormat('en-US', {
    style: 'currency',
    currency: 'USD',
    maximumFractionDigits: 0,
  }).format(cents / 100);
}

// A 404 means no deal is pending for this browser, which is an ordinary answer
// for anyone who never clicked a YC link.
export function isNoYCDeal(error: unknown): boolean {
  return getApiErrorStatus(error) === 404;
}

export const ycRedemptionQueryKey = ['yc-deal:redemption'] as const;

export const ycRedemptionQuery = {
  queryKey: ycRedemptionQueryKey,
  queryFn: async (): Promise<YCOnboarding | null> => {
    try {
      const response = await controlPlaneApi.instance.get<YCOnboarding>(
        `${BASE}/redemption`,
      );
      return response.data;
    } catch (error) {
      if (isNoYCDeal(error)) {
        return null;
      }
      throw error;
    }
  },
};

export function useYCDealApi() {
  return useMemo(
    () => ({
      // Spends the emailed link: signs the redeemer in when nobody is signed
      // in already, and sets the cookie that carries the deal across logins.
      ycClaimMutation: () => ({
        mutationKey: ['yc-deal:claim'] as const,
        mutationFn: async (token: string): Promise<YCOnboarding> =>
          (
            await controlPlaneApi.instance.post<YCOnboarding>(
              `${BASE}/claim`,
              { token },
              { headers: CSRF_HEADERS },
            )
          ).data,
      }),

      // The redemption is sent with the organization: a tab left open across a
      // second redemption would otherwise apply whichever deal this browser is
      // carrying now to the organization it picked then.
      ycApplyMutation: () => ({
        mutationKey: ['yc-deal:apply'] as const,
        mutationFn: async ({
          organization,
          redemption,
        }: YCApplyInput): Promise<YCOnboarding> =>
          (
            await controlPlaneApi.instance.post<YCOnboarding>(
              `${BASE}/redemption/apply`,
              { organization, redemption },
              { headers: CSRF_HEADERS },
            )
          ).data,
      }),

      // Drops the cookie only. The redemption and its link are untouched, so
      // the redeemer can come back to it later.
      ycDismissMutation: () => ({
        mutationKey: ['yc-deal:dismiss'] as const,
        mutationFn: async (): Promise<void> => {
          await controlPlaneApi.instance.post(
            `${BASE}/redemption/dismiss`,
            {},
            { headers: CSRF_HEADERS },
          );
        },
      }),
    }),
    [],
  );
}

export function getYCDealTitle(redemption: YCRedemption): string {
  if (redemption.companyName && redemption.companyBatch) {
    return `${redemption.companyName} (${redemption.companyBatch})`;
  }

  return redemption.companyName || 'Your YC deal';
}
