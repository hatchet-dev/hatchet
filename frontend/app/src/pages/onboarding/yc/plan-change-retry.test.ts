import { RETRY_WINDOW_MS, nextRetryDelay } from './plan-change-retry';
import assert from 'node:assert/strict';
import { test } from 'node:test';

test('the wait backs off and stays inside the window', () => {
  assert.equal(nextRetryDelay(0, 0), 2000);
  assert.equal(nextRetryDelay(1, 2000), 4000);
  assert.equal(nextRetryDelay(2, 6000), 8000);
  assert.equal(nextRetryDelay(3, 14_000), 15_000);

  // The longest wait repeats rather than growing without bound.
  assert.equal(nextRetryDelay(9, 29_000), 15_000);
});

test('it stops rather than answering after the window has closed', () => {
  // 50s gone, a 15s wait would land at 65s.
  assert.equal(nextRetryDelay(5, 50_000), undefined);

  assert.equal(nextRetryDelay(0, RETRY_WINDOW_MS), undefined);
  assert.equal(nextRetryDelay(0, RETRY_WINDOW_MS - 1000), undefined);

  // A wait that lands exactly on the window is still worth making.
  assert.equal(nextRetryDelay(0, RETRY_WINDOW_MS - 2000), 2000);
});

test('it refuses nonsense rather than scheduling on it', () => {
  assert.equal(nextRetryDelay(-1, 0), undefined);
  assert.equal(nextRetryDelay(0, -1), undefined);
});
