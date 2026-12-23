import {
  useInMemoryCopyOfRunsFilters,
  useRunsContext,
} from '../workflow-runs-v1/hooks/runs-provider';
import { useToast } from '@/components/v1/hooks/use-toast';
import type { IDGetter } from '@/components/v1/molecules/data-table/data-table';
import type { DataTableOptionsContentProps } from '@/components/v1/molecules/data-table/data-table-options';
import { DataTableOptionsContent } from '@/components/v1/molecules/data-table/data-table-options';
import { RetentionUpgradeDialog } from '@/components/v1/retention-upgrade-dialog';
import { Button } from '@/components/v1/ui/button';
import {
  DialogTitle,
  Dialog,
  DialogContent,
  DialogHeader,
} from '@/components/v1/ui/dialog';
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from '@/components/v1/ui/tooltip';
import useCanWrite from '@/hooks/use-can-write';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import type { V1CancelTaskRequest, V1ReplayTaskRequest } from '@/lib/api';
import api, { queries } from '@/lib/api';
import { useApiError } from '@/lib/hooks';
import { cn } from '@/lib/utils';
import { appRoutes } from '@/router';
import { XCircleIcon } from '@heroicons/react/24/outline';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { getCoreRowModel, useReactTable } from '@tanstack/react-table';
import { capitalize } from 'lodash';
import { Repeat1 } from 'lucide-react';
import { useCallback } from 'react';

export type ActionType = 'cancel' | 'replay';

export type BaseTaskRunActionParams =
  | {
      filter?: never;
      externalIds: NonNullable<V1CancelTaskRequest['externalIds']>;
    }
  | {
      filter: NonNullable<V1CancelTaskRequest['filter']>;
      externalIds?: never;
    };

type TaskRunActionsParams =
  | {
      actionType: 'cancel';
      filter?: never;
      externalIds: NonNullable<V1CancelTaskRequest['externalIds']>;
    }
  | {
      actionType: 'cancel';
      filter: NonNullable<V1CancelTaskRequest['filter']>;
      externalIds?: never;
    }
  | {
      actionType: 'replay';
      filter?: never;
      externalIds: NonNullable<V1ReplayTaskRequest['externalIds']>;
    }
  | {
      actionType: 'replay';
      filter: NonNullable<V1ReplayTaskRequest['filter']>;
      externalIds?: never;
    };

const useTaskRunActions = () => {
  const { tenantId } = useCurrentTenantId();
  const navigate = useNavigate();
  const { toast } = useToast();

  const { handleApiError } = useApiError({});

  const onActionSubmit = useCallback(
    (actionType: ActionType) => {
      toast({
        title: `${capitalize(actionType)} request submitted`,
        description: `No need to hit '${capitalize(actionType)}' again.`,
      });
    },
    [toast],
  );

  const handleActionProcessed = useCallback(
    (action: 'cancel' | 'replay', ids: string[]) => {
      const prefix = action === 'cancel' ? 'Canceling' : 'Replaying';
      const count = ids.length;

      const t = toast({
        title:
          count === 0
            ? `${prefix} task runs`
            : `${prefix} ${count} task run${count > 1 ? 's' : ''}`,
        description: `This may take a few seconds. You don't need to hit ${action} again.`,
      });

      setTimeout(() => {
        t.dismiss();
      }, 5000);
    },
    [toast],
  );

  const { mutateAsync: handleAction } = useMutation({
    mutationKey: ['task-run:action'],
    mutationFn: async (params: TaskRunActionsParams) => {
      const actionType: ActionType = params.actionType;

      switch (actionType) {
        case 'cancel':
          return api.v1TaskCancel(tenantId, params);
        case 'replay':
          return api.v1TaskReplay(tenantId, params);
        default: {
          const exhaustiveCheck: never = actionType;
          throw new Error(`Unhandled action type: ${exhaustiveCheck}`);
        }
      }
    },
    onError: handleApiError,
    onMutate: (params) => {
      onActionSubmit(params.actionType);
    },
  });

  const handleTaskRunActionInner = useCallback(
    async (params: TaskRunActionsParams) => {
      const resp = await handleAction(params).catch(() => undefined);

      if (resp?.data?.bulkActionRunExternalId) {
        void navigate({
          to: appRoutes.tenantRunRoute.to,
          params: { tenant: tenantId, run: resp.data.bulkActionRunExternalId },
          search: { wasRedirectedFromTrigger: true },
        });
        return;
      }

      if (resp?.data?.ids) {
        handleActionProcessed(params.actionType, resp.data.ids);
      }
    },
    [handleAction, handleActionProcessed, navigate, tenantId],
  );

  const handleTaskRunAction = useCallback(
    (params: TaskRunActionsParams) => {
      if (params.externalIds?.length) {
        void handleTaskRunActionInner({
          actionType: params.actionType,
          externalIds: params.externalIds,
        });
      } else if (
        params.filter &&
        Object.values(params.filter).some((filter) => !!filter)
      ) {
        void handleTaskRunActionInner({
          actionType: params.actionType,
          filter: params.filter,
        });
      }
    },
    [handleTaskRunActionInner],
  );

  return { handleTaskRunAction };
};

