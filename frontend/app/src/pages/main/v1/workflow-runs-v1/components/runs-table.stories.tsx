import { RunsProvider } from '../hooks/runs-provider';
import { RunsTable } from './runs-table';
import {
  LONG_WORKFLOW_NAMES,
  loadingHandlers,
  runsHandlers,
  STORY_TENANT_ID,
} from './runs-table.fixtures';
import { MainContent } from '@/components/layout/main-content';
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
import type { ReactNode } from 'react';
import { useState } from 'react';

// RunsTable reads the tenant from the route and keeps its filters in the URL,
// so it runs inside a real router on an in-memory history.
function RunsPageHarness({
  children,
  width,
  contentPadding,
}: {
  children: ReactNode;
  width?: number;
  contentPadding: 'default' | 'none';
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
    const runsRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/tenants/$tenant/runs',
      component: () => (
        <UserUniverseProvider>
          <AppContextProvider>
            <SidePanelProvider>
              <RefetchIntervalProvider>{children}</RefetchIntervalProvider>
            </SidePanelProvider>
          </AppContextProvider>
        </UserUniverseProvider>
      ),
    });

    return createRouter({
      routeTree: rootRoute.addChildren([runsRoute]),
      history: createMemoryHistory({
        initialEntries: [`/tenants/${STORY_TENANT_ID}/runs`],
      }),
    });
  });

  return (
    <QueryClientProvider client={queryClient}>
      <div className="h-[860px]" style={{ width }}>
        <MainContent contentPadding={contentPadding}>
          <RouterProvider router={router} />
        </MainContent>
      </div>
    </QueryClientProvider>
  );
}

const withRunsPage: Decorator = (Story, context) => {
  const width: unknown = context.args.width;
  return (
    <RunsPageHarness
      width={typeof width === 'number' ? width : undefined}
      contentPadding={
        context.args.contentPadding === 'default' ? 'default' : 'none'
      }
    >
      <Story />
    </RunsPageHarness>
  );
};

const meta = {
  title: 'Pages/Runs/RunsTable',
  component: RunsTable,
  decorators: [withRunsPage],
  render: ({ contentPadding }) => (
    <RunsProvider tableKey="workflow-runs-story">
      <RunsTable contentPadding={contentPadding} />
    </RunsProvider>
  ),
  args: { contentPadding: 'none' },
  argTypes: {
    contentPadding: { control: 'inline-radio', options: ['default', 'none'] },
    leftLabel: { table: { disable: true } },
  },
  parameters: {
    msw: { handlers: runsHandlers(60) },
  },
} satisfies Meta<typeof RunsTable>;

export default meta;
type Story = StoryObj<typeof meta>;

export const WithRuns: Story = {};

export const Embedded: Story = {
  tags: ['!test'],
  args: { contentPadding: 'default' },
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

// Below the 900px container breakpoint the filters collapse into a rail.
export const NarrowWidth: StoryObj<{
  width: number;
  contentPadding: 'default' | 'none';
}> = {
  args: { width: 760, contentPadding: 'none' },
  argTypes: {
    width: { control: { type: 'range', min: 320, max: 1400, step: 10 } },
  },
};

export const LongWorkflowNames: Story = {
  tags: ['!test'],
  parameters: {
    msw: { handlers: runsHandlers(60, LONG_WORKFLOW_NAMES) },
  },
};
