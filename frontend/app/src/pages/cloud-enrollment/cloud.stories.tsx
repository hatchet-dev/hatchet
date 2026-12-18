import type { EnrollmentStatus } from './api';
import {
  cloudSetupUrl,
  enrollmentSchema,
  enrollmentSearch,
} from './enrollment';
import {
  controlPlane,
  endpoints,
  publicKey,
  shardName,
  takenShardName,
  tenant,
  withEnrollment,
} from './enrollment.fixtures';
import CloudEnrollment from './index';
import { Button } from '@/components/v1/ui/button';
import { controlPlaneMetaQuery } from '@/lib/api/api';
import { exchangeTokenQueryKey } from '@/lib/api/exchange-token';
import queryClient from '@/query-client';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useQueryClient } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { atom, createStore, useAtomValue } from 'jotai';
import { http, HttpResponse } from 'msw';
import { useState } from 'react';
import type { ReactNode } from 'react';
import { expect, userEvent, within } from 'storybook/test';

const organization = '11111111-1111-4111-8111-111111111111';
const shard = '22222222-2222-4222-8222-222222222222';
const shards = `${controlPlane}/organizations/${organization}/shards`;
const privateApi = endpoints.apiUrl;
const setup = new URL(cloudSetupUrl(publicKey, endpoints));
const approval = `${setup.pathname}${setup.search}${setup.hash}`;
const progress = `/cloud-enrollment?organization=${organization}&shard=${shard}`;

function CloudPage({
  start,
  children,
}: {
  start: string;
  children: ReactNode;
}) {
  const [router] = useState(() => {
    const root = createRootRoute();
    const setup = createRoute({
      getParentRoute: () => root,
      path: '/cloud-enrollment',
      validateSearch: enrollmentSearch,
      component: () => (
        <>
          <CloudEnrollment />
          {children}
        </>
      ),
    });
    const home = createRoute({
      getParentRoute: () => root,
      path: '/',
      component: () => <p>Setup closed. Remount the story to start again.</p>,
    });
    const runs = createRoute({
      getParentRoute: () => root,
      path: '/tenants/$tenant/runs',
      component: () => <p>Opened the imported tenant in Storybook.</p>,
    });
    return createRouter({
      routeTree: root.addChildren([setup, home, runs]),
      history: createMemoryHistory({ initialEntries: [start] }),
    });
  });
  return <RouterProvider router={router} />;
}

// The exchange interceptor uses the app singleton outside the decorator.
// Don't carry Cloud credentials or routing into another story.
function clearRouting() {
  queryClient.removeQueries({ queryKey: controlPlaneMetaQuery.queryKey });
  queryClient.removeQueries({ queryKey: exchangeTokenQueryKey(tenant) });
}

const meta = {
  title: 'Pages/Cloud Enrollment/2. Cloud',
  id: 'cloud-enrollment-cloud',
  decorators: [withEnrollment],
} satisfies Meta;
export default meta;
type Story = StoryObj<typeof meta>;

type Stage = 'approval' | EnrollmentStatus['status'];
const transitions: Partial<Record<Stage, [string, Stage]>> = {
  waiting: ['Simulate OSS restart', 'importing'],
  importing: ['Finish import', 'bound'],
  bound: ['Connect stream', 'connected'],
};

// Only the operator's actions are simulated. The page still approves, polls,
// reissues, cancels and checks access through its usual API clients.
function scenario(initial: Stage, failFirstCheck = false) {
  const store = createStore();
  const stage = atom<Stage>(initial);
  let apiUrl = privateApi;
  let attempt = 0;
  let offline = failFirstCheck;
  let expiresAt: string;

  function issue() {
    store.set(stage, 'waiting');
    expiresAt = new Date(Date.now() + 20 * 60_000).toISOString();
    return HttpResponse.json({
      shardId: shard,
      expiresAt,
      token: `storybook-only-token-${++attempt}`,
    });
  }

  function SimulateOperator() {
    const client = useQueryClient();
    const next = transitions[useAtomValue(stage, { store })];
    if (!next) {
      return null;
    }
    return (
      <Button
        variant="outline"
        size="sm"
        className="fixed top-4 left-4 z-[60]"
        onClick={() => {
          store.set(stage, next[1]);
          void client.invalidateQueries({ queryKey: ['shard-enrollment'] });
        }}
      >
        Storybook: {next[0]}
      </Button>
    );
  }

  return {
    beforeEach() {
      store.set(stage, initial);
      apiUrl = privateApi;
      attempt = 0;
      offline = failFirstCheck;
      expiresAt = new Date(Date.now() + 20 * 60_000).toISOString();
      clearRouting();
      return clearRouting;
    },
    render: () => (
      <CloudPage start={initial === 'approval' ? approval : progress}>
        <SimulateOperator />
      </CloudPage>
    ),
    parameters: {
      msw: {
        handlers: [
          http.get(`${controlPlane}/metadata`, () => HttpResponse.json({})),
          http.get(`${controlPlane}/organizations`, () =>
            HttpResponse.json({
              rows: [
                {
                  metadata: { id: organization },
                  name: 'Acme',
                  isOwner: true,
                  tenants: [],
                },
              ],
            }),
          ),
          http.get(`${controlPlane}/users/memberships`, () =>
            HttpResponse.json({ rows: [] }),
          ),
          http.post(shards, async ({ request }) => {
            const body = enrollmentSchema
              .strict()
              .safeParse(await request.json());
            if (!body.success) {
              return new HttpResponse(null, { status: 400 });
            }
            if (body.data.shardName === takenShardName) {
              return new HttpResponse(null, { status: 409 });
            }
            apiUrl = body.data.apiUrl;
            return issue();
          }),
          http.get(`${shards}/${shard}`, () =>
            HttpResponse.json({
              apiUrl,
              status: store.get(stage),
              tenantId: tenant,
              expiresAt,
            }),
          ),
          http.post(`${shards}/${shard}/reissue`, issue),
          http.post(`${shards}/${shard}/cancel`, () => {
            store.set(stage, 'cancelled');
            return new HttpResponse(null, { status: 204 });
          }),
          http.post(`${controlPlane}/tenants/${tenant}/token`, () =>
            HttpResponse.json({
              token: 'storybook-only-exchange',
              apiUrl,
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            }),
          ),
          http.get(`*/api/v1/tenants/${tenant}`, () => {
            if (offline) {
              offline = false;
              return HttpResponse.error();
            }
            return HttpResponse.json({ metadata: { id: tenant } });
          }),
        ],
      },
    },
  };
}

