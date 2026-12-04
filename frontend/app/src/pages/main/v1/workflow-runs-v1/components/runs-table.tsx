import { TabOption } from '../$run/v2components/step-run-detail/step-run-detail';
import { TriggerWorkflowForm } from '../../workflows/$workflow/components/trigger-workflow-form';
import { useRunsContext } from '../hooks/runs-provider';
import { useReplayAsNew } from '../hooks/use-replay-as-new';
import type { AdditionalMetadataProp } from '../hooks/use-runs-table-filters';
import { RunsEmptyGraphic } from './runs-empty-graphic';
import { RunsFilterSidebar } from './runs-filter-sidebar';
import { RequestTimeoutCloudCTAEmptyState } from './runs-timeout-empty-state';
import {
  QueueMetricsButton,
  V1WorkflowRunsMetricsView,
} from './task-runs-metrics';
import { columns, TaskRunColumn } from './v1/task-runs-columns';
import type { DataPoint } from '@/components/v1/molecules/charts/zoomable';
import { ZoomableChart } from '@/components/v1/molecules/charts/zoomable';
import { DataTable } from '@/components/v1/molecules/data-table/data-table.tsx';
import { EmptyState } from '@/components/v1/molecules/empty-state/empty-state';
import { RetentionUpgradeDialog } from '@/components/v1/retention-upgrade-dialog';
import { CodeHighlighter } from '@/components/v1/ui/code-highlighter';
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { Loading } from '@/components/v1/ui/loading';
import { Separator } from '@/components/v1/ui/separator';
import { Skeleton } from '@/components/v1/ui/skeleton';
import { Toaster } from '@/components/v1/ui/toaster';
import { useRefetchInterval } from '@/contexts/refetch-interval-context';
import { FeatureFlagId, useIsFeatureEnabled } from '@/hooks/use-feature-flags';
import { useSidePanel } from '@/hooks/use-side-panel';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import { queries, V1TaskStatus } from '@/lib/api';
import { withPolling } from '@/lib/api/polling';
import { docsPages } from '@/lib/generated/docs';
import { timeWindowLabel } from '@/lib/utils/retention';
import { useQuery } from '@tanstack/react-query';
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react';

const GetWorkflowChart = () => {
  const { tenantId } = useCurrentTenantId();
  const { refetchInterval } = useRefetchInterval();

  const {
    filters: { apiFilters, setCustomTimeRange },
  } = useRunsContext();

  const zoom = useCallback(
    (createdAfter: string, createdBefore: string) => {
      setCustomTimeRange({
        start: createdAfter,
        end: createdBefore,
      });
    },
    [setCustomTimeRange],
  );

  const workflowRunEventsMetricsQuery = useQuery({
    ...withPolling(
      queries.v1TaskRuns.pointMetrics(tenantId, {
        createdAfter: apiFilters.since,
        finishedBefore: apiFilters.until,
      }),
      refetchInterval,
    ),
    placeholderData: (prev) => prev,
  });

  if (workflowRunEventsMetricsQuery.isLoading) {
    return <Skeleton className="h-24 w-full" />;
  }

  return (
    <ZoomableChart
      kind="bar"
      data={
        workflowRunEventsMetricsQuery.data?.results?.map(
          (result): DataPoint<'SUCCEEDED' | 'FAILED'> => ({
            date: result.time,
            SUCCEEDED: result.SUCCEEDED,
            FAILED: result.FAILED,
          }),
        ) || []
      }
      colors={{
        SUCCEEDED: 'rgb(34 197 94 / 0.5)',
        FAILED: 'hsl(var(--destructive))',
      }}
      zoom={zoom}
      showYAxis={false}
      stacked
      yScale="sqrt"
      className="h-24 min-h-24"
    />
  );
};

