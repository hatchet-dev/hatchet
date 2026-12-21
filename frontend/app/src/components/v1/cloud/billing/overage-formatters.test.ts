import { formatOverageRate } from './overage-formatters';
import assert from 'node:assert/strict';
import { describe, it } from 'node:test';

describe('formatOverageRate', () => {
  it('scales sub-dollar per-unit prices to 1K/1M units', () => {
    assert.deepEqual(formatOverageRate(0.00003, 1), {
      price: '$30',
      units: '1M',
    });
    assert.deepEqual(formatOverageRate(0.000005, 1), {
      price: '$5',
      units: '1M',
    });
    assert.deepEqual(formatOverageRate(0.0015, 1), {
      price: '$1.5',
      units: '1K',
    });
  });

  it('keeps prices of at least a dollar as is', () => {
    assert.deepEqual(formatOverageRate(10, 1), { price: '$10', units: '1' });
    assert.deepEqual(formatOverageRate(10, 1_000_000), {
      price: '$10',
      units: '1M',
    });
  });

  it('keeps every significant digit of the unit count', () => {
    assert.deepEqual(formatOverageRate(5, 1234), {
      price: '$5',
      units: '1.234K',
    });
    assert.deepEqual(formatOverageRate(0.003, 1234), {
      price: '$3',
      units: '1.234M',
    });
  });

  it('leaves zero and negative prices unscaled', () => {
    assert.deepEqual(formatOverageRate(0, 1), { price: '$0', units: '1' });
    assert.deepEqual(formatOverageRate(-5, 1), { price: '-$5', units: '1' });
  });
});
