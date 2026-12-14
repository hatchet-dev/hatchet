// The globals must exist before react-dom loads, so every import below is
// dynamic.
import assert from 'node:assert/strict';
import { test } from 'node:test';

const { JSDOM } = await import('jsdom');

const dom = new JSDOM('<!doctype html><html><body></body></html>', {
  url: 'http://localhost/',
});

for (const [name, value] of Object.entries({
  window: dom.window,
  document: dom.window.document,
  navigator: dom.window.navigator,
  IS_REACT_ACT_ENVIRONMENT: true,
})) {
  Object.defineProperty(globalThis, name, { value, configurable: true });
}

const { act, createElement } = await import('react');
const { createRoot } = await import('react-dom/client');
const { Calendar } = await import('./calendar');

const instant = new Date('2026-12-14T23:30:00Z');

function render(timeZone: string) {
  const container = document.createElement('div');
  const root = createRoot(container);
  act(() => {
    root.render(
      createElement(Calendar, {
        mode: 'single',
        timeZone,
        selected: instant,
        today: instant,
        defaultMonth: instant,
      }),
    );
  });
  const day = (attribute: string) =>
    [...container.querySelectorAll(`td[${attribute}]`)].map((td) =>
      td.getAttribute('data-day'),
    );
  const days = { selected: day('data-selected'), today: day('data-today') };
  act(() => root.unmount());
  return days;
}

test('selected and today follow the timeZone prop, not the runtime zone', () => {
  assert.deepEqual(render('Asia/Tokyo'), {
    selected: ['2026-12-15'],
    today: ['2026-12-15'],
  });
  assert.deepEqual(render('America/New_York'), {
    selected: ['2026-12-14'],
    today: ['2026-12-14'],
  });
});
