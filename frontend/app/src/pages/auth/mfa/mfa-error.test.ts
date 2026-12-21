import {
  EMAIL_UNVERIFIED_MESSAGE,
  enrollActionBlocked,
  enrollFailureMessage,
  LOGIN_AGAIN_TO_ADD,
  LOGIN_EXPIRED_MESSAGE,
  needsLoginAgain,
  parseMFAFailure,
  STEP_UP_MESSAGE,
} from './mfa-error';
import { AxiosError, AxiosHeaders } from 'axios';
import assert from 'node:assert/strict';
import { describe, test } from 'node:test';

function axiosFailure(status: number, data: unknown): AxiosError {
  return new AxiosError(
    'request failed',
    'ERR_BAD_REQUEST',
    undefined,
    undefined,
    {
      data,
      status,
      statusText: 'Error',
      headers: {},
      config: { headers: new AxiosHeaders() },
    },
  );
}

describe('MFA failure mapping', () => {
  test('maps a stale first-factor enroll to log in again', () => {
    const error = axiosFailure(401, {
      code: 'mfa_step_up_required',
      message: 'Verify an enrolled method before adding one',
    });

    assert.equal(enrollFailureMessage(error, false), LOGIN_AGAIN_TO_ADD);
    assert.equal(needsLoginAgain(LOGIN_AGAIN_TO_ADD), true);
    assert.equal(enrollActionBlocked(LOGIN_AGAIN_TO_ADD), true);
  });

  test('keeps the step-up copy when a factor is already enrolled', () => {
    const error = axiosFailure(401, {
      code: 'mfa_step_up_required',
      message: 'Verify an enrolled method before adding one',
    });

    assert.equal(enrollFailureMessage(error, true), STEP_UP_MESSAGE);
    assert.equal(needsLoginAgain(STEP_UP_MESSAGE), false);
  });

  test('asks for a new login when the session expired', () => {
    const error = axiosFailure(401, {
      code: 'mfa_login_expired',
      message: 'Please sign in again',
    });

    assert.equal(enrollFailureMessage(error, false), LOGIN_EXPIRED_MESSAGE);
    assert.equal(needsLoginAgain(LOGIN_EXPIRED_MESSAGE), true);
  });

  test('does not offer retry when email is unverified', () => {
    const error = axiosFailure(403, {
      code: 'mfa_email_unverified',
      message: 'Verify your email before setting up MFA',
    });

    assert.equal(enrollFailureMessage(error, false), EMAIL_UNVERIFIED_MESSAGE);
    assert.equal(enrollActionBlocked(EMAIL_UNVERIFIED_MESSAGE), true);
    assert.equal(needsLoginAgain(EMAIL_UNVERIFIED_MESSAGE), false);
  });

  test('keeps a retryable fallback for an unknown start failure', () => {
    assert.equal(
      enrollFailureMessage(new Error('network down'), false),
      'network down',
    );
    assert.equal(
      parseMFAFailure({}, "Couldn't start setup. Try again.").message,
      "Couldn't start setup. Try again.",
    );
    assert.equal(
      enrollActionBlocked("Couldn't start setup. Try again."),
      false,
    );
  });
});
