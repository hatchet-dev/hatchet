import type { getInstallation } from './api';
import {
  approvalStory,
  controlPlane,
  endpoints,
  publicKey,
  tenant,
  withEnrollment,
} from './enrollment.fixtures';
import Installation from './installation';
import { EnrollmentGate } from '@/components/modals/domain-redirect-modal';
import SettingsLayout from '@/pages/main/v1/settings/settings-layout';
import { AppContextProvider } from '@/providers/app-context';
import { useUserUniverse } from '@/providers/user-universe';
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

function InstallationSettings() {
  const { isLoaded } = useUserUniverse();
  const [router] = useState(() => {
    const root = createRootRoute();
    const tenantRoute = createRoute({
      getParentRoute: () => root,
      path: '/tenants/$tenant',
      component: () => (
        <AppContextProvider>
          <SettingsLayout />
        </AppContextProvider>
      ),
    });
    const settings = createRoute({
      getParentRoute: () => tenantRoute,
      path: 'settings/cloud-enrollment',
      component: () => <Installation setupUrl={() => approvalStory} />,
    });
    return createRouter({
      routeTree: root.addChildren([tenantRoute.addChildren([settings])]),
      history: createMemoryHistory({
        initialEntries: [`/tenants/${tenant}/settings/cloud-enrollment`],
      }),
    });
  });
  return isLoaded && <RouterProvider router={router} />;
}

const meta = {
  title: 'Pages/Cloud Enrollment/1. OSS',
  component: InstallationSettings,
  render: () => (
    <div
      onClickCapture={(event) => {
        // Keep the dashboard handoff inside the Storybook walkthrough.
        if (
          event.target instanceof Element &&
          event.target.closest('a')?.href === 'https://cloud.hatchet.run/'
        ) {
          event.preventDefault();
          window.open(
            './?path=/story/cloud-enrollment-cloud--verified',
            '_top',
          );
        }
      }}
    >
      <EnrollmentGate>
        <InstallationSettings />
      </EnrollmentGate>
    </div>
  ),
  decorators: [withEnrollment],
} satisfies Meta<typeof InstallationSettings>;
export default meta;
type Story = StoryObj<typeof meta>;

function installation(
  status: Awaited<ReturnType<typeof getInstallation>>['status'],
) {
  const user = { name: 'Alex', email: 'alex@example.test' };
  return {
    msw: {
      handlers: [
        http.get(`${controlPlane}/metadata`, () =>
          HttpResponse.json({}, { status: 404 }),
        ),
        http.get('*/api/v1/meta', () =>
          HttpResponse.json(
            status === 'bound'
              ? { cloudFrontendUrl: 'https://cloud.hatchet.run' }
              : {},
          ),
        ),
        http.get('*/api/v1/users/current', () => HttpResponse.json(user)),
        http.get(`*/api/v1/tenants/${tenant}/resource-policy`, () =>
          HttpResponse.json({ limits: [] }),
        ),
        http.get('*/api/v1/users/memberships', () =>
          HttpResponse.json({
            rows: [
              {
                user,
                role: 'OWNER',
                tenant: {
                  metadata: { id: tenant },
                  name: 'Private cluster',
                  slug: 'private',
                },
              },
            ],
          }),
        ),
        http.get(`*/api/v1/tenants/${tenant}/cloud-enrollment`, () =>
          HttpResponse.json({
            publicKey,
            ...endpoints,
            fingerprint: '1865c00831e73f7e',
            status,
          }),
        ),
      ],
    },
  };
}

export const Start: Story = {
  name: '1. Compare the installation fingerprint',
  parameters: installation('standalone'),
  play: async ({ canvas }) => {
    await expect(
      await canvas.findByRole('link', { name: 'Continue to Hatchet Cloud' }),
    ).toHaveAttribute('href', approvalStory);
    await expect(canvas.getByText(endpoints.apiUrl)).toBeVisible();
    await expect(canvas.getByText(endpoints.grpcHostPort)).toBeVisible();
  },
};

export const Importing: Story = {
  name: '2. Import in progress',
  parameters: installation('importing'),
  play: async ({ canvas }) => {
    await canvas.findByText(/Import is in progress/);
  },
};

export const Bound: Story = {
  name: '3. Bound — continue to Hatchet Cloud',
  parameters: installation('bound'),
  play: async ({ canvasElement, userEvent }) => {
    const body = within(canvasElement.ownerDocument.body);
    const dialog = await body.findByRole('dialog', {
      name: 'Your dashboard is now managed by Hatchet Cloud',
    });
    await expect(
      within(dialog).getByRole('link', { name: /Continue to Hatchet Cloud/ }),
    ).toHaveAttribute('href', 'https://cloud.hatchet.run/');
    await waitFor(() => expect(dialog).toBeVisible());
    await userEvent.keyboard('{Escape}');
    await expect(dialog).toHaveAttribute('data-state', 'open');
    await expect(
      body.queryByText(/Installation fingerprint/),
    ).not.toBeInTheDocument();
  },
};
