import { ErrorsPanel } from './errors-panel';
import { V1TaskEventType, V1TaskStatus, V1WorkflowType } from '@/lib/api';
import type {
  V1TaskEventList,
  V1TaskSummary,
  V1TaskSummaryList,
} from '@/lib/api';
import type { Decorator, Meta, StoryObj } from '@storybook/react-vite';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { http, HttpResponse } from 'msw';
import type { ReactNode } from 'react';
import { useState } from 'react';
import { expect, within } from 'storybook/test';

const TENANT_ID = '00000000-0000-4000-8000-000000000001';
const STANDALONE_TASK_ID = '00000000-0000-4000-8000-0000000000c1';
const DAG_RUN_ID = '00000000-0000-4000-8000-0000000000d1';
const THROWN_ERROR_RUN_ID = '00000000-0000-4000-8000-0000000000e1';

const minutesAgo = (minutes: number) =>
  new Date(Date.now() - minutes * 60_000).toISOString();

function failedRun(
  id: string,
  type: V1WorkflowType,
  displayName: string,
  errorMessage?: string,
): V1TaskSummary {
  const createdAt = minutesAgo(5);
  return {
    metadata: { id, createdAt, updatedAt: createdAt },
    createdAt,
    displayName,
    input: {},
    output: {},
    numSpawnedChildren: 0,
    status: V1TaskStatus.FAILED,
    errorMessage,
    taskExternalId: id,
    taskId: 1,
    taskInsertedAt: createdAt,
    tenantId: TENANT_ID,
    type,
    workflowId: '00000000-0000-4000-8000-0000000000f1',
    workflowRunExternalId: id,
  };
}

const failedRuns: V1TaskSummary[] = [
  // A standalone task that never reached a worker: its id is a task id, so
  // the reason lives only on the task's own events endpoint.
  failedRun(STANDALONE_TASK_ID, V1WorkflowType.TASK, 'standalone-task'),
  failedRun(DAG_RUN_ID, V1WorkflowType.DAG, 'dag-run'),
  failedRun(
    THROWN_ERROR_RUN_ID,
    V1WorkflowType.TASK,
    'thrown-error-task-with-a-long-generated-name-9f3b2c1d-4e5a-6b7c-8d9e-0f1a2b3c4d5e',
    'upstream returned 503',
  ),
];

const eventList = (
  eventType: V1TaskEventType,
  errorMessage = '',
): V1TaskEventList => ({
  rows: [
    {
      id: 1,
      taskId: '00000000-0000-4000-8000-000000000099',
      timestamp: minutesAgo(4),
      eventType,
      message: '',
      errorMessage,
    },
  ],
});

const base = '*/api/v1';

const handlers = [
  http.get(`${base}/control-plane/metadata`, () =>
    HttpResponse.json({}, { status: 404 }),
  ),
  http.get(`${base}/stable/tenants/:tenant/workflow-runs`, () =>
    HttpResponse.json({
      rows: failedRuns,
      pagination: { current_page: 1, num_pages: 1 },
    } satisfies V1TaskSummaryList),
  ),
  http.get(`${base}/stable/tasks/:task/task-events`, ({ params }) =>
    HttpResponse.json(
      params.task === STANDALONE_TASK_ID
        ? eventList(V1TaskEventType.SCHEDULING_TIMED_OUT)
        : ({ rows: [] } satisfies V1TaskEventList),
    ),
  ),
  http.get(`${base}/stable/workflow-runs/:run/task-events`, ({ params }) =>
    HttpResponse.json(
      params.run === DAG_RUN_ID
        ? eventList(V1TaskEventType.FAILED, 'dag step exploded')
        : ({ rows: [] } satisfies V1TaskEventList),
    ),
  ),
];

// The panel links each row to its run, so it renders inside a router.
function PanelHarness({ children }: { children: ReactNode }) {
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  const [router] = useState(() => {
    const rootRoute = createRootRoute();
    const overviewRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/tenants/$tenant/overview',
      component: () => <div className="w-[560px]">{children}</div>,
    });

    return createRouter({
      routeTree: rootRoute.addChildren([overviewRoute]),
      history: createMemoryHistory({
        initialEntries: [`/tenants/${TENANT_ID}/overview`],
      }),
    });
  });

  return (
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
}

const withHarness: Decorator = (Story) => (
  <PanelHarness>
    <Story />
  </PanelHarness>
);

const meta = {
  title: 'Pages/Overview/ErrorsPanel',
  component: ErrorsPanel,
  decorators: [withHarness],
  args: { tenantId: TENANT_ID, since: minutesAgo(24 * 60) },
  parameters: { msw: { handlers } },
} satisfies Meta<typeof ErrorsPanel>;

export default meta;
type Story = StoryObj<typeof meta>;

// Each row shows the reason from the source that actually holds it: the
// thrown error, the task's events for a standalone task, and the workflow
// run's events for a DAG.
export const FailureReasons: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);

    await expect(
      await canvas.findByText('Scheduling timed out'),
    ).toBeInTheDocument();
    await expect(
      await canvas.findByText('dag step exploded'),
    ).toBeInTheDocument();
    await expect(canvas.getByText('upstream returned 503')).toBeInTheDocument();
  },
};

// At the width the panel gets in the overview's two-column layout, a long run
// name must not push the error reason out of view.
export const LongRunNameKeepsErrorVisible: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const reason = await canvas.findByText('upstream returned 503');
    const scroller = reason.closest('.overflow-x-auto');

    await expect(scroller).not.toBeNull();
    await expect(scroller!.scrollWidth).toBe(scroller!.clientWidth);
    await expect(reason.getBoundingClientRect().right).toBeLessThanOrEqual(
      scroller!.getBoundingClientRect().right,
    );
  },
};
