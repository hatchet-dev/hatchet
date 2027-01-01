import { getApiErrorStatus, isMfaRequiredResponse } from '@/lib/api/api';
import { getYCErrorCode } from '@/lib/api/yc';
import { isAxiosError } from 'axios';

// Codes the control plane uses for a link that will never work again. Anything
// else (a network failure, a 5xx, a rate limit) is worth another attempt with
// the token still in memory: an outage between the browser and the control
// plane must not read as a dead link. The disabled code already covers a deal
// flow that is deliberately switched off.
const TERMINAL_CODES = new Set(['invalid_link', 'expired_link', 'disabled']);

// An enrolled account's claim answers 403 with an MFA challenge, and the shared
// interceptor sends the browser to it. That is not a failed claim: the deal
// cookie is already set and the flow resumes once the factor is proved, so the
// claim page must leave its resume marker alone.
export function isMfaChallenge(error: unknown): boolean {
  return isAxiosError(error) && isMfaRequiredResponse(error.response?.data);
}

export function isTerminalClaimError(error: unknown): boolean {
  if (isMfaChallenge(error)) {
    return false;
  }

  const code = getYCErrorCode(error);
  if (code) {
    return TERMINAL_CODES.has(code);
  }

  return getApiErrorStatus(error) === 400 || getApiErrorStatus(error) === 403;
}
