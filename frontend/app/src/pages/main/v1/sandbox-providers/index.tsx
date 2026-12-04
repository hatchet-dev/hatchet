import { CreateProviderDialog } from './components/create-provider-dialog';
import { SandboxGate } from './components/gate';
import { ProviderActionsMenu } from './components/provider-actions';
import { ProviderName } from './components/provider-icon';
import { ProviderStatusBadge } from './components/provider-status-badge';
import { useSandboxProviders } from './hooks/use-sandbox-providers';
import { DataTable } from '@/components/v1/molecules/data-table/data-table';
import {
  DataTableTimestamp,
  timestampColumnMeta,
} from '@/components/v1/molecules/data-table/data-table-timestamp';
import { EmptyState } from '@/components/v1/molecules/empty-state/empty-state';
import { Button } from '@/components/v1/ui/button';
import useCanWrite from '@/hooks/use-can-write';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import type { V1SandboxProvider } from '@/lib/api/generated/data-contracts';
import { appRoutes } from '@/router';
import { Link } from '@tanstack/react-router';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo, useState } from 'react';

export default function SandboxProvidersPage() {
  return (
    <SandboxGate>
      <SandboxProvidersPageContent />
    </SandboxGate>
  );
}

function SandboxProvidersPageContent() {
  const { tenantId } = useCurrentTenantId();
  const canWrite = useCanWrite();
  const {
    data,
    pageCount,
    pagination,
    setPagination,
    setPageSize,
    isLoading,
    isPlaceholderData,
    error,
  } = useSandboxProviders();
  const [isCreateOpen, setIsCreateOpen] = useState(false);

  const columns = useMemo<ColumnDef<V1SandboxProvider>[]>(
    () => [
      {
        id: 'name',
        header: 'Name',
        cell: ({ row }) => (
          <Link
            to={appRoutes.tenantSandboxProviderRoute.to}
            params={{
              tenant: tenantId,
              sandboxProvider: row.original.metadata.id,
            }}
            className="font-medium hover:underline"
          >
            {row.original.name}
          </Link>
        ),
      },
      {
        id: 'kind',
        header: 'Vendor',
        cell: ({ row }) => <ProviderName kind={row.original.kind} />,
      },
      {
        id: 'status',
        header: 'Status',
        cell: ({ row }) => <ProviderStatusBadge provider={row.original} />,
      },
      {
        id: 'created',
        header: 'Created',
        meta: timestampColumnMeta,
        cell: ({ row }) => (
          <DataTableTimestamp date={row.original.metadata.createdAt} />
        ),
      },
      {
        id: 'actions',
        header: '',
        cell: ({ row }) => (
          <div className="flex justify-end">
            <ProviderActionsMenu provider={row.original} />
          </div>
        ),
      },
    ],
    [tenantId],
  );

  if (error) {
    throw error;
  }

  return (
    <div className="flex h-full flex-col">
      <DataTable
        columns={columns}
        data={data}
        isLoading={isLoading}
        isPlaceholderData={isPlaceholderData}
        rightActions={
          data.length > 0 && canWrite
            ? [
                <Button
                  key="add"
                  variant="cta"
                  onClick={() => setIsCreateOpen(true)}
                >
                  Connect provider
                </Button>,
              ]
            : []
        }
        emptyState={
          <EmptyState
            title="No sandbox providers"
            description="Connect a vendor with your own API key to run sandboxes from the SDK."
            buttons={
              canWrite
                ? [
                    {
                      label: 'Connect provider',
                      onClick: () => setIsCreateOpen(true),
                    },
                  ]
                : undefined
            }
          />
        }
        showSelectedRows={false}
        pagination={pagination}
        setPagination={setPagination}
        onSetPageSize={setPageSize}
        pageCount={pageCount}
      />
      <CreateProviderDialog
        open={isCreateOpen}
        onOpenChange={setIsCreateOpen}
      />
    </div>
  );
}
