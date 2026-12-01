import { LogViewer } from './log-viewer';
import { V1LogLineLevel } from '@/lib/api';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, userEvent, within } from 'storybook/test';

const RUN_ID = '00000000-0000-4000-8000-0000000000b2';
const minutesAgo = (minutes: number) =>
  new Date(Date.now() - minutes * 60_000).toISOString();

const meta = {
  title: 'Logging/LogViewer',
  component: LogViewer,
  args: {
    logs: [
      {
        timestamp: minutesAgo(3),
        line: 'charging card for order 1042',
        level: V1LogLineLevel.INFO,
        taskExternalId: RUN_ID,
        taskDisplayName: 'charge-card',
      },
    ],
    showTaskName: true,
    onViewRun: fn(),
  },
  render: (args) => (
    <div className="h-[400px]">
      <LogViewer {...args} />
    </div>
  ),
} satisfies Meta<typeof LogViewer>;

export default meta;
type Story = StoryObj<typeof meta>;

// Every click target in the log table also works from the keyboard: the
// timestamp format toggle, the task name, and expanding a log line.
export const KeyboardActions: Story = {
  play: async ({ args, canvasElement }) => {
    const canvas = within(canvasElement);

    const relativeTime = await canvas.findByText(/minutes? ago/);
    canvas.getByRole('button', { name: 'Timestamp' }).focus();
    await userEvent.keyboard('{Enter}');
    await expect(relativeTime).not.toBeInTheDocument();

    canvas.getByRole('button', { name: 'charge-card' }).focus();
    await userEvent.keyboard('{Enter}');
    await expect(args.onViewRun).toHaveBeenCalledWith(RUN_ID);

    const line = canvas.getByRole('button', {
      name: /charging card for order 1042/,
    });
    line.focus();
    await userEvent.keyboard('{Enter}');
    await expect(line).toHaveAttribute('aria-expanded', 'true');
  },
};

// A log line with its own controls (error details, fields, a link) is not
// itself exposed as a button: a button's children are presentational, so
// those controls would disappear for assistive technology.
export const LineWithControlsKeepsThemReachable: Story = {
  args: {
    logs: [
      {
        timestamp: minutesAgo(1),
        line: 'charge failed',
        level: V1LogLineLevel.ERROR,
        error: 'card_declined: insufficient funds',
      },
    ],
    showTaskName: false,
  },
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText('charge failed');

    await expect(
      canvasElement.querySelector('[role="button"] button, [role="button"] a'),
    ).toBeNull();
  },
};
