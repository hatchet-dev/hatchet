import {
  OPTIONS,
  RECOMMENDED_ID,
  SALES_TIER,
  USAGE,
  quoteFor,
} from './fixtures';
import { quarterlyPremiumPercent } from './reservation-options';
import type { ReserveRunsDialogProps } from './reserve-runs-dialog';
import { ReserveRunsDialog } from './reserve-runs-dialog';
import type { ReservationQuote } from './types';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { fn, userEvent, within } from 'storybook/test';

function QuotingDialog(props: ReserveRunsDialogProps) {
  const [quote, setQuote] = useState<ReservationQuote | null>(null);

  return (
    <ReserveRunsDialog
      {...props}
      quote={props.quote === undefined ? quote : props.quote}
      onReview={(selection) => {
        props.onReview(selection);
        setQuote(null);
        setTimeout(
          () => setQuote(quoteFor(selection, props.current?.lockedUntil)),
          300,
        );
      }}
    />
  );
}

const meta = {
  title: 'Billing/Reserved runs/ReserveRunsDialog',
  component: ReserveRunsDialog,
  tags: ['!test'],
  render: (args) => <QuotingDialog {...args} />,
  args: {
    open: true,
    onOpenChange: fn(),
    options: OPTIONS,
    recommendedOptionId: RECOMMENDED_ID,
    usage: USAGE,
    salesTier: SALES_TIER,
    quarterlyPremiumPercent: quarterlyPremiumPercent(OPTIONS),
    onReview: fn(),
    onConfirm: fn(),
    onContactSales: fn(),
  },
} satisfies Meta<typeof ReserveRunsDialog>;

export default meta;
type Story = StoryObj<typeof meta>;

export const FirstReservation: Story = {};

export const DuringCommitment: Story = {
  args: {
    current: {
      optionId: 'reserved_40m',
      term: 'quarterly',
      lockedUntil: '2027-02-02T00:00:00Z',
    },
    recommendedOptionId: undefined,
  },
};

export const AfterCommitment: Story = {
  args: {
    current: { optionId: 'reserved_100m', term: 'quarterly' },
  },
};

export const SwitchBackToPayAsYouGo: Story = {
  args: {
    current: { optionId: 'reserved_40m', term: 'quarterly' },
    recommendedOptionId: undefined,
  },
  play: async ({ canvasElement }) => {
    const page = within(canvasElement.ownerDocument.body);
    await userEvent.click(page.getByRole('radio', { name: 'Pay as you go' }));
    await userEvent.click(page.getByRole('button', { name: 'Review' }));
  },
};

export const PaymentFailed: Story = {
  args: {
    quote: quoteFor({ optionId: 'reserved_40m', term: 'quarterly' }),
    errors: ['Your card was declined. Update your payment method and retry.'],
  },
  play: async ({ canvasElement }) => {
    const page = within(canvasElement.ownerDocument.body);
    await userEvent.click(page.getByRole('button', { name: 'Review' }));
    await userEvent.click(page.getByRole('checkbox'));
  },
};
