import {
  controlPlane,
  endpoints,
  tenant,
  withEnrollment,
} from './enrollment.fixtures';
import { MembershipClaims } from '@/components/modals/membership-claims';
import { PendingClaimsSection } from '@/pages/main/v1/tenant-settings/members/components/pending-claims';
import { AppContextProvider } from '@/providers/app-context';
import type { Meta, StoryObj } from '@storybook/react-vite';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { http, HttpResponse } from 'msw';
import { useState } from 'react';
import { expect, waitFor, within } from 'storybook/test';

const claim = {
  id: '11111111-1111-4111-8111-111111111111',
  tenantId: tenant,
  organizationName: 'Example',
  tenantName: 'Development',
  email: 'member@example.test',
  apiUrl: endpoints.apiUrl,
  role: 'MEMBER',
  canViewPayloads: false,
  claiming: false,
};

function ClaimsPage({ owner }: { owner: boolean }) {
  const [router] = useState(() => {
    const root = createRootRoute();
    const start = createRoute({
      getParentRoute: () => root,
      path: '/',
      component: () => (
        <AppContextProvider>
          {owner ? (
            <PendingClaimsSection tenantId={tenant} />
          ) : (
            <MembershipClaims prompt />
          )}
        </AppContextProvider>
      ),
    });
    const overview = createRoute({
      getParentRoute: () => root,
      path: '/tenants/$tenant/overview',
      component: () => <p>Opened tenant</p>,
    });
    return createRouter({
      routeTree: root.addChildren([start, overview]),
      history: createMemoryHistory({ initialEntries: ['/'] }),
    });
  });
  return <RouterProvider router={router} />;
}

const meta = {
  title: 'Pages/Cloud Enrollment/3. Tenant access',
  decorators: [withEnrollment],
} satisfies Meta;
export default meta;
type Story = StoryObj<typeof meta>;

function scenario(owner: boolean, multiple = false) {
  const path = `${controlPlane}/${owner ? `tenants/${tenant}` : 'users'}/membership-claims`;
  let pending = true;
  let claiming = false;
  let accepted = false;
  function remove() {
    pending = false;
    return new HttpResponse(null, { status: 204 });
  }

  return {
    render: () => <ClaimsPage owner={owner} />,
    beforeEach: () => {
      pending = true;
      claiming = owner;
      accepted = false;
    },
    parameters: {
      msw: {
        handlers: [
          http.get(`${controlPlane}/metadata`, () => HttpResponse.json({})),
          http.get(`${controlPlane}/users/current`, () =>
            HttpResponse.json({
              metadata: { id: '22222222-2222-4222-8222-222222222222' },
              emailVerified: true,
              email: owner ? 'owner@example.test' : claim.email,
            }),
          ),
          http.get(`${controlPlane}/organizations`, () =>
            HttpResponse.json({ rows: [] }),
          ),
          http.get(`${controlPlane}/users/memberships`, () =>
            HttpResponse.json({
              rows:
                owner || accepted
                  ? [
                      {
                        role: owner ? 'OWNER' : claim.role,
                        tenant: {
                          metadata: { id: tenant },
                          region: 'self-hosted:private',
                        },
                      },
                    ]
                  : [],
            }),
          ),
          http.get(path, () =>
            HttpResponse.json({
              rows: [
                ...(pending ? [{ ...claim, claiming }] : []),
                ...(multiple
                  ? [
                      {
                        ...claim,
                        id: '44444444-4444-4444-8444-444444444444',
                        tenantId: '55555555-5555-4555-8555-555555555555',
                        tenantName: 'Staging',
                        role: 'ADMIN',
                      },
                    ]
                  : []),
              ],
            }),
          ),
          http.post(`${path}/${claim.id}/accept`, () => {
            if (!claiming) {
              claiming = true;
              return new HttpResponse(null, { status: 503 });
            }
            accepted = true;
            pending = false;
            return new HttpResponse(null, { status: 200 });
          }),
          http.post(`${path}/${claim.id}/decline`, remove),
          http.delete(`${path}/${claim.id}`, remove),
        ],
      },
    },
  };
}

export const Claim: Story = {
  ...scenario(false),
  play: async ({ canvas, canvasElement, userEvent }) => {
    const body = within(canvasElement.ownerDocument.body);
    const claimButton = await body.findByRole('button', {
      name: 'Claim and open',
    });
    await waitFor(() => expect(body.getByText('Example')).toBeVisible());
    await expect(body.getByText('Development')).toBeVisible();
    await expect(body.getByText(endpoints.apiUrl)).toBeVisible();
    await expect(body.getByText('Member · Payloads hidden')).toBeVisible();
    await userEvent.click(claimButton);
    const retry = await body.findByRole('button', { name: 'Retry claim' });
    await waitFor(() => expect(body.getByText(/may be offline/)).toBeVisible());
    await expect(body.getByRole('button', { name: 'Decline' })).toBeEnabled();
    await userEvent.click(retry);
    await canvas.findByText('Opened tenant');
  },
};

export const Decline: Story = {
  ...scenario(false, true),
  play: async ({ canvas, canvasElement, userEvent }) => {
    const body = within(canvasElement.ownerDocument.body);
    await userEvent.click(
      await body.findByRole('button', { name: 'Review later' }),
    );
    await waitFor(() => expect(body.queryByText('Staging')).toBeNull());
    await userEvent.click(
      await canvas.findByRole('button', { name: 'Review access' }),
    );
    const tenant = await body.findByRole('region', {
      name: 'Example / Development',
    });
    await userEvent.click(
      within(tenant).getByRole('button', { name: 'Decline' }),
    );
    await userEvent.click(
      await body.findByRole('button', { name: 'Decline access' }),
    );
    await waitFor(() => expect(body.queryByText('Development')).toBeNull());
    await waitFor(() => expect(body.getByText('Staging')).toBeVisible());
    await expect(body.getByText('Admin · Payloads visible')).toBeVisible();
    await expect(canvas.queryByText('Opened tenant')).toBeNull();
  },
};

export const Revoke: Story = {
  ...scenario(true),
  play: async ({ canvas, canvasElement, userEvent }) => {
    await expect(await canvas.findByText(claim.email)).toBeVisible();
    await expect(canvas.getByText('Claim in progress')).toBeVisible();
    await userEvent.click(canvas.getByRole('button', { name: 'Revoke' }));
    const body = within(canvasElement.ownerDocument.body);
    await userEvent.click(
      await body.findByRole('button', { name: 'Revoke access' }),
    );
    await waitFor(() => expect(canvas.queryByText(claim.email)).toBeNull());
  },
};
