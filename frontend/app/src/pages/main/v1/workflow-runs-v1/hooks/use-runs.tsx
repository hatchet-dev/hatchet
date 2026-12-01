import { useRefetchInterval } from '@/contexts/refetch-interval-context';
import useControlPlane from '@/hooks/use-control-plane';
import { usePagination } from '@/hooks/use-pagination';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import type {
  V1AdditionalMetadataOperator,
  V1RunningFilter,
  V1TaskSummary,
  V1TaskStatus,
} from '@/lib/api';
import { queries } from '@/lib/api';
import { withPolling } from '@/lib/api/polling';
import { UNKNOWN_PAGE_COUNT } from '@/lib/pagination';
import { useQuery } from '@tanstack/react-query';
import type { RowSelectionState } from '@tanstack/react-table';
import { useCallback, useMemo, useState } from 'react';

type UseRunsProps = {
  key: string;
  rowSelection: RowSelectionState;
  createdAfter?: string;
  finishedBefore?: string;
  statuses?: V1TaskStatus[];
  runningFilter?: V1RunningFilter;
  additionalMetadata?: string[];
  idempotencyKeys?: string[];
  additionalMetadataOperator?: V1AdditionalMetadataOperator;
  workerId: string | undefined;
  workflowIds?: string[];
  parentTaskExternalId: string | undefined;
  triggeringEventExternalId?: string | undefined;
  onlyTasks: boolean;
  disablePagination?: boolean;
  enabled?: boolean;
};

export const useRuns = ({
  key,
  rowSelection,
  createdAfter,
  finishedBefore,
  statuses,
  runningFilter,
  additionalMetadata,
  idempotencyKeys,
  additionalMetadataOperator,
  workerId,
  workflowIds,
  parentTaskExternalId,
  triggeringEventExternalId,
  onlyTasks,
  disablePagination = false,
  enabled = true,
}: UseRunsProps) => {
  const { isSelfHosted } = useControlPlane();
  const { tenantId } = useCurrentTenantId();
  const { refetchInterval } = useRefetchInterval();
  const { offset, pagination, setPageSize, setPagination } = usePagination({
    key: 'runs-table-' + key,
    resetPageOnChange: [
      createdAfter,
      finishedBefore,
      statuses,
      runningFilter,
      additionalMetadata,
      idempotencyKeys,
      additionalMetadataOperator,
      workerId,
      workflowIds,
      parentTaskExternalId,
      triggeringEventExternalId,
      onlyTasks,
    ],
  });

  const [initialRenderTime] = useState(() =>
    new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString(),
  );
  const since = useMemo(
    () =>
      // hack - when a parentTaskExternalId is provided, we want to show all child tasks regardless
      // of how long ago they were run
      parentTaskExternalId
        ? new Date(Date.now() - 31 * 24 * 60 * 60 * 1000).toISOString()
        : createdAfter || initialRenderTime,
    [createdAfter, initialRenderTime, parentTaskExternalId],
  );

  const filters = {
    statuses: statuses && statuses.length > 0 ? statuses : undefined,
    workflow_ids: workflowIds && workflowIds.length > 0 ? workflowIds : [],
    parent_task_external_id: parentTaskExternalId,
    since,
    until: finishedBefore,
    additional_metadata: additionalMetadata,
    idempotency_keys: idempotencyKeys,
    additional_metadata_operator: additionalMetadataOperator,
    worker_id: workerId,
    only_tasks: onlyTasks,
    triggering_event_external_id: triggeringEventExternalId,
    running_filter: runningFilter,
  };
  const pollingInterval =
    Object.keys(rowSelection).length > 0 ? false : refetchInterval;

  const listTasksQuery = useQuery({
    ...withPolling(
      queries.v1WorkflowRuns.list(
        tenantId,
        {
          ...filters,
          offset: disablePagination ? 0 : offset,
          limit: disablePagination ? 500 : pagination.pageSize,
          include_payloads: false,
        },
        isSelfHosted,
      ),
      pollingInterval,
    ),
    enabled,
  });

  const countQuery = useQuery({
    ...withPolling(
      queries.v1WorkflowRuns.count(tenantId, filters, isSelfHosted),
      pollingInterval,
    ),
    enabled: enabled && !disablePagination,
  });

  const getRowId = useCallback((row: V1TaskSummary) => {
    return row.metadata.id;
  }, []);

  const tasks =
    listTasksQuery.data === 'timeout' ? undefined : listTasksQuery.data;
  const tableRows = useMemo(() => {
    return tasks?.rows || [];
  }, [tasks]);

  const totalCount =
    typeof countQuery.data === 'number' ? countQuery.data : undefined;
  const isCurrentPageTheLastPage =
    tasks !== undefined && tableRows.length < pagination.pageSize;
  const numPages =
    totalCount !== undefined
      ? Math.ceil(totalCount / pagination.pageSize)
      : isCurrentPageTheLastPage
        ? pagination.pageIndex + 1
        : UNKNOWN_PAGE_COUNT;

  const selectedRuns = useMemo(() => {
    return Object.entries(rowSelection)
      .filter(([, selected]) => !!selected)
      .map(([id]) => {
        const findRow = (rows: V1TaskSummary[]): V1TaskSummary | undefined => {
          for (const row of rows) {
            if (row.metadata.id === id) {
              return row;
            }
            if (row.children) {
              const childRow = findRow(row.children);
              if (childRow) {
                return childRow;
              }
            }
          }
          return undefined;
        };

        return findRow(tableRows);
      })
      .filter((row) => row !== undefined) as V1TaskSummary[];
  }, [rowSelection, tableRows]);

  if (listTasksQuery.data === 'timeout') {
    return {
      numPages: 0,
      tableRows: [],
      selectedRuns: [],
      refetch: listTasksQuery.refetch,
      isLoading: listTasksQuery.isLoading,
      isError: listTasksQuery.isError,
      isFetching: listTasksQuery.isFetching,
      getRowId,
      isRefetching: listTasksQuery.isRefetching,
      pagination,
      setPagination,
      setPageSize,
      fetchTimedOut: true,
    };
  }

  return {
    numPages,
    tableRows,
    selectedRuns,
    refetch: listTasksQuery.refetch,
    isLoading: listTasksQuery.isLoading,
    isError: listTasksQuery.isError,
    isFetching: listTasksQuery.isFetching,
    getRowId,
    isRefetching: listTasksQuery.isRefetching,
    pagination,
    setPagination,
    setPageSize,
    fetchTimedOut: false,
  };
};
