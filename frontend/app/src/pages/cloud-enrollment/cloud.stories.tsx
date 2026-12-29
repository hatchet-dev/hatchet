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
import { expect, spyOn, userEvent, waitFor, within } from 'storybook/test';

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
function scenario(
  initial: Stage,
  {
    failFirstCheck = false,
    permission = 'granted',
    mismatch = false,
    missingTenant = false,
    endpointTaken = false,
    selfHostedEnrollment = true,
  }: {
    failFirstCheck?: boolean;
    permission?: PermissionState;
    mismatch?: boolean;
    missingTenant?: boolean;
    endpointTaken?: boolean;
    selfHostedEnrollment?: boolean;
  } = {},
) {
  const store = createStore();
  const stage = atom<Stage>(initial);
  let apiUrl = privateApi;
  let attempt = 0;
  let offline = failFirstCheck;
  let expiresAt: string;

  function issue() {
    store.set(stage, 'waiting');
    expiresAt = new Date(Date.now() + 60 * 60_000).toISOString();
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
      expiresAt = new Date(Date.now() + 60 * 60_000).toISOString();
      clearRouting();
      const query = spyOn(navigator.permissions, 'query').mockResolvedValue({
        state: permission,
      } as PermissionStatus);
      return () => {
        query.mockRestore();
        clearRouting();
      };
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
          http.get(
            `${controlPlane}/organizations/${organization}/entitlements`,
            () => HttpResponse.json({ selfHostedEnrollment }),
          ),
          http.post(shards, async ({ request }) => {
            const body = enrollmentSchema
              .strict()
              .safeParse(await request.json());
            if (!body.success) {
              return new HttpResponse(null, { status: 400 });
            }
            if (body.data.shardName === takenShardName) {
              return HttpResponse.json(
                {
                  description:
                    'shard name is already in use in this organization',
                },
                { status: 409 },
              );
            }
            if (endpointTaken) {
              return HttpResponse.json(
                { description: 'API or gRPC address is already registered' },
                { status: 409 },
              );
            }
            apiUrl = body.data.apiUrl;
            return issue();
          }),
          http.get(`${shards}/${shard}`, () =>
            HttpResponse.json({
              apiUrl:
                mismatch && store.get(stage) === 'connected'
                  ? 'https://other.test'
                  : apiUrl,
              status: store.get(stage),
              tenantId: missingTenant ? undefined : tenant,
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
      canvas.getByRole('button', { name: 'Approve and create token' }),
    ).toBeDisabled();
  },
};

export const EnrollmentDisabled: Story = {
  ...scenario('approval', { selfHostedEnrollment: false }),
  play: async ({ canvas, canvasElement }) => {
    await userEvent.click(
      await canvas.findByLabelText('Destination organization'),
    );
    const body = within(canvasElement.ownerDocument.body);
    await userEvent.click(await body.findByRole('option', { name: 'Acme' }));
    await expect(
      await canvas.findByRole('link', { name: 'Contact us' }),
    ).toHaveAttribute(
      'href',
      expect.stringContaining('mailto:support@hatchet.run'),
    );
    await userEvent.type(canvas.getByLabelText('Shard name'), shardName);
    await expect(canvas.getByRole('checkbox')).toBeDisabled();
    await expect(
      canvas.getByRole('button', { name: 'Approve and create token' }),
    ).toBeDisabled();
  },
};

async function submitApproval(canvasElement: HTMLElement, name: string) {
  const canvas = within(canvasElement);
  const body = within(canvasElement.ownerDocument.body);
  await canvas.findByText('1865c00831e73f7e');
  await userEvent.click(canvas.getByLabelText('Destination organization'));
  await userEvent.click(await body.findByRole('option', { name: 'Acme' }));
  // The open select blocks pointer events on the page until it unmounts.
  await waitFor(() =>
    expect(canvasElement.ownerDocument.body).not.toHaveStyle({
      pointerEvents: 'none',
    }),
  );
  const input = canvas.getByLabelText('Shard name');
  await userEvent.type(input, '  ');
  await expect(canvas.getByRole('checkbox')).toBeDisabled();
  await userEvent.type(input, name);
  await userEvent.click(canvas.getByRole('checkbox'));
  await userEvent.click(
    canvas.getByRole('button', { name: 'Approve and create token' }),
  );
}

async function expectSteps(canvasElement: HTMLElement, expected: string[]) {
  const table = await within(canvasElement).findByRole('table', {
    name: 'Installation setup progress',
  });
  await expect(
    within(table)
      .getAllByRole('rowheader')
      .map((cell) => cell.textContent),
  ).toEqual([
    'Approve installation',
    'Restart API with token',
    'Import tenants and access',
    'Connect to Cloud',
    'Verify browser access',
  ]);
  await expect(
    within(table)
      .getAllByRole('cell')
      .map((cell) => cell.textContent),
  ).toEqual(expected);
}

export const Token: Story = {
  name: '2. Copy the one-time token',
  ...scenario('approval'),
  play: async ({ canvas, canvasElement }) => {
    await submitApproval(canvasElement, shardName);
    await canvas.findByLabelText('One-time setup token');
    await expectSteps(canvasElement, [
      'Complete',
      'Waiting',
      'Pending',
      'Pending',
      'Pending',
    ]);
    await expect(
      canvas.getByRole('button', { name: 'Copy token' }),
    ).toBeVisible();
    await expect(
      canvas.getByRole('button', { name: 'Copy instructions' }),
    ).toBeVisible();
  },
};

export const OperatorHandoff: Story = {
  tags: ['test-only'],
  ...scenario('approval'),
  play: async ({ canvas, canvasElement }) => {
    const copy = spyOn(navigator.clipboard, 'writeText').mockResolvedValue();
    try {
      await submitApproval(canvasElement, shardName);
      await userEvent.click(
        await canvas.findByRole('button', { name: 'Copy instructions' }),
      );
      await expect(copy).toHaveBeenCalledWith(
        expect.stringContaining('HATCHET_CLOUD_ENROLLMENT_TOKEN'),
      );
      await expect(copy).not.toHaveBeenCalledWith(
        expect.stringContaining('storybook-only-token'),
      );
      await userEvent.click(canvas.getByRole('button', { name: 'Copy token' }));
      await expect(copy).toHaveBeenLastCalledWith('storybook-only-token-1');
      await userEvent.click(
        canvas.getByRole('button', { name: 'Hide permanently' }),
      );
      await canvas.findByText(/The token cannot be shown again/);
      await expect(
        canvas.queryByLabelText('One-time setup token'),
      ).not.toBeInTheDocument();
    } finally {
      copy.mockRestore();
    }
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
  name: '4. Import tenants and access',
  ...scenario('importing'),
  play: async ({ canvasElement }) => {
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'In progress',
      'Pending',
      'Pending',
    ]);
  },
};

export const Bound: Story = {
  name: '5. Wait for the outbound stream',
  ...scenario('bound'),
  play: async ({ canvasElement }) => {
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'Complete',
      'In progress',
      'Pending',
    ]);
  },
};

