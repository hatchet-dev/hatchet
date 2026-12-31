// Renders the real form under jsdom with React's own act. The globals must
// exist before react-dom loads, so the imports that need them are dynamic.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import type { ReactElement } from 'react';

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
const { default: JsonSchemaForm } = await import('./json-schema-form');

const INLINE = '`a` *b* _c_ [d](https://example.com) <b>e</b> &amp; \\* %2 é';
const FENCE = '\n\n~~~js title="f"\ng\n~~~\n';

function render(element: ReactElement) {
  const container = document.createElement('div');
  act(() => createRoot(container).render(element));
  return container;
}

const renderForm = (properties: object, initialValue: object = {}) =>
  render(
    createElement(JsonSchemaForm, {
      schema: { type: 'object', properties },
      initialValue,
      onChange: () => {},
    }),
  );

// `text` is the whole message; the only markup is the message's own emphasis
function assertMessage(
  message: Element | null,
  text: string,
  markup: string[],
) {
  assert.equal(message?.textContent, text);
  assert.deepEqual(
    [...message.querySelectorAll('a, b, code, em, pre, strong')].map(
      (element) => element.localName,
    ),
    markup,
  );
}

for (const [kind, text] of Object.entries({ inline: INLINE, fence: FENCE })) {
  test(`a map key with ${kind} markdown is shown as plain text`, () => {
    const form = renderForm(
      { fields: { type: 'object', additionalProperties: true } },
      { fields: { [text]: [] } },
    );

    assertMessage(
      form.querySelector('.unsupported-field p'),
      `Unsupported field schema for field root_fields_${text}: Missing items definition.`,
      ['strong', 'em'],
    );
  });

  test(`a type with ${kind} markdown is shown as plain text`, () => {
    const form = renderForm({ field: { type: text } });

    assertMessage(
      form.querySelector('.unsupported-field p'),
      `Unsupported field schema for field root_field: Unknown field type ${text}.`,
      ['strong', 'em'],
    );
  });
}

test('a file name and type with markdown are shown as plain text', () => {
  // `;` and `=` delimit the parameters of a data URL, so the name has neither
  const name = '*a* [b](https://example.com)\n\n~~~js\nc\n~~~\n';
  const type = '_d_ <b>e</b>';
  const form = renderForm(
    { file: { type: 'string', format: 'data-url' } },
    { file: `data:${type};name=${encodeURI(name)};base64,AA==` },
  );

  assertMessage(
    form.querySelector('.file-info li'),
    `${name} (${type}, 1 bytes)`,
    ['strong'],
  );
});

test('messages that are not markdown keep their parameters unescaped', () => {
  const form = renderForm({ [INLINE]: { type: 'string', deprecated: true } });

  assert.equal(
    form.querySelector('label')?.textContent,
    `${INLINE} (deprecated)`,
  );
});

test('a property named like a ui option does not set that option', () => {
  const form = renderForm({
    field: {
      type: 'object',
      description: '*text*',
      properties: {
        'ui:enableMarkdownInDescription': {
          type: 'array',
          items: { type: 'string' },
        },
      },
    },
  });

  assertMessage(form.querySelector('.field-description'), '*text*', []);
});
