import { isMfaChallenge, isTerminalClaimError } from './claim-errors';
import { AxiosError, AxiosHeaders } from 'axios';
import assert from 'node:assert/strict';
import { test } from 'node:test';

function apiError(status: number, data: unknown): AxiosError {
  const config = { headers: new AxiosHeaders() };

  return new AxiosError('request failed', 'ERR_BAD_REQUEST', config, null, {
    status,
    statusText: '',
    headers: {},
    config,
    data,
  });
}

test('an MFA challenge is not a dead link', () => {
  // What the control plane's MFAError sends.
  const challenge = apiError(403, {
    code: 'mfa_required',
    message: 'mfa_required',
  });

  assert.equal(isMfaChallenge(challenge), true);
  assert.equal(
    isTerminalClaimError(challenge),
    false,
    'clearing the resume marker here loses the deal across the challenge',
  );
});

test('a link the control plane will never accept again is terminal', () => {
  for (const code of ['invalid_link', 'expired_link', 'disabled']) {
    assert.equal(isTerminalClaimError(apiError(400, { code })), true, code);
  }

  assert.equal(isTerminalClaimError(apiError(400, {})), true);
  assert.equal(isTerminalClaimError(apiError(403, {})), true);
});

test('anything that might work on a retry is not terminal', () => {
  assert.equal(isTerminalClaimError(apiError(503, {})), false);
  assert.equal(isTerminalClaimError(apiError(502, 'bad gateway')), false);
  assert.equal(isTerminalClaimError(new Error('offline')), false);
});