export const Connected: Story = {
  name: '6. Resume from a status link',
  ...scenario('connected'),
  play: async ({ canvas, canvasElement }) => {
    await canvas.findByRole('button', { name: 'Open tenant' });
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'Complete',
      'Complete',
      'Pending',
    ]);
    await expect(canvas.getByText(privateApi)).toBeVisible();
    await expect(
      queryClient.getQueryData(exchangeTokenQueryKey(tenant)),
    ).toBeUndefined();
  },
};

async function connect(canvasElement: HTMLElement) {
  const canvas = within(canvasElement);
  await submitApproval(canvasElement, shardName);
  await canvas.findByLabelText('One-time setup token');
  for (const action of [
    'Simulate OSS restart',
    'Finish import',
    'Connect stream',
  ]) {
    await userEvent.click(
      await canvas.findByRole('button', { name: 'Storybook: ' + action }),
    );
  }
}

export const Verified: Story = {
  name: '7. Verify access automatically',
  ...scenario('approval'),
  play: async ({ canvas, canvasElement }) => {
    await connect(canvasElement);
    await canvas.findByRole('link', { name: 'Open tenant' });
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'Complete',
      'Complete',
      'Complete',
    ]);
    await expect(canvas.getByText(/Tenant sign-in verified/)).toBeVisible();
    await expect(
      canvas.queryByLabelText('One-time setup token'),
    ).not.toBeInTheDocument();
  },
};

export const PermissionNeeded: Story = {
  name: 'Browser permission required',
  ...scenario('approval', { permission: 'prompt' }),
  play: async ({ canvas, canvasElement }) => {
    await connect(canvasElement);
    await canvas.findByText(/Allow local network access when prompted/);
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'Complete',
      'Complete',
      'Waiting',
    ]);
    await expect(
      queryClient.getQueryData(exchangeTokenQueryKey(tenant)),
    ).toBeUndefined();
    await userEvent.click(canvas.getByRole('button', { name: 'Open tenant' }));
    await canvas.findByText(/Opened the imported tenant/);
  },
};

