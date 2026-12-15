import { SecretCopier } from './secret-copier';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, userEvent, waitFor, within } from 'storybook/test';

// Built at runtime so secret scanners don't flag a JWT literal in the source.
const base64url = (value: unknown) =>
  btoa(JSON.stringify(value))
    .replaceAll('+', '-')
    .replaceAll('/', '_')
    .replace(/=+$/, '');

const FAKE_TOKEN = [
  base64url({ alg: 'ES256', kid: 'storybook' }),
  base64url({
    aud: 'https://cloud.example.com',
    exp: 4_900_000_000,
    grpc_broadcast_address: 'grpc.example.com:443',
    iat: 1_796_127_754,
    iss: 'https://cloud.example.com',
    server_url: 'https://cloud.example.com',
    sub: '00000000-0000-4000-8000-000000000000',
  }),
  base64url('storybook-fake-signature'),
].join('.');

const meta = {
  title: 'UI/SecretCopier',
  component: SecretCopier,
  args: {
    secrets: { HATCHET_CLIENT_TOKEN: FAKE_TOKEN },
    copy: true,
  },
  decorators: [
    (Story) => (
      <div
        data-testid="secret-copier-frame"
        className="max-w-[636px] rounded-lg border p-6"
      >
        <Story />
      </div>
    ),
  ],
} satisfies Meta<typeof SecretCopier>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Dotenv: Story = {};

export const Table: Story = {
  play: async ({ canvas, canvasElement }) => {
    await userEvent.click(canvas.getByRole('button', { name: /dotenv/ }));
    const page = within(canvasElement.ownerDocument.body);
    await userEvent.click(await page.findByRole('menuitem', { name: 'table' }));
    // Radix aria-hides the page while the menu is open; let it close so the
    // a11y scan sees the settled table.
    await waitFor(() => expect(page.queryByRole('menu')).toBeNull());

    await expect(canvas.getByText(FAKE_TOKEN)).toBeVisible();
    const container = canvas.getByTestId('secret-copier-frame');
    await expect(container.scrollWidth).toBeLessThanOrEqual(
      container.clientWidth,
    );
  },
};

export const TableWithSeveralSecrets: Story = {
  args: {
    secrets: {
      HATCHET_CLIENT_TOKEN: FAKE_TOKEN,
      HATCHET_CLIENT_HOST_PORT: 'grpc.onhatchet.run:443',
      HATCHET_CLIENT_TLS_STRATEGY: 'tls',
    },
  },
  play: Table.play,
};
