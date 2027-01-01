import {
  clearYCDealPending,
  getYCCheckout,
  isResumableYCCheckout,
  markYCCheckoutStarted,
} from './yc-pending';
import assert from 'node:assert/strict';
import { beforeEach, test } from 'node:test';

// A localStorage good enough for what this module does with it.
function installStorage() {
  const values = new Map<string, string>();

  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (key: string) => values.get(key) ?? null,
      setItem: (key: string, value: string) => values.set(key, value),
      removeItem: (key: string) => values.delete(key),
    },
  });

  return values;
}

beforeEach(() => {
  installStorage();
});

test('a returning checkout has to be the one this browser started', () => {
  markYCCheckoutStarted({ organization: 'org-a', redemption: 'deal-a' });

  assert.equal(isResumableYCCheckout('org-a', 'deal-a'), true);

  // The deal cookie is shared across tabs: claiming a second deal while a
  // checkout is open must not let the return apply the newer deal to the
  // organization the older one chose.
  assert.equal(isResumableYCCheckout('org-a', 'deal-b'), false);

  // And a crafted link naming another organization is not a checkout at all.
  assert.equal(isResumableYCCheckout('org-b', 'deal-a'), false);
  assert.equal(isResumableYCCheckout(null, 'deal-a'), false);
  assert.equal(isResumableYCCheckout('org-a', ''), false);
});

test('nothing resumes without a checkout, and finishing clears it', () => {
  assert.equal(isResumableYCCheckout('org-a', 'deal-a'), false);

  markYCCheckoutStarted({ organization: 'org-a', redemption: 'deal-a' });
  clearYCDealPending();

  assert.equal(getYCCheckout(), undefined);
  assert.equal(isResumableYCCheckout('org-a', 'deal-a'), false);
});

test('a value from an older build is ignored rather than trusted', () => {
  localStorage.setItem('ycDealCheckoutOrganization', 'org-a');

  assert.equal(getYCCheckout(), undefined);
  assert.equal(isResumableYCCheckout('org-a', 'deal-a'), false);
});
