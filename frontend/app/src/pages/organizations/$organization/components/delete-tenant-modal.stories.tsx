import { DeleteTenantModal } from './delete-tenant-modal';
import { TenantStatusType } from '@/lib/api/generated/cloud/data-contracts';
import { UserUniverseProvider } from '@/providers/user-universe';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { http, HttpResponse } from 'msw';
import { expect, fn, userEvent, within } from 'storybook/test';

const meta = {
  title: 'Organizations/DeleteTenantModal',
  component: DeleteTenantModal,
  // The modal's organization actions read the signed-in user's universe.
  decorators: [
    (Story) => (
      <UserUniverseProvider>
        <Story />
      </UserUniverseProvider>
    ),
  ],
  args: {
    open: true,
    onOpenChange: fn(),
    tenant: {
      id: '00000000-0000-4000-8000-000000000001',
      name: 'staging',
      status: TenantStatusType.ACTIVE,
    },
    tenantName: 'staging',
    organizationName: 'Acme',
    onSuccess: fn(),
  },
  parameters: {
    msw: {
      handlers: [
        http.get('*/api/v1/control-plane/metadata', () =>
          HttpResponse.json({}, { status: 404 }),
        ),
        http.get('*/api/v1/users/memberships', () =>
          HttpResponse.json({ rows: [] }),
        ),
      ],
    },
  },
} satisfies Meta<typeof DeleteTenantModal>;

export default meta;
type Story = StoryObj<typeof meta>;

// The confirmation input is labelled by its instruction, so it can be found
// and announced by name; typing the tenant name enables archiving.
export const ConfirmInputIsLabelled: Story = {
  play: async ({ canvasElement }) => {
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.type(
      await page.findByLabelText(/To confirm, type/),
      'staging',
    );

    await expect(
      page.getByRole('button', { name: 'Archive Tenant' }),
    ).toBeEnabled();
  },
};
