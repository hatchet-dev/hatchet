import { useCurrentTenantId } from '@/hooks/use-tenant';
import api from '@/lib/api';
import type { ScheduledWorkflowsBulkDeleteFilter } from '@/lib/api';
import { useQuery } from '@tanstack/react-query';

const PAGE_SIZE = 200;

export function useFilterCount(
  filter: ScheduledWorkflowsBulkDeleteFilter | undefined,
  enabled: boolean,
) {
  const { tenantId } = useCurrentTenantId();

  const query = useQuery({
    queryKey: ['scheduled-run:filter-count', tenantId, filter],
    queryFn: async () => {
      const first = await api.workflowScheduledList(tenantId, {
        ...filter,
        limit: PAGE_SIZE,
        offset: 0,
      });

      const numPages = first.data?.pagination?.num_pages ?? 0;
      if (numPages <= 1) {
        return first.data?.rows?.length ?? 0;
      }

      const last = await api.workflowScheduledList(tenantId, {
        ...filter,
        limit: PAGE_SIZE,
        offset: (numPages - 1) * PAGE_SIZE,
      });
      return (numPages - 1) * PAGE_SIZE + (last.data?.rows?.length ?? 0);
    },
    enabled: enabled && !!filter,
    retry: false,
    refetchOnWindowFocus: false,
  });

  // A destructive confirmation shouldn't show a cached count while a fresh
  // one loads.
  return {
    filterCount: query.isFetching ? undefined : query.data,
    isFilterCountLoading: query.isFetching,
    filterCountError: query.error ? query.error.message : undefined,
  };
}
