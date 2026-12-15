const usd = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  minimumFractionDigits: 0,
  maximumFractionDigits: 2,
});

const compactCount = new Intl.NumberFormat('en-US', {
  notation: 'compact',
  maximumSignificantDigits: 21,
});

export function formatOverageRate(price: number, units: number) {
  while (price > 0 && price < 1) {
    price *= 1000;
    units *= 1000;
  }
  return { price: usd.format(price), units: compactCount.format(units) };
}
