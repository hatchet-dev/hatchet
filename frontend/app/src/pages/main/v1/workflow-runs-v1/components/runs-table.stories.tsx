import { TaskRunActionButton } from '../../task-runs-v1/actions';
import { RunsProvider } from '../hooks/runs-provider';
import { RunsTable } from './runs-table';
import {
  loadingHandlers,
  runsHandlers,
  STORY_TENANT_ID,
} from './runs-table.fixtures';
import { SidePanel } from '@/components/v1/nav/side-panel';
import { Toaster } from '@/components/v1/ui/toaster';
import { RefetchIntervalProvider } from '@/contexts/refetch-interval-context';
import { SidePanelProvider } from '@/hooks/use-side-panel';
import { AppContextProvider } from '@/providers/app-context';
import { UserUniverseProvider } from '@/providers/user-universe';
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
import { expect, userEvent, within } from 'storybook/test';

// RunsTable reads the tenant from the route and keeps its filters in the URL,
// so it runs inside a real router on an in-memory history.
function RunsPageHarness({
  children,
  width,
}: {
  children: ReactNode;
  width?: number;
}) {
  // A client per story, so one variant's cached runs never show in another.
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: { queries: { retry: false } },
      }),
  );
  const [router] = useState(() => {
    const rootRoute = createRootRoute();
    // Nested like the app's routes, so components that read the tenant from
    // the tenant route (such as the run detail side panel) find a match.
    const tenantRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/tenants/$tenant',
    });
    const runsRoute = createRoute({
      getParentRoute: () => tenantRoute,
      path: 'runs',
      component: () => (
        <UserUniverseProvider>
          <AppContextProvider>
            <SidePanelProvider>
              <RefetchIntervalProvider>
                <div className="h-[860px]" style={{ width }}>
                  {children}
                </div>
              </RefetchIntervalProvider>
            </SidePanelProvider>
          </AppContextProvider>
        </UserUniverseProvider>
      ),
    });

    return createRouter({
      routeTree: rootRoute.addChildren([tenantRoute.addChildren([runsRoute])]),
      history: createMemoryHistory({
        initialEntries: [`/tenants/${STORY_TENANT_ID}/runs`],
      }),
    });
  });

  return (
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
}

const withRunsPage: Decorator = (Story, context) => (
  <RunsPageHarness width={context.parameters.harnessWidth}>
    <Story />
  </RunsPageHarness>
);

const meta = {
  title: 'Pages/Runs/RunsTable',
  component: RunsTable,
  decorators: [withRunsPage],
  render: () => (
    <RunsProvider tableKey="workflow-runs-story">
      <RunsTable />
    </RunsProvider>
  ),
  parameters: {
    msw: { handlers: runsHandlers(60) },
  },
} satisfies Meta<typeof RunsTable>;

export default meta;
type Story = StoryObj<typeof meta>;

// The toolbar renders many times while runs load; each render must still
// show its actions once.
export const WithRuns: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findAllByText(/process-order-\d+/);

    await expect(
      canvas.getAllByRole('button', { name: 'Trigger Run' }),
    ).toHaveLength(1);
    // The bulk actions are icon-only, so they need accessible names.
    await expect(
      canvas.getByRole('button', { name: 'Replay' }),
    ).toBeInTheDocument();
    await expect(
      canvas.getByRole('button', { name: 'Cancel' }),
    ).toBeInTheDocument();
  },
};

export const Empty: Story = {
  parameters: {
    msw: { handlers: runsHandlers(0) },
  },
};

export const Loading: Story = {
  parameters: {
    msw: { handlers: loadingHandlers() },
  },
};

// Below the 900px container breakpoint the sidebar stacks above the table.
export const NarrowWidth: Story = {
  parameters: {
    harnessWidth: 760,
  },
};

const tenantWideRunRequests: string[] = [];