type ConfirmActionModalProps = {
  actionType: ActionType;
  params: BaseTaskRunActionParams;
};

const actionTypeToLabel = (actionType: ActionType) => {
  switch (actionType) {
    case 'cancel':
      return 'Cancel';
    case 'replay':
      return 'Replay';
    default: {
      const exhaustiveCheck: never = actionType;
      throw new Error(`Unhandled action type: ${exhaustiveCheck}`);
    }
  }
};

type ModalContentProps = {
  label: string;
  params: BaseTaskRunActionParams;
};

const CancelByExternalIdsContent = ({ label, params }: ModalContentProps) => {
  const { tenantId } = useCurrentTenantId();

  const { data, isLoading, isError } = useQuery({
    ...queries.v1WorkflowRuns.listDisplayNames(
      tenantId,
      params.externalIds || [],
    ),
    enabled: !!params.externalIds,
  });

  if (isLoading || isError) {
    return null;
  }

  const displayNames = data?.rows || [];

  return (
    <div className="flex flex-col gap-y-4">
      <p className="text-md">
        Confirm to {label.toLowerCase()} the following runs:
      </p>
      <ul className="ml-4 list-disc pl-4">
        {displayNames?.slice(0, 10).map((record) => (
          <li className="font-semibold" key={record.metadata.id}>
            {record.displayName}
          </li>
        ))}
        {(displayNames.length || 0) > 10 && (
          <li>{(displayNames.length || 0) - 10} more</li>
        )}
      </ul>
    </div>
  );
};

const noRows: never[] = [];

// The filters start as a copy of the runs table's filters. Changing them here
// must not change the runs table, so the copy is never written to the URL.
function ConfirmActionOnFilter<TData extends IDGetter<TData>>({
  actionType,
  label,
  table,
  columnKeyToName,
  hiddenFilters,
}: {
  actionType: ActionType;
  label: string;
} & Pick<
  DataTableOptionsContentProps<TData>,
  'table' | 'columnKeyToName' | 'hiddenFilters'
>) {
  const { handleTaskRunAction } = useTaskRunActions();
  const {
    actions: { setIsActionModalOpen },
  } = useRunsContext();

  const { filters: formFilters, toolbarFilters: formToolbarFilters } =
    useInMemoryCopyOfRunsFilters();
  const formTable = useReactTable({
    data: noRows,
    columns: table.options.columns,
    state: { columnFilters: formFilters.columnFilters },
    onColumnFiltersChange: (updaterOrValue) =>
      formFilters.setColumnFilters(
        typeof updaterOrValue === 'function'
          ? updaterOrValue(formFilters.columnFilters)
          : updaterOrValue,
      ),
    getCoreRowModel: getCoreRowModel(),
    manualFiltering: true,
  });

  return (
    <ConfirmActionLayout
      onConfirm={() =>
        handleTaskRunAction({ actionType, filter: formFilters.apiFilters })
      }
      onClose={() => setIsActionModalOpen(false)}
    >
      <div className="space-y-6">
        <p className="text-sm text-muted-foreground">
          Confirm to {label.toLowerCase()} all runs matching the following
          filters:
        </p>
        <DataTableOptionsContent
          table={formTable}
          filters={formToolbarFilters}
          columnKeyToName={columnKeyToName}
          hiddenFilters={hiddenFilters}
          showColumnVisibility={false}
        />
      </div>
      <RetentionUpgradeDialog
        attempt={formFilters.retentionGate.attempt}
        retentionPeriod={formFilters.retentionPeriod}
        onClose={formFilters.retentionGate.close}
      />
    </ConfirmActionLayout>
  );
}

