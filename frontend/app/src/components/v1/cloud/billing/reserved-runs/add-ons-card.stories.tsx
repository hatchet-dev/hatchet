import { AddOnsCard } from './add-ons-card';
import { COMPLIANCE_ADD_ON } from './fixtures';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { fn } from 'storybook/test';

const meta = {
  title: 'Billing/Reserved runs/AddOnsCard',
  component: AddOnsCard,
  tags: ['!test'],
  args: {
    addOns: [COMPLIANCE_ADD_ON],
    onAdd: fn(),
    onRemove: fn(),
  },
} satisfies Meta<typeof AddOnsCard>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Available: Story = {};

export const Active: Story = {
  args: { addOns: [{ ...COMPLIANCE_ADD_ON, isActive: true }] },
};
