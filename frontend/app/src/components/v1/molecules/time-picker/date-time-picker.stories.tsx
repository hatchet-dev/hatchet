import { DateTimePicker } from './date-time-picker';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { expect, fn, userEvent, within } from 'storybook/test';

const meta = {
  title: 'Molecules/DateTimePicker',
  component: DateTimePicker,
  args: {
    label: 'After',
    date: new Date(2026, 11, 10, 9, 30, 15),
    setDate: fn(),
    onBlockedDate: fn(),
    triggerClassName: 'w-full min-w-0',
  },
  argTypes: {
    date: { control: 'date' },
    retentionPeriod: { control: 'text' },
  },
  decorators: [
    (Story) => (
      <div className="w-72">
        <Story />
      </div>
    ),
  ],
  render: function Render(args) {
    const [date, setDate] = useState(
      args.date === undefined ? undefined : new Date(args.date),
    );
    return (
      <DateTimePicker
        {...args}
        date={date}
        setDate={(next) => {
          setDate(next);
          args.setDate(next);
        }}
      />
    );
  },
} satisfies Meta<typeof DateTimePicker>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Default: Story = {
  play: async ({ canvas, canvasElement, args }) => {
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.click(canvas.getByRole('button', { name: /^After:/ }));
    await userEvent.click(
      await page.findByRole('button', { name: /December 12th, 2026/ }),
    );

    await expect(args.setDate).toHaveBeenLastCalledWith(
      new Date(2026, 11, 12, 9, 30, 15),
    );
    await expect(
      canvas.getByRole('button', { name: /^After:/ }),
    ).toHaveTextContent('December 12th, 2026 09:30:15');
  },
};

export const Empty: Story = {
  args: {
    date: undefined,
  },
  play: async ({ canvas }) => {
    await expect(canvas.getByRole('button')).toHaveTextContent(/^After$/);
  },
};

const DAY_MS = 24 * 60 * 60 * 1000;

export const WithRetention: Story = {
  args: {
    date: new Date(Date.now() - DAY_MS),
    retentionPeriod: '720h',
  },
  play: async ({ canvas, canvasElement, args }) => {
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.click(canvas.getByRole('button', { name: /^After:/ }));
    await expect(
      await page.findByText(/outside your 30 days retention/),
    ).toBeInTheDocument();

    const previous = page.getByRole('button', { name: /previous month/i });
    await userEvent.click(previous);
    await userEvent.click(previous);

    // Scoped to the calendar: the trigger button names the selected date, so
    // on the second of a month it is itself a "1st" and matching the whole
    // document clicks the trigger instead of a day.
    const calendar = within(page.getByRole('grid'));
    const [firstDay] = calendar.getAllByRole('button', { name: /\b1st\b/ });
    await userEvent.click(firstDay);

    await expect(args.onBlockedDate).toHaveBeenCalled();
    await expect(args.setDate).not.toHaveBeenCalled();
  },
};
