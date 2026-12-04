import { OnboardingCard } from './onboarding-card';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, userEvent, within } from 'storybook/test';

const DISMISS_KEY = 'storybook:onboarding-card:dismissed';

const meta = {
  title: 'UI/OnboardingCard',
  component: OnboardingCard,
  args: {
    title: 'Connect a worker',
    description: 'Start a worker to run your first task.',
    dismissible: true,
    dismissKey: DISMISS_KEY,
  },
  beforeEach: () => {
    localStorage.removeItem(DISMISS_KEY);
  },
} satisfies Meta<typeof OnboardingCard>;

export default meta;
type Story = StoryObj<typeof meta>;

// The dismiss control is an icon, so it must carry its own accessible name
// for screen reader and voice-control users.
export const DismissByName: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);

    await userEvent.click(canvas.getByRole('button', { name: 'Dismiss' }));

    await expect(
      canvas.queryByText('Connect a worker'),
    ).not.toBeInTheDocument();
  },
};
