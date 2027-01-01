import {
  getYCOfferLabel,
  isAlumniOffer,
  isNoYCDeal,
  getYCCheckoutURL,
  getYCDealTitle,
  getYCErrorCode,
  getYCErrorMessage,
} from './yc';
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
    offer: 'CREDITS',
    ...overrides,
  };
}

test('getYCErrorCode only reports codes the flow knows how to handle', () => {
  assert.equal(
    getYCErrorCode(apiError(400, { code: 'expired_link', message: 'gone' })),
    'expired_link',
  );
  assert.equal(
    getYCErrorCode(apiError(400, { code: 'something-new' })),
    undefined,
  );
  assert.equal(getYCErrorCode(apiError(502, 'gateway timeout')), undefined);
  assert.equal(getYCErrorCode(new Error('offline')), undefined);
});

test('getYCErrorMessage reads the control plane message, or nothing', () => {
  assert.equal(
    getYCErrorMessage(
      apiError(409, { code: 'already_applied', message: 'Done.' }),
    ),
    'Done.',
  );
  assert.equal(getYCErrorMessage(apiError(500, { code: 'oops' })), undefined);
  assert.equal(
    getYCErrorMessage(apiError(502, '<html>bad gateway</html>')),
    undefined,
  );
});

test('a 404 is the ordinary no-deal answer', () => {
  assert.equal(isNoYCDeal(apiError(404, { code: 'not_found' })), true);
  assert.equal(isNoYCDeal(apiError(500, {})), false);
});

test('getYCDealTitle names the company and batch when YC sent them', () => {
  assert.equal(
    getYCDealTitle(redemption({ companyName: 'Acme', companyBatch: 'W24' })),
    'Acme (W24)',
  );
  assert.equal(getYCDealTitle(redemption({ companyName: 'Acme' })), 'Acme');
  assert.equal(getYCDealTitle(redemption()), 'Your YC deal');
});

test('getYCCheckoutURL only hands back a URL worth navigating to', () => {
  assert.equal(
    getYCCheckoutURL(
      apiError(409, {
        code: 'card_required',
        checkoutUrl: 'https://checkout.stripe.com/c/pay/cs_test',
      }),
    ),
    'https://checkout.stripe.com/c/pay/cs_test',
  );

  // A local stack's stub is http on loopback, which is still worth following.
  assert.equal(
    getYCCheckoutURL(
      apiError(409, {
        code: 'card_required',
        checkoutUrl: 'http://localhost:4599/checkout',
      }),
    ),
    'http://localhost:4599/checkout',
  );

  // Anything that would run in this origin, or send the redeemer somewhere
  // over plain http, is dropped rather than assigned to window.location.
  for (const checkoutUrl of [
    'javascript:alert(document.cookie)',
    'data:text/html,<script>alert(1)</script>',
    'http://checkout.example.com/pay',
    'not a url at all',
  ]) {
    assert.equal(
      getYCCheckoutURL(apiError(409, { code: 'card_required', checkoutUrl })),
      undefined,
      checkoutUrl,
    );
  }

  assert.equal(
    getYCCheckoutURL(apiError(409, { code: 'card_required' })),
    undefined,
  );
});

test('the offer decides what the flow says the redeemer is getting', () => {
  const credits = redemption();

  assert.equal(isAlumniOffer(credits), false);
  assert.equal(getYCOfferLabel(credits), 'your YC credits');

  const alumni = redemption({ offer: 'ALUMNI_DISCOUNT', discountPercent: 20 });

  assert.equal(isAlumniOffer(alumni), true);
  assert.equal(getYCOfferLabel(alumni), '20% off Hatchet');

  // A discount the control plane did not name still reads correctly.
  assert.equal(
    getYCOfferLabel(redemption({ offer: 'ALUMNI_DISCOUNT' })),
    '20% off Hatchet',
  );
});
