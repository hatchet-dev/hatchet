import { columns } from './scheduled-runs-columns';
import { DataTable } from '@/components/v1/molecules/data-table/data-table';
import { ScheduledWorkflowsMethod } from '@/lib/api';
import type { ScheduledWorkflows } from '@/lib/api';
import type { Meta, StoryObj } from '@storybook/react-vite';
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import type { PaginationState } from '@tanstack/react-table';
import { useState } from 'react';
import { expect, fn, userEvent, within } from 'storybook/test';

const TENANT_ID = '00000000-0000-4000-8000-000000000001';
const SCHEDULED_RUN_ID = 'b0000000-0000-4000-8000-000000000002';
const createdAt = '2026-01-01T00:00:00Z';

const scheduledRun: ScheduledWorkflows = {
  metadata: { id: SCHEDULED_RUN_ID, createdAt, updatedAt: createdAt },
  tenantId: TENANT_ID,
  workflowVersionId: 'a0000000-0000-4000-8000-000000000001',
  workflowId: 'a0000000-0000-4000-8000-000000000001',
  workflowName: 'nightly-report',
  triggerAt: '2026-12-31T00:00:00Z',
  method: ScheduledWorkflowsMethod.API,
};

function ScheduledRunsTable(props: {
  onRowClick: (row: ScheduledWorkflows) => void;
}) {
  const [pagination, setPagination] = useState<PaginationState>({
    pageIndex: 0,
    pageSize: 50,
  });
  return (
    <DataTable
      columns={columns({
        tenantId: TENANT_ID,
        onDeleteClick: fn(),
        onRescheduleClick: fn(),
        onTriggerClick: fn(),
        selectedAdditionalMetaJobId: null,
        handleSetSelectedAdditionalMetaJobId: fn(),
        onRowClick: props.onRowClick,
        canWrite: true,
      })}
      data={[scheduledRun]}
      pagination={pagination}
      setPagination={setPagination}
      pageCount={1}
    />
  );
}

// The cells link to workflows, so the table renders inside a router.
function ScheduledRunsHarness(props: {
  onRowClick: (row: ScheduledWorkflows) => void;
}) {
  const [router] = useState(() =>
    createRouter({
      routeTree: createRootRoute({
        component: () => <ScheduledRunsTable {...props} />,
      }),
      history: createMemoryHistory({ initialEntries: ['/'] }),
    }),
  );
  return <RouterProvider router={router} />;
}

const meta = {
  title: 'Pages/ScheduledRuns/Columns',
  component: ScheduledRunsHarness,
  args: { onRowClick: fn() },
} satisfies Meta<typeof ScheduledRunsHarness>;

export default meta;
type Story = StoryObj<typeof meta>;

// A scheduled run's details open from its id with the keyboard as well as
// with a click.
export const OpenScheduledRunWithKeyboard: Story = {
  play: async ({ args, canvasElement }) => {
    const canvas = within(canvasElement);

    (await canvas.findByRole('button', { name: SCHEDULED_RUN_ID })).focus();
    await userEvent.keyboard('{Enter}');

    await expect(args.onRowClick).toHaveBeenCalledWith(scheduledRun);
  },
};
