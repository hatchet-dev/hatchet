import { lookup } from '@/lib/utils';
import { isAxiosError } from 'axios';
import { z } from 'zod';

export const EXPIRED_MESSAGE = "That code didn't work or has expired.";
export const LOGIN_AGAIN_TO_ADD = 'Log in again to add a method.';
export const STEP_UP_MESSAGE = 'Verify a method you already use first.';
export const LOGIN_EXPIRED_MESSAGE = 'Your login expired. Log in again.';
export const EMAIL_UNVERIFIED_MESSAGE =
  'Verify your email before adding a method.';

// Codes come from the control plane. The message strings stay as a fallback
// for a control plane that has not started sending codes yet.
const errorBodySchema = z.object({
  code: z.string().optional().catch(undefined),
  message: z.string().optional().catch(undefined),
});

export const rejectedCode = 'mfa_invalid';
export const rejectedProof = 'invalid or expired MFA verification';

const friendlyCodes = {
  [rejectedCode]: EXPIRED_MESSAGE,
  mfa_rate_limited: 'Too many attempts. Try again in 10 minutes.',
  mfa_totp_locked:
    'Authenticator codes are locked. Use a passkey or a recovery code.',
  mfa_step_up_required: STEP_UP_MESSAGE,
  mfa_login_expired: LOGIN_EXPIRED_MESSAGE,
  mfa_email_unverified: EMAIL_UNVERIFIED_MESSAGE,
} as const satisfies Record<string, string>;

const friendlyMessages = {
  [rejectedProof]: EXPIRED_MESSAGE,
  'too many MFA attempts; try again in ten minutes':
    friendlyCodes.mfa_rate_limited,
  'authenticator codes are locked; use a passkey or recovery code':
    friendlyCodes.mfa_totp_locked,
  'Verify an enrolled method before adding one': STEP_UP_MESSAGE,
  'Verify an enrolled method before removing one': STEP_UP_MESSAGE,
  'Verify an enrolled method before replacing recovery codes': STEP_UP_MESSAGE,
  'Please sign in again': LOGIN_EXPIRED_MESSAGE,
  'Login expired. Please sign in again': LOGIN_EXPIRED_MESSAGE,
  'Verify your email before setting up MFA': EMAIL_UNVERIFIED_MESSAGE,
} as const satisfies Record<string, string>;

export type MFAFailure = {
  code?: string;
  rawMessage?: string;
  message: string;
};

export function parseMFAFailure(
  error: unknown,
  fallback = "That didn't work. Try again.",
): MFAFailure {
  const body = errorBodySchema.safeParse(
    isAxiosError<unknown>(error) ? error.response?.data : undefined,
  );
  const code = body.success ? body.data.code : undefined;
  const rawMessage =
    body.success && body.data.message !== undefined
      ? body.data.message
      : error instanceof Error
        ? error.message
        : undefined;
  return {
    code,
    rawMessage,
    message:
      (code && lookup(friendlyCodes, code)) ||
      (rawMessage && (lookup(friendlyMessages, rawMessage) ?? rawMessage)) ||
      fallback,
  };
}

// The first factor has nothing to step up with. A stale primary login is
// rejected as mfa_step_up_required, and only a new login can enroll it.
export function enrollFailureMessage(
  error: unknown,
  enrolled: boolean,
  fallback = "That didn't work. Try again.",
): string {
  const failure = parseMFAFailure(error, fallback);
  if (
    !enrolled &&
    (failure.code === 'mfa_step_up_required' ||
      failure.message === STEP_UP_MESSAGE)
  ) {
    return LOGIN_AGAIN_TO_ADD;
  }
  return failure.message;
}

export function needsLoginAgain(message: string): boolean {
  return message === LOGIN_AGAIN_TO_ADD || message === LOGIN_EXPIRED_MESSAGE;
}

export function enrollActionBlocked(message: string): boolean {
  return needsLoginAgain(message) || message === EMAIL_UNVERIFIED_MESSAGE;
}