// The run detail page wraps its cancel and replay buttons in an actions-only
// provider. It must not fetch or poll the tenant-wide runs list, count or
// metrics, which only a runs table needs.
export const ActionsOnlyProvider: Story = {
  render: () => (
    <RunsProvider tableKey="actions-only-story" actionsOnly>
      <TaskRunActionButton
        actionType="cancel"
        paramOverrides={{
          externalIds: ['00000000-0000-4000-8000-000000000001'],
        }}
        disabled={false}
        showModal={false}
        showLabel
      />
    </RunsProvider>
  ),
  parameters: {
    msw: {
      handlers: [
        http.get(
          '*/api/v1/stable/tenants/:tenant/:resource',
          ({ request, params }) => {
            tenantWideRunRequests.push(request.url);
            return params.resource === 'task-metrics'
              ? HttpResponse.json([])
              : HttpResponse.json({ rows: [] });
          },
        ),
        http.get(
          '*/api/v1/stable/tenants/:tenant/workflow-runs/count',
          ({ request }) => {
            tenantWideRunRequests.push(request.url);
            return HttpResponse.json({ count: 0 });
          },
        ),
        ...runsHandlers(0),
      ],
    },
  },
  play: async ({ canvasElement }) => {
    tenantWideRunRequests.length = 0;
    const canvas = within(canvasElement);

    await expect(
      await canvas.findByRole('button', { name: 'Cancel' }),
    ).toBeInTheDocument();
    // Long enough for the initial fetches to have gone out.
    await new Promise((resolve) => setTimeout(resolve, 1500));

    await expect(tenantWideRunRequests).toEqual([]);
  },
};

const unhandledRejections: unknown[] = [];
const recordUnhandledRejection = (event: PromiseRejectionEvent) => {
  unhandledRejections.push(event.reason);
  // Recorded for the assertion below rather than failing the run here.
  event.preventDefault();
};

// A rejected cancel is reported to the user once, as an error toast, and
// does not also escape as an unhandled promise rejection.
export const FailedCancelReportsOnce: Story = {
  render: () => (
    <>
      <RunsProvider tableKey="failed-cancel-story" actionsOnly>
        <TaskRunActionButton
          actionType="cancel"
          paramOverrides={{
            externalIds: ['00000000-0000-4000-8000-000000000001'],
          }}
          disabled={false}
          showModal={false}
          showLabel
        />
      </RunsProvider>
      <Toaster />
    </>
  ),
  parameters: {
    msw: {
      handlers: [
        http.post('*/api/v1/stable/tenants/:tenant/tasks/cancel', () =>
          HttpResponse.json(
            { errors: [{ description: 'Run is already finished' }] },
            { status: 400 },
          ),
        ),
        ...runsHandlers(0),
      ],
    },
  },
  play: async ({ canvasElement }) => {
    unhandledRejections.length = 0;
    window.addEventListener('unhandledrejection', recordUnhandledRejection);
    try {
      const canvas = within(canvasElement);
      await userEvent.click(
        await canvas.findByRole('button', { name: 'Cancel' }),
      );

      await expect(
        await canvas.findByText('Run is already finished'),
      ).toBeInTheDocument();
      // Rejections are reported asynchronously after the promise settles.
      await new Promise((resolve) => setTimeout(resolve, 500));
      await expect(unhandledRejections).toEqual([]);
    } finally {
      window.removeEventListener(
        'unhandledrejection',
        recordUnhandledRejection,
      );
    }
  },
};

// Opening a run's details from its name works from the keyboard as well as
// with a click.
export const OpenRunWithKeyboard: Story = {
  render: () => (
    <div className="flex h-full">
      <div className="min-w-0 flex-1">
        <RunsProvider tableKey="workflow-runs-keyboard-story">
          <RunsTable />
        </RunsProvider>
      </div>
      <SidePanel />
    </div>
  ),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const runName = await canvas.findByRole('button', {
      name: 'process-order-1794320000',
    });

    runName.focus();
    await userEvent.keyboard('{Enter}');

    await expect(
      await canvas.findByTestId('side-panel-content'),
    ).toBeInTheDocument();
  },
};
