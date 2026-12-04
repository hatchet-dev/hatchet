import { useLogs } from './use-logs';
import { Button } from '@/components/v1/ui/button';
import { V1TaskStatus, V1WorkflowType } from '@/lib/api';
import type { V1LogLineList, V1TaskSummary } from '@/lib/api';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { delay, http, HttpResponse } from 'msw';
import { useState } from 'react';
import { expect, userEvent, waitFor, within } from 'storybook/test';

const TASK_ID = '00000000-0000-4000-8000-0000000000a7';
const createdAt = '2026-01-01T00:00:00Z';

const runningTask: V1TaskSummary = {
  metadata: { id: TASK_ID, createdAt, updatedAt: createdAt },
  createdAt,
  displayName: 'long-running-task',
  input: {},
  output: {},
  numSpawnedChildren: 0,
  status: V1TaskStatus.RUNNING,
  taskExternalId: TASK_ID,
  taskId: 1,
  taskInsertedAt: createdAt,
  tenantId: '00000000-0000-4000-8000-000000000001',
  type: V1WorkflowType.TASK,
  workflowId: '00000000-0000-4000-8000-0000000000f1',
  workflowRunExternalId: TASK_ID,
};

// Every log request is recorded and answered slowly, so a poll is still in
// flight whenever the logs view goes away.
const logRequests: number[] = [];

const handlers = [
  http.get('*/api/v1/stable/tasks/:task/logs', async () => {
    logRequests.push(Date.now());
    await delay(300);
    return HttpResponse.json({ rows: [] } satisfies V1LogLineList);
  }),
];

function LogsConsumer() {
  useLogs({ taskRun: runningTask });
  return <p>Streaming logs</p>;
}

function LogsHarness() {
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  const [open, setOpen] = useState(true);

  return (
    <QueryClientProvider client={queryClient}>
      <Button onClick={() => setOpen(false)}>Close logs</Button>
      {open && <LogsConsumer />}
    </QueryClientProvider>
  );
}

const meta = {
  title: 'Logging/useLogs',
  component: LogsHarness,
  parameters: { msw: { handlers } },
} satisfies Meta<typeof LogsHarness>;

export default meta;
type Story = StoryObj<typeof meta>;

// A running task's logs poll for new lines. Closing the logs while a poll
// is in flight must stop polling, not leave a loop running in the
// background.
export const StopsPollingWhenClosed: Story = {
  play: async ({ canvasElement }) => {
    logRequests.length = 0;
    const canvas = within(canvasElement);
    await canvas.findByText('Streaming logs');

    // Wait for a poll to be in flight (each response takes 300ms), then
    // close the logs.
    await waitFor(() => expect(logRequests.length).toBeGreaterThan(0));
    await userEvent.click(canvas.getByRole('button', { name: 'Close logs' }));
    // Requests sent just before closing can reach the mock a moment later,
    // so count only after they have landed.
    await new Promise((resolve) => setTimeout(resolve, 500));
    const requestsWhenClosed = logRequests.length;

    // Longer than an in-flight response plus two poll intervals.
    await new Promise((resolve) => setTimeout(resolve, 2700));

    await expect(logRequests.length).toBe(requestsWhenClosed);
  },
};
