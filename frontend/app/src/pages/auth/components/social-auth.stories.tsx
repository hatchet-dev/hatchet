import { SocialAuthButton } from './social-auth';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { http, HttpResponse } from 'msw';
import { useState } from 'react';
import { expect, userEvent, within } from 'storybook/test';

function SsoLogin() {
  const [ssoExpanded, setSsoExpanded] = useState(false);
  return (
    <div className="w-96">
      <SocialAuthButton
        provider="sso"
        ssoExpanded={ssoExpanded}
        setSsoExpanded={setSsoExpanded}
      />
    </div>
  );
}

const meta = {
  title: 'Auth/SocialAuthButton',
  component: SsoLogin,
  parameters: {
    msw: {
      handlers: [
        http.get('*/api/v1/control-plane/metadata', () =>
          HttpResponse.json({}, { status: 404 }),
        ),
      ],
    },
  },
} satisfies Meta<typeof SsoLogin>;

export default meta;
type Story = StoryObj<typeof meta>;

// The SSO email field has no visible label, so it carries an accessible
// name instead of relying on its placeholder.
export const SsoEmailFieldIsNamed: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);

    await userEvent.click(
      canvas.getByRole('button', { name: 'Single Sign-On' }),
    );
    await userEvent.type(
      canvas.getByRole('textbox', { name: 'Email' }),
      'dev@example.com',
    );

    await expect(canvas.getByRole('textbox', { name: 'Email' })).toHaveValue(
      'dev@example.com',
    );
  },
};
