import { NotificationsMenu } from './notifications';
import type { Notification } from '@/hooks/notifications';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { fn } from 'storybook/test';

const statusPageUrl = 'https://status.example.com';

const outage: Notification = {
  color: 'red',
  shortTitle: 'Outage',
  title: 'Tasks are not being scheduled in us-west-2',
  message:
    "We've identified the root cause and are rolling out a fix. Next update by 16:30 UTC.",
  timestamp: '2026-01-01T16:00:00Z',
  dismissKey: 'incident:outage:1',
  statusPageUrl,
};

const degraded: Notification = {
  color: 'yellow',
  shortTitle: 'Degraded service',
  title: 'Increased latency for some customers in us-west-2',
  message: 'We are investigating increased scheduling latency.',
  timestamp: '2026-01-01T15:00:00Z',
  dismissKey: 'incident:degraded:1',
  statusPageUrl,
};

const maintenance: Notification = {
  color: 'blue',
  shortTitle: 'Maintenance',
  title: 'Scheduled maintenance across all regions, including dedicated shards',
  message:
    'We will perform scheduled maintenance across all regions, including dedicated environments, on Saturday from 19:00 to 21:00 UTC.\n\nYou may see a brief interruption of up to one minute at some point during this window. Workloads will retry automatically, though scheduling may be delayed during this time. No action is required.',
  timestamp: '2026-01-01T14:00:00Z',
  dismissKey: 'incident:maintenance:1',
  statusPageUrl,
};

const resourceLimit: Notification = {
  color: 'yellow',
  shortTitle: 'Resource limit',
  title: 'Approaching the task run limit',
  message: 'This tenant has used 80% of its daily task runs.',
  timestamp: '2026-01-01T13:00:00Z',
  dismissKey: 'tenant:example:task-runs:warn',
  url: '/tenants/example/tenant-settings/billing',
};

const invite: Notification = {
  color: 'green',
  shortTitle: 'Invite',
  title: 'Invite to join Production',
  message: 'You have 1 pending invite awaiting your response.',
  timestamp: '2026-01-01T12:00:00Z',
  onClick: fn(),
};

const meta = {
  title: 'Molecules/NotificationsMenu',
  component: NotificationsMenu,
  args: {
    notifications: [outage, degraded, maintenance, resourceLimit, invite],
    userEmail: 'user@example.com',
    onDismiss: fn(),
    onNavigate: fn(),
  },
  render: function Render(args) {
    const [dismissedKeys, setDismissedKeys] = useState<string[]>([]);

    return (
      <div className="flex min-h-96 items-start justify-end">
        <NotificationsMenu
          {...args}
          notifications={args.notifications.filter(
            ({ dismissKey }) =>
              !dismissKey || !dismissedKeys.includes(dismissKey),
          )}
          onDismiss={(dismissKey) => {
            args.onDismiss(dismissKey);
            setDismissedKeys((keys) => [...keys, dismissKey]);
          }}
        />
      </div>
    );
  },
} satisfies Meta<typeof NotificationsMenu>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Default: Story = {};

export const SingleIncident: Story = {
  args: { notifications: [maintenance] },
};

export const VeryLongMessage: Story = {
  args: {
    notifications: [
      {
        ...maintenance,
        message: Array.from(
          { length: 20 },
          (_, i) => `Update ${i + 1}. ${maintenance.message}`,
        ).join('\n\n'),
      },
    ],
  },
};