export const PermissionDenied: Story = {
  name: 'Recovery: local network access blocked',
  ...scenario('approval', { permission: 'denied' }),
  play: async ({ canvas, canvasElement }) => {
    await connect(canvasElement);
    await canvas.findByText(/Local network access is blocked/);
    await expect(canvas.getByRole('button', { name: 'Retry' })).toBeVisible();
    await expect(
      queryClient.getQueryData(exchangeTokenQueryKey(tenant)),
    ).toBeUndefined();
  },
};

export const MissingTenant: Story = {
  name: 'Recovery: no imported tenant',
  ...scenario('connected', { missingTenant: true }),
  play: async ({ canvas }) => {
    await canvas.findByText(/Waiting for a tenant/);
    await expect(
      canvas.getByRole('button', { name: 'Refresh status' }),
    ).toBeVisible();
  },
};

export const UnexpectedOrigin: Story = {
  name: 'Recovery: API address changed',
  ...scenario('approval', { mismatch: true }),
  play: async ({ canvas, canvasElement }) => {
    await connect(canvasElement);
    await canvas.findByText(/No sign-in token was sent/);
    await expect(
      queryClient.getQueryData(exchangeTokenQueryKey(tenant)),
    ).toBeUndefined();
  },
};

export const RetryAccess: Story = {
  name: 'Recovery: browser cannot reach installation',
  ...scenario('approval', { failFirstCheck: true }),
  play: async ({ canvas, canvasElement }) => {
    await connect(canvasElement);
    await canvas.findByText(/Check your VPN/);
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'Complete',
      'Complete',
      'Needs attention',
    ]);
    await expect(canvas.getByRole('button', { name: 'Retry' })).toBeVisible();
  },
};

export const RetrySucceeded: Story = {
  name: 'Recovery: open tenant after retry',
  ...scenario('approval', { failFirstCheck: true }),
  play: async ({ canvas, canvasElement }) => {
    await connect(canvasElement);
    await userEvent.click(await canvas.findByRole('button', { name: 'Retry' }));
    await canvas.findByText(/Opened the imported tenant/);
  },
};

export const DisabledDuringSetup: Story = {
  ...scenario('waiting', { selfHostedEnrollment: false }),
  play: async ({ canvas }) => {
    await canvas.findByRole('link', { name: 'Contact us' });
    await expect(
      canvas.getByRole('button', { name: 'Cancel setup' }),
    ).toBeEnabled();
    await expect(
      canvas.getByRole('button', { name: 'Replace token' }),
    ).toBeDisabled();
    await expect(
      canvas.queryByText('Operator instructions'),
    ).not.toBeInTheDocument();
  },
};

export const Expired: Story = {
  name: 'Recovery: expired token',
  ...scenario('expired'),
  play: async ({ canvas, canvasElement }) => {
    await canvas.findByText(/The setup token expired/);
    await expectSteps(canvasElement, [
      'Complete',
      'Needs attention',
      'Pending',
      'Pending',
      'Pending',
    ]);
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

export const EndpointConflict: Story = {
  name: 'Recovery: address already registered',
  ...scenario('approval', { endpointTaken: true }),
  play: async ({ canvas, canvasElement }) => {
    await submitApproval(canvasElement, shardName);
    await canvas.findByText(/The API or gRPC address is already registered/);
    await expect(canvas.getByRole('checkbox')).not.toBeChecked();
    await expect(
      canvas.getByLabelText('Private HTTPS API origin'),
    ).toBeEnabled();
    await expect(canvas.getByLabelText('gRPC host and port')).toBeEnabled();
  },
};

export const Conflict: Story = {
  name: 'Recovery: identity conflict',
  ...scenario('conflict'),
  play: async ({ canvas, canvasElement }) => {
    await canvas.findByText(/Identity conflict stopped the import/);
    await expectSteps(canvasElement, [
      'Complete',
      'Complete',
      'Needs attention',
      'Pending',
      'Pending',
    ]);
    await userEvent.click(
      canvas.getByRole('button', { name: 'Replace token' }),
    );
    const dialog = await within(document.body).findByRole('dialog');
    await userEvent.click(
      within(dialog).getByRole('button', { name: 'Replace token' }),
    );
    await canvas.findByLabelText('One-time setup token');
  },
};

export const Cancelled: Story = {
  name: 'Recovery: cancelled setup',
  ...scenario('waiting'),
  play: async ({ canvas }) => {
    await userEvent.click(await canvas.findByText(/Lost the token/));
    await userEvent.click(canvas.getByRole('button', { name: 'Cancel setup' }));
    const dialog = await within(document.body).findByRole('dialog');
    await userEvent.click(
      within(dialog).getByRole('button', { name: 'Cancel setup' }),
    );
    await canvas.findByText(/Setup cancelled/);
  },
};
