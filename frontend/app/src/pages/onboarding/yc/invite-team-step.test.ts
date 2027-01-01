import { addressesToSend, inviteErrorMessage } from './invite-team-step';
import { AxiosError, AxiosHeaders } from 'axios';
import assert from 'node:assert/strict';
import { test } from 'node:test';

function apiError(data: unknown): AxiosError {
  const config = { headers: new AxiosHeaders() };

  return new AxiosError('request failed', 'ERR_BAD_REQUEST', config, null, {
    status: 400,
    statusText: '',
    headers: {},
    config,
    data,
  });
}

test('a retry sends only the addresses that have not been invited', () => {
  const typed = [
    '  founder@example.com ',
    'ops@example.com',
    '',
    'dup@example.com',
    'dup@example.com',
  ];

  assert.deepEqual(addressesToSend(typed, new Set()), [
    'founder@example.com',
    'ops@example.com',
    'dup@example.com',
  ]);

  // After a partial failure, fixing the failed address must not resend the
  // ones that worked: the API rejects an already pending invite, which would
  // report a successful teammate as a failure.
  assert.deepEqual(addressesToSend(typed, new Set(['founder@example.com'])), [
    'ops@example.com',
    'dup@example.com',
  ]);
});

test('an invite failure reports what the control plane said', () => {
  assert.equal(
    inviteErrorMessage(
      apiError({ errors: [{ description: 'already a member' }] }),
    ),
    'already a member',
  );

  // Some failures carry a top-level description instead.
  assert.equal(
    inviteErrorMessage(apiError({ description: 'seat limit reached' })),
    'seat limit reached',
  );

  assert.equal(
    inviteErrorMessage(apiError('<html>gateway</html>')),
    'could not be invited',
  );
  assert.equal(
    inviteErrorMessage(new Error('offline')),
    'could not be invited',
  );
});
