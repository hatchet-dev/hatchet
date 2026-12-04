import { AdditionalMetadata } from './additional-metadata';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { expect, fn, userEvent, waitFor, within } from 'storybook/test';

function MetadataPopover(props: {
  onClick: (click: { key: string; value: unknown }) => void;
}) {
  const [isOpen, setIsOpen] = useState(false);
  return (
    <AdditionalMetadata
      metadata={{ env: 'prod', customer_id: 'cus_8801' }}
      isOpen={isOpen}
      onOpenChange={setIsOpen}
      onClick={props.onClick}
    />
  );
}

const meta = {
  title: 'Events/AdditionalMetadata',
  component: MetadataPopover,
  args: { onClick: fn() },
} satisfies Meta<typeof MetadataPopover>;

export default meta;
type Story = StoryObj<typeof meta>;

// Keyboard users can open the metadata and filter by an entry, the same
// way a click does.
export const FilterByEntryWithKeyboard: Story = {
  play: async ({ args, canvasElement }) => {
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.tab();
    await userEvent.keyboard('{Enter}');
    const entry = await page.findByRole('button', { name: /^env/ });

    await waitFor(() => expect(entry).toBeVisible());
    entry.focus();
    await userEvent.keyboard('{Enter}');

    await expect(args.onClick).toHaveBeenCalledWith({
      key: 'env',
      value: 'prod',
    });
  },
};