export function RunsTable({ leftLabel }: { leftLabel?: string }) {
  const { tenantId } = useCurrentTenantId();
  const sidePanel = useSidePanel();
  const { setIsFrozen } = useRefetchInterval();

  const {
    filters,
    toolbarFilters,
    tableRows,
    numPages,
    isRunsLoading,
    isStatusCountsLoading,
    isQueueMetricsLoading,
    isRefetching,
    queueMetrics,
    actionModalParams,
    selectedActionType,
    pagination,
    columnVisibility,
    rowSelection,
    showTriggerWorkflow,
    showQueueMetrics,
    display: { hideMetrics, hideCounts, hideColumnToggle, hiddenFilters },
    actions: {
      refetchRuns,
      refetchMetrics,
      getRowId,
      setPageSize,
      setPagination,
      setColumnVisibility,
      setRowSelection,
      setShowTriggerWorkflow,
      setShowQueueMetrics,
    },
    fetchTimedOut,
  } = useRunsContext();

  const { isEnabled: isSidebarEnabled } = useIsFeatureEnabled(
    FeatureFlagId.RunsFilterSidebarEnabled,
    false,
  );
  const sidebarLayout = isSidebarEnabled === true;

  const [selectedAdditionalMetaRunId, setSelectedAdditionalMetaRunId] =
    useState<string | null>(null);

  // The column handlers must stay stable across renders: the columns are
  // rebuilt when a handler changes, and flexRender then remounts every cell,
  // which drops keyboard focus and open cell popovers on each poll. The
  // filters (and their setters) are new on every render, so the handlers
  // read the latest ones through a ref.
  const { open: openSidePanel } = sidePanel;
  const filtersRef = useRef(filters);
  useLayoutEffect(() => {
    filtersRef.current = filters;
  });

  const handleTaskRunIdClick = useCallback(
    (taskRunId: string) => {
      openSidePanel({
        type: 'task-run-details',
        content: {
          taskRunId,
          defaultOpenTab: TabOption.Activity,
          showViewTaskRunButton: true,
        },
      });
    },
    [openSidePanel],
  );

  const handleAdditionalMetadataOpenChange = useCallback(
    (rowId: string, open: boolean) => {
      if (open) {
        setSelectedAdditionalMetaRunId(rowId);
        setIsFrozen(true);
      } else {
        setSelectedAdditionalMetaRunId(null);
        setIsFrozen(false);
      }
    },
    [setIsFrozen],
  );

  const handleAdditionalMetadataClick = useCallback(
    (m: AdditionalMetadataProp) => {
      filtersRef.current.setAdditionalMetadata(m);
    },
    [],
  );

  const handleIdempotencyKeyClick = useCallback((idempotencyKey: string) => {
    filtersRef.current.setIdempotencyKey(idempotencyKey);
  }, []);

  const {
    canReplayAsNew,
    replayAsNew,
    dialog: replayAsNewDialog,
  } = useReplayAsNew();

  const tableColumns = useMemo(
    () =>
      columns(
        tenantId,
        selectedAdditionalMetaRunId,
        handleAdditionalMetadataClick,
        handleTaskRunIdClick,
        handleAdditionalMetadataOpenChange,
        handleIdempotencyKeyClick,
        canReplayAsNew ? replayAsNew : undefined,
      ),
    [
      tenantId,
      selectedAdditionalMetaRunId,
      handleAdditionalMetadataClick,
      handleTaskRunIdClick,
      handleAdditionalMetadataOpenChange,
      handleIdempotencyKeyClick,
      canReplayAsNew,
      replayAsNew,
    ],
  );

  const handleRefresh = useCallback(() => {
    refetchRuns();
    refetchMetrics();
  }, [refetchRuns, refetchMetrics]);

  useEffect(() => {
    if (filters.isCustomTimeRange) {
      return;
    }

    const interval = setInterval(() => {
      filters.updateCurrentTimeWindow();
    }, 60 * 1000);

    return () => clearInterval(interval);
  }, [filters, filters.isCustomTimeRange, filters.updateCurrentTimeWindow]);

  const allStatusCount = Object.values(V1TaskStatus).length;
  const hasActiveFilters =
    (filters.apiFilters.statuses?.length ?? allStatusCount) < allStatusCount ||
    (filters.apiFilters.workflowIds?.length ?? 0) > 0 ||
    (filters.apiFilters.additionalMetadata?.length ?? 0) > 0 ||
    !!filters.apiFilters.runningFilter ||
    filters.isCustomTimeRange ||
    filters.timeWindow !== '1d';
  const windowLabel = timeWindowLabel(filters.timeWindow);

  const endActions =
    sidebarLayout && !hideCounts && !hideMetrics
      ? [<QueueMetricsButton key="queue-metrics" />]
      : [];

  const leftActions = [
    ...(!sidebarLayout && !hideCounts
      ? [
          <div key="metrics" className="mr-auto flex justify-start">
            {isStatusCountsLoading ? (
              <Skeleton className="h-8 w-[40vw] max-w-[800px]" />
            ) : (
              <V1WorkflowRunsMetricsView />
            )}
          </div>,
        ]
      : []),
    ...(leftLabel
      ? [
          <span
            key="left-label"
            className="mr-auto flex justify-start font-medium"
          >
            {leftLabel}
          </span>,
        ]
      : []),
  ];

  const content = (
    <>
      <Toaster />

      <TriggerWorkflowForm
        defaultWorkflow={undefined}
        show={showTriggerWorkflow}
        onClose={() => setShowTriggerWorkflow(false)}
      />

      {replayAsNewDialog}

      {!hideMetrics && (
        <Dialog open={showQueueMetrics} onOpenChange={setShowQueueMetrics}>
          <DialogContent className="w-fit min-w-[500px] max-w-[80%]">
            <DialogHeader>
              <DialogTitle>Queue Metrics</DialogTitle>
            </DialogHeader>
            <Separator />
            {!queueMetrics || isQueueMetricsLoading ? (
              <Loading />
            ) : (
              <CodeHighlighter
                language="json"
                className="max-h-[400px] overflow-y-auto"
                code={JSON.stringify(queueMetrics || '{}', null, 2)}
              />
            )}
          </DialogContent>
        </Dialog>
      )}

      {!hideMetrics && <GetWorkflowChart />}

      <RetentionUpgradeDialog
        attempt={filters.retentionGate.attempt}
        retentionPeriod={filters.retentionPeriod}
        onClose={filters.retentionGate.close}
      />

      <div className="min-h-0 flex-1">
        <DataTable
          emptyState={
            fetchTimedOut ? (
              <RequestTimeoutCloudCTAEmptyState utmCampaign="runs" />
            ) : hasActiveFilters ? (
              <EmptyState
                graphic={<RunsEmptyGraphic />}
                title="No runs matching your filters"
                buttons={[
                  { label: 'Clear filters', onClick: filters.resetFilters },
                ]}
              />
            ) : (
              <EmptyState
                title="No runs found"
                description={`No runs in the last ${windowLabel}.`}
                docPage={docsPages.v1.quickstart}
                docLabel="Learn about running tasks"
                buttons={
                  filters.isDefaultOneDayWindow
                    ? [
                        {
                          label: 'Search all retained history',
                          onClick: filters.searchAllRetainedHistory,
                        },
                      ]
                    : undefined
                }
              />
            )
          }
          isLoading={isRunsLoading}
          columns={tableColumns}
          columnVisibility={columnVisibility}
          setColumnVisibility={setColumnVisibility}
          data={tableRows}
          filters={toolbarFilters}
          leftActions={leftActions}
          endActions={endActions}
          columnFilters={filters.columnFilters}
          setColumnFilters={(updaterOrValue) => {
            if (typeof updaterOrValue === 'function') {
              filters.setColumnFilters(updaterOrValue(filters.columnFilters));
            } else {
              filters.setColumnFilters(updaterOrValue);
            }
          }}
          pagination={pagination}
          setPagination={setPagination}
          onSetPageSize={setPageSize}
          rowSelection={rowSelection}
          setRowSelection={setRowSelection}
          pageCount={numPages}
          showColumnToggle={!hideColumnToggle}
          getSubRows={(row) => row.children || []}
          getRowId={getRowId}
          hiddenFilters={hiddenFilters}
          columnKeyToName={TaskRunColumn}
          refetchProps={{
            isRefetching,
            onRefetch: handleRefresh,
          }}
          tableActions={{
            showTableActions: true,
            onTriggerWorkflow: () => setShowTriggerWorkflow(true),
            selectedActionType,
            actionModalParams,
          }}
          onResetFilters={filters.resetFilters}
          filtersInSidebar={sidebarLayout}
        />
      </div>
    </>
  );

  if (!sidebarLayout) {
    return (
      <div className="flex h-full flex-col gap-y-2 overflow-hidden">
        {content}
      </div>
    );
  }

  return (
    <div className="runs-layout h-full">
      <div className="runs-layout-inner">
        <RunsFilterSidebar />
        <div className="flex min-h-0 min-w-0 flex-1 flex-col gap-y-2 overflow-hidden">
          {content}
        </div>
      </div>
    </div>
  );
}
