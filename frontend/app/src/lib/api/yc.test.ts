import { isNoYCDeal, ycDealTitle, ycErrorCode, ycErrorMessage } from './yc';
import type { YCRedemption } from './yc';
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

function redemption(overrides: Partial<YCRedemption> = {}): YCRedemption {
  return {
    id: 'cb1f6a9e-2c0a-4a0c-9f49-2f3f5b9b2f11',
    status: 'VERIFIED',
    email: 'founder@example.com',
    expiresAt: '2027-01-14T00:00:00Z',
    ...overrides,
  };
}

test('ycErrorCode only reports codes the flow knows how to handle', () => {
  assert.equal(
    ycErrorCode(apiError(400, { code: 'expired_link', message: 'gone' })),
    'expired_link',
  );
  assert.equal(
    ycErrorCode(apiError(400, { code: 'something-new' })),
    undefined,
  );
  assert.equal(ycErrorCode(apiError(502, 'gateway timeout')), undefined);
  assert.equal(ycErrorCode(new Error('offline')), undefined);
});

test('ycErrorMessage reads the control plane message, or nothing', () => {
  assert.equal(
    ycErrorMessage(
      apiError(409, { code: 'already_applied', message: 'Done.' }),
    ),
    'Done.',
  );
  assert.equal(ycErrorMessage(apiError(500, { code: 'oops' })), undefined);
  assert.equal(
    ycErrorMessage(apiError(502, '<html>bad gateway</html>')),
    undefined,
  );
});

test('a 404 is the ordinary no-deal answer', () => {
  assert.equal(isNoYCDeal(apiError(404, { code: 'not_found' })), true);
  assert.equal(isNoYCDeal(apiError(500, {})), false);
});

test('ycDealTitle names the company and batch when YC sent them', () => {
  assert.equal(
    ycDealTitle(redemption({ companyName: 'Acme', companyBatch: 'W24' })),
    'Acme (W24)',
  );
  assert.equal(ycDealTitle(redemption({ companyName: 'Acme' })), 'Acme');
  assert.equal(ycDealTitle(redemption()), 'Your YC deal');
});
