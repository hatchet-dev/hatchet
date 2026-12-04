import { DataTable } from './data-table';
import { ToolbarType } from './toolbar-type';
import { Button } from '@/components/v1/ui/button';
import type { Meta, StoryObj } from '@storybook/react-vite';
import type {
  ColumnDef,
  ColumnFiltersState,
  PaginationState,
} from '@tanstack/react-table';
import { useState } from 'react';
import { expect, userEvent, waitFor, within } from 'storybook/test';

type Row = { metadata: { id: string }; name: string };

const rows: Row[] = Array.from({ length: 5 }, (_, i) => ({
  metadata: { id: `row-${i}` },
  name: `a-long-workflow-name-that-widens-its-column-${i}`,
}));

// The action column holds a default-size button, the tallest cell content
// the app's tables commonly render.
const columns: ColumnDef<Row>[] = [
  { accessorKey: 'name', header: 'Name' },
  { id: 'status', header: 'Status', cell: () => 'Active' },
  {
    id: 'actions',
    header: '',
    cell: () => <Button variant="outline">Open</Button>,
  },
];

function LoadingThenLoaded() {
  const [loaded, setLoaded] = useState(false);
  const [pagination, setPagination] = useState<PaginationState>({
    pageIndex: 0,
    pageSize: 50,
  });

  return (
    <div className="flex h-[600px] flex-col gap-4">
      <Button className="self-start" onClick={() => setLoaded(true)}>
        Load rows
      </Button>
      <DataTable
        columns={columns}
        data={loaded ? rows : []}
        isLoading={!loaded}
        pagination={pagination}
        setPagination={setPagination}
        pageCount={1}
      />
    </div>
  );
}

const meta = {
  title: 'Molecules/DataTable',
  component: LoadingThenLoaded,
} satisfies Meta<typeof LoadingThenLoaded>;

export default meta;
type Story = StoryObj<typeof meta>;

const firstBodyRow = (canvasElement: HTMLElement) =>
  canvasElement.querySelector<HTMLTableRowElement>('tbody tr');

// Swapping skeleton rows for data must not move the table: placeholder rows
// are as tall as loaded rows, and loaded rows are new elements rather than
// the skeleton cells reflowed to the new column widths (which the browser
// reports as a layout shift).
export const LoadingSkeletonMatchesLoadedRows: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);

    const skeletonRow = firstBodyRow(canvasElement);
    await expect(skeletonRow).not.toBeNull();
    const skeletonHeight = skeletonRow!.getBoundingClientRect().height;
    const skeletonCell = skeletonRow!.querySelector('td');

    await userEvent.click(canvas.getByRole('button', { name: 'Load rows' }));
    await canvas.findByText(rows[0].name);

    await waitFor(() => {
      const loadedRow = firstBodyRow(canvasElement);
      expect(loadedRow!.getBoundingClientRect().height).toBe(skeletonHeight);
    });
    await expect(skeletonCell?.isConnected).toBe(false);
  },
};

function WithKeyValueFilter({
  initialFilters = [],
}: {
  initialFilters?: ColumnFiltersState;
}) {
  const [pagination, setPagination] = useState<PaginationState>({
    pageIndex: 0,
    pageSize: 50,
  });
  const [columnFilters, setColumnFilters] = useState(initialFilters);

  return (
    <DataTable
      columns={columns}
      data={rows}
      pagination={pagination}
      setPagination={setPagination}
      pageCount={1}
      columnFilters={columnFilters}
      setColumnFilters={setColumnFilters}
      filters={[
        { columnId: 'name', title: 'Metadata', type: ToolbarType.KeyValue },
      ]}
    />
  );
}

// The metadata filter's key and value inputs are labelled, so they can be
// found and announced by name.
export const KeyValueFilterInputsAreLabelled: Story = {
  render: () => <WithKeyValueFilter />,
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.click(canvas.getByRole('button', { name: 'Filters' }));

    await expect(await page.findByLabelText('Key')).toHaveAttribute(
      'placeholder',
      'ENV',
    );
    await expect(page.getByLabelText('Value')).toHaveAttribute(
      'placeholder',
      'PRODUCTION',
    );
  },
};

// Applied metadata pairs and the whole filter can be removed with icon-only
// buttons, which are found by names that say what they remove.
export const AppliedFilterButtonsAreNamed: Story = {
  render: () => (
    <WithKeyValueFilter
      initialFilters={[{ id: 'name', value: ['env:prod', 'region:eu'] }]}
    />
  ),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const page = within(canvasElement.ownerDocument.body);

    await userEvent.click(
      canvas.getByRole('button', { name: 'Filters, 1 active' }),
    );
    await userEvent.click(
      await page.findByRole('button', { name: 'Remove env:prod' }),
    );

    await expect(page.queryByText('prod')).not.toBeInTheDocument();
    await expect(page.getByText('eu')).toBeInTheDocument();
    await expect(
      page.getByRole('button', { name: 'Clear Metadata filter' }),
    ).toBeInTheDocument();
  },
};
