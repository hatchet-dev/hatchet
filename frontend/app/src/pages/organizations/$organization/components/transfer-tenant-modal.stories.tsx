import { TransferTenantModal } from './transfer-tenant-modal';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { http, HttpResponse } from 'msw';
import { expect, fn, userEvent, within } from 'storybook/test';

const meta = {
  title: 'Organizations/TransferTenantModal',
  component: TransferTenantModal,
  args: {
    open: true,
    onOpenChange: fn(),
    organizationId: '00000000-0000-4000-8000-0000000000c1',
    organizationName: 'Acme',
    tenantId: '00000000-0000-4000-8000-000000000001',
    tenantName: 'staging',
    ownedDestinationOrganizations: [],
    onSuccess: fn(),
  },
  parameters: {
    msw: {
      handlers: [
        http.get('*/api/v1/control-plane/metadata', () =>
          HttpResponse.json({}, { status: 404 }),
        ),
      ],
    },
  },
} satisfies Meta<typeof TransferTenantModal>;

export default meta;
type Story = StoryObj<typeof meta>;

// The confirmation input is labelled by its instruction, so it can be found
// and announced by name.
export const ConfirmInputIsLabelled: Story = {
  play: async ({ canvasElement }) => {
    const page = within(canvasElement.ownerDocument.body);
    const input = await page.findByLabelText(/To confirm, type/);

    await userEvent.type(input, 'staging');

    await expect(input).toHaveValue('staging');
  },
};
