import { TimelineLabels } from './trace-timeline-labels';
import type { FlatSpanRow } from './trace-timeline-utils';
import { OtelStatusCode } from '@/lib/api';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, userEvent, within } from 'storybook/test';

const parentRow: FlatSpanRow = {
  kind: 'span',
  rowKey: 'span-parent',
  span: {
    spanId: 'parent',
    spanName: 'agent.run',
    statusCode: OtelStatusCode.OK,
    durationNs: 120_000_000,
    createdAt: '2026-01-01T00:00:00Z',
    children: [],
  },
  depth: 0,
  isLastChild: true,
  connectorFlags: [],
  hasChildren: true,
  isExpanded: false,
  matchesFilter: true,
  isContextOnly: false,
};

const meta = {
  title: 'Runs/Trace/TimelineLabels',
  component: TimelineLabels,
  args: {
    flatRows: [parentRow],
    selectedDescendantIds: new Set<string>(),
    hoveredRowKey: null,
    onRowHover: fn(),
    onShowMore: fn(),
    toggleExpand: fn(),
    expandOnly: fn(),
  },
  render: (args) => (
    <div className="w-80">
      <TimelineLabels {...args} />
    </div>
  ),
} satisfies Meta<typeof TimelineLabels>;

export default meta;
type Story = StoryObj<typeof meta>;

// The expand control is an icon-only chevron, so it carries an accessible
// name and reports whether the span's children are shown.
export const ExpandSpanByName: Story = {
  play: async ({ args, canvasElement }) => {
    const canvas = within(canvasElement);
    const toggle = canvas.getByRole('button', { name: 'Expand' });

    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await userEvent.click(toggle);

    await expect(args.toggleExpand).toHaveBeenCalledWith('span-parent');
  },
};
