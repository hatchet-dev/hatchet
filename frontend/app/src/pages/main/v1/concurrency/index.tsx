import { strategyRef } from './components/concurrency-format';
import { StrategiesPanel } from './components/strategies-panel';
import { TotalsStrip } from './components/totals-strip';
import {
  STRATEGIES_PAGE_SIZE,
  useConcurrencyStrategies,
  useConcurrencyTotals,
} from './hooks/use-concurrency';
import type { ConcurrencySearch } from './search';
import { normalizeConcurrencySearch } from './search';
import { EmptyState } from '@/components/v1/molecules/empty-state/empty-state';
import { FeatureFlagId, useIsFeatureEnabled } from '@/hooks/use-feature-flags';
import { useLiveClock } from '@/hooks/use-live-clock';
import { useSidePanel } from '@/hooks/use-side-panel';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import type { V1ConcurrencyStrategy } from '@/lib/api';
import { queries } from '@/lib/api';
import { docsPages } from '@/lib/generated/docs';
import { NotFound } from '@/pages/error/components/not-found';
import { tenantConcurrencyRoute } from '@/router';
import { useQueryClient } from '@tanstack/react-query';
import { useEffect, useMemo, useRef } from 'react';

export default function ConcurrencyPage() {
  const { tenantId } = useCurrentTenantId();
  const { isEnabled, isLoading } = useIsFeatureEnabled(
    FeatureFlagId.ConcurrencyPageEnabled,
    false,
  );

  if (isLoading) {
    return null;
  }

  if (!isEnabled) {
    return <NotFound />;
  }

  return <Concurrency key={tenantId} tenantId={tenantId} />;
}

type ConcurrencyProps = { tenantId: string };

function Concurrency({ tenantId }: ConcurrencyProps) {
  // ticks so elapsed-time cells stay live between refetches
  const now = useLiveClock(true, 1000);
  const queryClient = useQueryClient();
  const { data, isLoading, isRefetching, error, refetch } =
    useConcurrencyStrategies(tenantId);

  const totals = useConcurrencyTotals(tenantId);

  const refresh = () => {
    void refetch();
    void totals.refetch();
    void queryClient.invalidateQueries({
      queryKey: [
        ...queries.v1Concurrency.keys._def,
        'v1:concurrency:keys',
        tenantId,
      ],
    });
  };

  const view = tenantConcurrencyRoute.useSearch();
  const navigate = tenantConcurrencyRoute.useNavigate();

  const selectedRef = view.strategy;

  const updateView = (patch: ConcurrencySearch) =>
    void navigate({
      search: normalizeConcurrencySearch({ ...view, ...patch }),
      replace: true,
    });

  const sidePanel = useSidePanel();

  const all = useMemo(() => data?.rows ?? [], [data]);

  const numPages = Math.ceil(all.length / STRATEGIES_PAGE_SIZE);
  // clamped so a page emptied by strategies going away shows the last page instead
  const page = Math.min((view.page ?? 1) - 1, Math.max(numPages - 1, 0));
  const pageRows = all.slice(
    page * STRATEGIES_PAGE_SIZE,
    (page + 1) * STRATEGIES_PAGE_SIZE,
  );

  const openKeys = (ref: string, initialSearch?: string) =>
    sidePanel.open({
      type: 'concurrency-keys',
      content: { tenantId, strategy: ref, initialSearch },
    });

  const selectStrategy = (s: V1ConcurrencyStrategy) => {
    updateView({ strategy: strategyRef(s) });
    openKeys(strategyRef(s));
  };

  // turns to the strategy's page so it is always visible
  const openKey = (s: V1ConcurrencyStrategy, key: string) => {
    const index = all.findIndex((x) => strategyRef(x) === strategyRef(s));

    updateView({
      strategy: strategyRef(s),
      page: Math.floor(Math.max(index, 0) / STRATEGIES_PAGE_SIZE) + 1,
    });
    openKeys(strategyRef(s), key);
  };

  // a link carrying ?strategy= opens that strategy's keys once the strategies load
  const restored = useRef(false);

  useEffect(() => {
    if (restored.current || isLoading) {
      return;
    }

    restored.current = true;

    if (selectedRef && all.some((s) => strategyRef(s) === selectedRef)) {
      sidePanel.open({
        type: 'concurrency-keys',
        content: { tenantId, strategy: selectedRef },
      });
    }
  }, [isLoading, all, selectedRef, sidePanel, tenantId]);

  // closing the side panel clears the selection
  const wasOpen = useRef(sidePanel.isOpen);

  useEffect(() => {
    if (wasOpen.current && !sidePanel.isOpen) {
      void navigate({
        search: (prev) =>
          normalizeConcurrencySearch({ ...prev, strategy: undefined }),
        replace: true,
      });
    }

    wasOpen.current = sidePanel.isOpen;
  }, [sidePanel.isOpen, navigate]);

  return (
    <div className="flex h-full min-w-0 flex-col gap-3">
      <h1 className="text-lg font-semibold">Concurrency</h1>

      {error ? (
        <div className="rounded-lg px-4 py-8 text-center text-sm text-destructive ring-1 ring-border/50">
          Could not load concurrency strategies.
        </div>
      ) : !isLoading && all.length === 0 ? (
        <div className="rounded-lg px-4 py-16 ring-1 ring-border/50">
          <EmptyState
            title="No concurrency strategies"
            description="Concurrency strategies limit how many runs can execute at once."
            docPage={docsPages.v1.concurrency}
            docLabel="Learn about concurrency"
          />
        </div>
      ) : (
        <>
          <TotalsStrip
            strategies={all}
            totals={totals.data}
            totalsLoading={totals.isLoading}
            totalsError={totals.isError}
            loading={isLoading}
            now={now}
            onOpenKey={openKey}
          />

          <StrategiesPanel
            strategies={pageRows}
            loading={isLoading}
            selectedRef={selectedRef}
            onSelect={(s) => selectStrategy(s)}
            page={page}
            numPages={numPages}
            total={all.length}
            onPageChange={(p) => updateView({ page: p + 1 })}
            isRefetching={isRefetching}
            onRefetch={refresh}
            now={now}
          />
        </>
      )}
    </div>
  );
}
