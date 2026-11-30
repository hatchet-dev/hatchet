import JsonSchemaForm, { type JsonSchemaFormHandle } from './json-schema-form';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { type ComponentProps, useRef, useState } from 'react';
import { expect, fn } from 'storybook/test';

const meta = {
  title: 'Molecules/JsonSchemaForm',
  component: JsonSchemaForm,
  args: {
    initialValue: {},
    onChange: fn(),
  },
  render: (args) => (
    <JsonSchemaForm
      key={JSON.stringify([args.schema, args.initialValue])}
      {...args}
    />
  ),
  decorators: [
    (Story) => (
      <div className="max-w-xl">
        <Story />
      </div>
    ),
  ],
} satisfies Meta<typeof JsonSchemaForm>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Primitives: Story = {
  args: {
    schema: {
      type: 'object',
      required: ['email'],
      properties: {
        email: { type: 'string', format: 'email', title: 'Email' },
        name: { type: 'string', title: 'Name' },
        retries: { type: 'integer', minimum: 0, maximum: 10, default: 3 },
        dryRun: { type: 'boolean', title: 'Dry run', default: false },
      },
    },
  },
};

export const EnumsAndDates: Story = {
  args: {
    schema: {
      type: 'object',
      properties: {
        priority: {
          type: 'string',
          enum: ['low', 'medium', 'high'],
          default: 'medium',
        },
        scheduledAt: { type: 'string', format: 'date-time' },
      },
    },
  },
};

export const NestedAndArrays: Story = {
  args: {
    schema: {
      type: 'object',
      properties: {
        customer: {
          type: 'object',
          title: 'Customer',
          properties: {
            id: { type: 'string' },
            tier: { type: 'string', enum: ['free', 'pro', 'enterprise'] },
          },
        },
        items: {
          type: 'array',
          title: 'Items',
          items: {
            type: 'object',
            properties: {
              sku: { type: 'string' },
              quantity: { type: 'integer', minimum: 1, default: 1 },
            },
          },
        },
      },
    },
    initialValue: {
      customer: { id: 'cus_123', tier: 'pro' },
      items: [{ sku: 'SKU-1', quantity: 2 }],
    },
  },
};

function ValidateHarness(props: ComponentProps<typeof JsonSchemaForm>) {
  const ref = useRef<JsonSchemaFormHandle>(null);
  const [result, setResult] = useState<string>();

  return (
    <>
      <JsonSchemaForm ref={ref} {...props} />
      <button
        type="button"
        onClick={() => setResult(ref.current?.validate() ? 'valid' : 'invalid')}
      >
        Validate
      </button>
      {result && <output>{result}</output>}
    </>
  );
}

export const ValidateOnDemand: Story = {
  args: {
    schema: {
      type: 'object',
      required: ['name'],
      properties: { name: { type: 'string', minLength: 1 } },
    },
  },
  render: (args) => <ValidateHarness {...args} />,
  play: async ({ canvas, userEvent }) => {
    const validate = canvas.getByRole('button', { name: 'Validate' });

    // an untouched required field still fails, and its error is shown
    await userEvent.click(validate);
    await expect(await canvas.findByRole('status')).toHaveTextContent(
      'invalid',
    );
    await expect(canvas.getByText('Required')).toBeVisible();

    await userEvent.type(canvas.getByRole('textbox', { name: /name/i }), 'a');
    await userEvent.click(validate);
    await expect(canvas.getByRole('status')).toHaveTextContent(/^valid$/);
  },
};