function ConfirmActionLayout({
  children,
  onConfirm,
  onClose,
}: {
  children: React.ReactNode;
  onConfirm: () => void;
  onClose: () => void;
}) {
  return (
    <div className="flex min-w-0 flex-col space-y-4">
      <div className="text-sm text-muted-foreground">{children}</div>

      <div className="flex flex-row items-center justify-end gap-3 border-t pt-4">
        <Button onClick={onClose} variant="outline">
          Close
        </Button>
        <Button
          onClick={() => {
            onConfirm();
            onClose();
          }}
        >
          Confirm
        </Button>
      </div>
    </div>
  );
}

export function ConfirmActionModal<TData extends IDGetter<TData>>({
  actionType,
  params,
  table,
  columnKeyToName,
  hiddenFilters,
}: ConfirmActionModalProps &
  Pick<
    DataTableOptionsContentProps<TData>,
    'table' | 'columnKeyToName' | 'hiddenFilters'
  >) {
  const label = actionTypeToLabel(actionType);
  const { handleTaskRunAction } = useTaskRunActions();
  const {
    isActionModalOpen,
    actions: { setIsActionModalOpen },
  } = useRunsContext();

  return (
    <Dialog open={isActionModalOpen} onOpenChange={setIsActionModalOpen}>
      <DialogContent className="max-h-[90%] overflow-auto py-8 sm:max-w-[700px]">
        <DialogHeader className="gap-2">
          <div className="flex w-full flex-row items-center justify-between">
            <DialogTitle>{label} runs</DialogTitle>
          </div>
        </DialogHeader>

        {params.externalIds?.length ? (
          <ConfirmActionLayout
            onConfirm={() =>
              handleTaskRunAction({
                actionType,
                externalIds: params.externalIds,
              })
            }
            onClose={() => setIsActionModalOpen(false)}
          >
            <CancelByExternalIdsContent label={label} params={params} />
          </ConfirmActionLayout>
        ) : (
          <ConfirmActionOnFilter
            actionType={actionType}
            label={label}
            table={table}
            columnKeyToName={columnKeyToName}
            hiddenFilters={hiddenFilters}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

const BaseActionButton = ({
  disabled,
  params,
  icon,
  label,
  showModal,
  showLabel,
  className,
  labelClassName,
}: {
  disabled: boolean;
  params: TaskRunActionsParams;
  icon: JSX.Element;
  label: string;
  showLabel: boolean;
  showModal: boolean;
  className?: string;
  labelClassName?: string;
}) => {
  const { handleTaskRunAction } = useTaskRunActions();
  const {
    actions: { setIsActionModalOpen, setSelectedActionType },
  } = useRunsContext();

  return (
    <TooltipProvider>
      <Tooltip>
        <TooltipTrigger asChild>
          <Button
            size={'sm'}
            className={cn('text-sm gap-2', className)}
            variant={'outline'}
            disabled={disabled}
            onClick={() => {
              setSelectedActionType(params.actionType);

              if (!showModal) {
                handleTaskRunAction(params);
                return;
              }

              setIsActionModalOpen(true);
            }}
          >
            {icon}
            {showLabel && <span className={labelClassName}>{label}</span>}
          </Button>
        </TooltipTrigger>
        <TooltipContent>{label}</TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
};

export const TaskRunActionButton = ({
  actionType,
  disabled,
  paramOverrides,
  showModal,
  showLabel,
  className,
  labelClassName,
}: {
  actionType: ActionType;
  disabled: boolean;
  paramOverrides?: BaseTaskRunActionParams;
  showModal: boolean;
  showLabel: boolean;
  className?: string;
  labelClassName?: string;
}) => {
  const { actionModalParams } = useRunsContext();
  const params = paramOverrides || actionModalParams;
  const canWrite = useCanWrite();

  switch (actionType) {
    case 'cancel':
      return (
        <BaseActionButton
          disabled={disabled || !canWrite}
          params={{ ...params, actionType: 'cancel' }}
          icon={<XCircleIcon className="size-4" />}
          label={'Cancel'}
          showModal={showModal}
          className={className}
          showLabel={showLabel}
          labelClassName={labelClassName}
        />
      );
    case 'replay':
      return (
        <BaseActionButton
          disabled={disabled || !canWrite}
          params={{ ...params, actionType: 'replay' }}
          icon={<Repeat1 className="size-4" />}
          label={'Replay'}
          showModal={showModal}
          className={className}
          showLabel={showLabel}
          labelClassName={labelClassName}
        />
      );
    default: {
      const exhaustiveCheck: never = actionType;
      throw new Error(`Unhandled action type: ${exhaustiveCheck}`);
    }
  }
};
