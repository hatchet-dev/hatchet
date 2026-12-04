import { SegmentedControl } from './segmented-control';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { expect, fn, userEvent } from 'storybook/test';

const options = [
  { value: 'relative', label: 'Relative' },
  { value: 'absolute', label: 'Absolute' },
];

const meta = {
  title: 'UI/SegmentedControl',
  component: SegmentedControl<string>,
  args: {
    options,
    value: 'relative',
    onChange: fn(),
    'aria-label': 'Timestamps',
    disabled: false,
  },
  argTypes: {
    disabled: { control: 'boolean' },
  },
  decorators: [
    (Story) => (
      <div className="w-56">
        <Story />
      </div>
    ),
  ],
  render: function Render(args) {
    const [value, setValue] = useState(args.value);
    return (
      <SegmentedControl
        {...args}
        value={value}
        onChange={(next) => {
          setValue(next);
          args.onChange(next);
        }}
      />
    );
  },
} satisfies Meta<typeof SegmentedControl<string>>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Default: Story = {
  play: async ({ canvas, args }) => {
    const relative = canvas.getByRole('button', { name: 'Relative' });
    const absolute = canvas.getByRole('button', { name: 'Absolute' });
    await expect(relative).toHaveAttribute('aria-pressed', 'true');

    await userEvent.click(absolute);
    await expect(args.onChange).toHaveBeenCalledWith('absolute');
    await expect(absolute).toHaveAttribute('aria-pressed', 'true');
    await expect(relative).toHaveAttribute('aria-pressed', 'false');
  },
};

export const KeyboardSelection: Story = {
  play: async ({ canvas, args }) => {
    await userEvent.tab();
    await expect(
      canvas.getByRole('button', { name: 'Relative' }),
    ).toHaveFocus();

    await userEvent.tab();
    await userEvent.keyboard('{Enter}');
    await expect(args.onChange).toHaveBeenCalledWith('absolute');
    await expect(
      canvas.getByRole('button', { name: 'Absolute' }),
    ).toHaveAttribute('aria-pressed', 'true');
  },
};

export const ThreeOptions: Story = {
  args: {
    options: [
      { value: 'compact', label: 'Compact' },
      { value: 'default', label: 'Default' },
      { value: 'comfortable', label: 'Comfortable' },
    ],
    value: 'default',
    'aria-label': 'Density',
  },
};

export const Disabled: Story = {
  args: {
    disabled: true,
  },
  play: async ({ canvas, args }) => {
    const absolute = canvas.getByRole('button', { name: 'Absolute' });
    await expect(absolute).toBeDisabled();
    await userEvent.click(absolute, { pointerEventsCheck: 0 });
    await expect(args.onChange).not.toHaveBeenCalled();
    await expect(absolute).toHaveAttribute('aria-pressed', 'false');
  },
};
