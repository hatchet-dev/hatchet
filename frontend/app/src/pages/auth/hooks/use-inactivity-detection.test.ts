// Renders the real hook under jsdom with React's own act and node:test's
// mock timers. The globals must exist before react-dom loads, so every
// import below is dynamic.
import assert from 'node:assert/strict';
import { mock, test } from 'node:test';

// eslint-disable-next-line import/no-extraneous-dependencies -- test-only DOM; never bundled
const { JSDOM } = await import('jsdom');

const dom = new JSDOM('<!doctype html><html><body></body></html>', {
  url: 'http://localhost/',
});

for (const [name, value] of Object.entries({
  window: dom.window,
  document: dom.window.document,
  navigator: dom.window.navigator,
  Event: dom.window.Event,
  IS_REACT_ACT_ENVIRONMENT: true,
})) {
  Object.defineProperty(globalThis, name, { value, configurable: true });
}

const React = (await import('react')).default;
const { act } = await import('react');
const { createRoot } = await import('react-dom/client');
const { useInactivityDetection } = await import('./use-inactivity-detection');

function Probe(props: { timeoutMs: number; onInactive: () => void }) {
  useInactivityDetection({ ...props, throttleMs: 1000 });
  return null;
}

test('activity still resets the timer after the timeout setting changes', () => {
  mock.timers.enable({ apis: ['setTimeout'] });
  const onInactive = mock.fn();
  const container = document.createElement('div');
  const root = createRoot(container);

  try {
    act(() => {
      root.render(React.createElement(Probe, { timeoutMs: 5000, onInactive }));
    });

    // Activity opens a throttle window; the setting changes inside it.
    document.dispatchEvent(new Event('mousemove'));
    act(() => {
      root.render(React.createElement(Probe, { timeoutMs: 3000, onInactive }));
    });

    // Keep the user active for longer than the timeout.
    for (let i = 0; i < 4; i++) {
      mock.timers.tick(1500);
      document.dispatchEvent(new Event('mousemove'));
    }

    assert.equal(onInactive.mock.callCount(), 0);

    mock.timers.tick(3000);
    assert.equal(onInactive.mock.callCount(), 1);
  } finally {
    act(() => {
      root.unmount();
    });
    mock.timers.reset();
  }
});
