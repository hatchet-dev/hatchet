import { ToolbarType } from '../data-table/toolbar-type';
import { Combobox } from './combobox';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { expect, fn, userEvent, within } from 'storybook/test';

let submitted: ReturnType<typeof fn>;

const statusOptions = [
  { label: 'Queued', value: 'QUEUED' },
  { label: 'Running', value: 'RUNNING' },
  { label: 'Succeeded', value: 'SUCCEEDED' },
  { label: 'Failed', value: 'FAILED' },
  { label: 'Cancelled', value: 'CANCELLED' },
];

function StatefulCombobox(args: React.ComponentProps<typeof Combobox>) {
  // Holds the selection the way a parent does, so the story stays interactive.
  const [values, setValues] = useState(() => [...(args.values ?? [])]);

  return (
    <Combobox
      {...args}
      values={values}
      setValues={(next) => {
        args.setValues(next);
        setValues([...next]);
      }}
    />
  );
}

const meta = {
  title: 'Molecules/Combobox',
  component: Combobox,
  args: {
    title: 'Status',
    type: ToolbarType.Checkbox,
    values: [],
    setValues: fn(),
    options: statusOptions,
  },
  argTypes: {
    // The other ToolbarType values are handled by the data table, not here.
    type: {
      control: 'select',
      options: [
        ToolbarType.Checkbox,
        ToolbarType.Radio,
        ToolbarType.KeyValue,
        ToolbarType.Array,
      ],
    },
    icon: { control: false },
    // Setting these turns off the built-in filtering of options.
    searchValue: { control: false },
    onSearchChange: { control: false },
  },
  render: (args) => (
    <StatefulCombobox
      key={`${args.type}:${JSON.stringify(args.values)}`}
      {...args}
    />
  ),
} satisfies Meta<typeof Combobox>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Checkbox: Story = {};

// Applied values show next to the title with their own remove buttons.
// Those are separate, named buttons beside the trigger (a button inside a
// button is invalid and unreachable), and removing a value does not open
// the options.
export const RemoveAppliedValue: Story = {
  args: {
    values: ['RUNNING', 'FAILED'],
  },
  play: async ({ args, canvasElement }) => {
    const canvas = within(canvasElement);
    const page = within(canvasElement.ownerDocument.body);

    await expect(canvasElement.querySelector('button button')).toBeNull();
    await userEvent.click(
      canvas.getByRole('button', { name: 'Remove Running' }),
    );

    await expect(args.setValues).toHaveBeenLastCalledWith(['FAILED']);
    await expect(page.queryByRole('dialog')).not.toBeInTheDocument();
    await expect(
      canvas.queryByRole('button', { name: 'Remove Running' }),
    ).not.toBeInTheDocument();
  },
};

// Callers render the combobox inside forms (for example the invite member
// modal); removing a value must not submit the surrounding form.
export const RemoveInsideForm: Story = {
  args: {
    values: ['RUNNING', 'FAILED'],
  },
  render: (args) => {
    const onSubmit = fn((e: React.FormEvent) => e.preventDefault());
    submitted = onSubmit;
    return (
      <form onSubmit={onSubmit}>
        <StatefulCombobox {...args} />
      </form>
    );
  },
  play: async ({ args, canvasElement }) => {
    const canvas = within(canvasElement);

    await userEvent.click(
      canvas.getByRole('button', { name: 'Remove Running' }),
    );

    await expect(args.setValues).toHaveBeenLastCalledWith(['FAILED']);
    await expect(submitted).not.toHaveBeenCalled();
  },
};

export const Radio: Story = {
  args: {
    type: ToolbarType.Radio,
    values: ['RUNNING'],
  },
};

// Each applied key/value filter has an icon-only remove button, found by an
// accessible name that says which filter it removes.
export const KeyValue: Story = {
  args: {
    title: 'Metadata',
    type: ToolbarType.KeyValue,
    options: undefined,
    values: ['env:production', 'region:eu'],
  },
  play: async ({ args, canvasElement }) => {
    const canvas = within(canvasElement);
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.click(canvas.getByRole('button', { name: /Metadata/ }));
    const popover = within(await page.findByRole('dialog'));
    await userEvent.click(
      popover.getByRole('button', { name: 'Remove env:production' }),
    );

    await expect(args.setValues).toHaveBeenLastCalledWith(['region:eu']);
  },
};

export const ArrayInput: Story = {
  args: {
    title: 'Worker IDs',
    type: ToolbarType.Array,
    options: undefined,
  },
};