export const Approve: Story = {
  name: '1. Approve the installation',
  ...scenario('approval'),
  play: async ({ canvas }) => {
    await canvas.findByText('1865c00831e73f7e');
    await expect(canvas.queryByLabelText('Region')).not.toBeInTheDocument();
    const name = canvas.getByLabelText('Shard name');
    await expect(name).toBeRequired();
    await expect(name).toHaveAttribute('maxlength', '128');
    await expect(canvas.getByLabelText('Private HTTPS API origin')).toHaveValue(
      endpoints.apiUrl,
    );
    await expect(canvas.getByLabelText('gRPC host and port')).toHaveValue(
      endpoints.grpcHostPort,
    );
    await expect(canvas.getByRole('checkbox')).not.toBeChecked();
    await expect(
      canvas.getByRole('button', { name: 'Approve and issue token' }),
    ).toBeDisabled();
  },
};

async function submitApproval(canvasElement: HTMLElement, name: string) {
  const canvas = within(canvasElement);
  const body = within(canvasElement.ownerDocument.body);
  await canvas.findByText('1865c00831e73f7e');
  await userEvent.click(canvas.getByLabelText('Destination organization'));
  await userEvent.click(await body.findByRole('option', { name: 'Acme' }));
  const input = canvas.getByLabelText('Shard name');
  await userEvent.type(input, '  ');
  await expect(canvas.getByRole('checkbox')).toBeDisabled();
  await userEvent.type(input, name);
  await userEvent.click(canvas.getByRole('checkbox'));
  await userEvent.click(
    canvas.getByRole('button', { name: 'Approve and issue token' }),
  );
}

export const Token: Story = {
  name: '2. Copy the one-time token',
  ...scenario('approval'),
  play: async ({ canvas, canvasElement }) => {
    await submitApproval(canvasElement, shardName);
    await canvas.findByLabelText('HATCHET_CLOUD_ENROLLMENT_TOKEN');
  },
};

export const Waiting: Story = {
  name: '3. Waiting for OSS restart',
  ...scenario('waiting'),
  play: async ({ canvas }) => {
    await canvas.findByText(/The token cannot be shown again/);
  },
};

export const Importing: Story = {
  name: '4. Import users and tenants',
  ...scenario('importing'),
  play: async ({ canvas }) => {
    await canvas.findByText(/Importing users/);
  },
};

export const Bound: Story = {
  name: '5. Wait for the outbound stream',
  ...scenario('bound'),
  play: async ({ canvas }) => {
    await canvas.findByText(/Waiting for the outbound stream/);
  },
};

export const Connected: Story = {
  name: '6. Check browser access',
  ...scenario('connected'),
  play: async ({ canvas }) => {
    await canvas.findByRole('button', { name: 'Check browser access' });
  },
};

export const Verified: Story = {
  name: '7. Open the imported tenant',
  ...scenario('connected'),
  play: async ({ canvas }) => {
    await userEvent.click(
      await canvas.findByRole('button', { name: 'Check browser access' }),
    );
    await canvas.findByRole('link', { name: 'Open tenant' });
  },
};

export const RetryAccess: Story = {
  name: 'Recovery: browser cannot reach OSS',
  ...scenario('connected', true),
  play: async ({ canvas }) => {
    await userEvent.click(
      await canvas.findByRole('button', { name: 'Check browser access' }),
    );
    await canvas.findByText(/Could not verify tenant access/);
  },
};

export const Expired: Story = {
  name: 'Recovery: expired token',
  ...scenario('expired'),
  play: async ({ canvas }) => {
    await canvas.findByText(/The token expired/);
  },
};

export const NameConflict: Story = {
  name: 'Recovery: shard name already in use',
  ...scenario('approval'),
  play: async ({ canvas, canvasElement }) => {
    await submitApproval(canvasElement, takenShardName);
    await canvas.findByText(/That shard name is already in use/);
    await expect(canvas.getByLabelText('Shard name')).toBeEnabled();
  },
};

export const Conflict: Story = {
  name: 'Recovery: identity conflict',
  ...scenario('conflict'),
  play: async ({ canvas }) => {
    await canvas.findByText(/Import stopped because identities conflict/);
  },
};

export const Cancelled: Story = {
  name: 'Recovery: cancelled setup',
  ...scenario('waiting'),
  play: async ({ canvas }) => {
    await userEvent.click(
      await canvas.findByRole('button', { name: 'Cancel setup' }),
    );
    await canvas.findByText(/Setup was cancelled/);
  },
};
