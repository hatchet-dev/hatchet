import { escapeControls } from '../../endpoints/lib/escape';
import type { LogLine } from '@/components/v1/cloud/logging/log-search/use-logs';
import { LogViewer } from '@/components/v1/cloud/logging/log-viewer';
import { V1LogLineLevel } from '@/lib/api';
import type { V1SandboxProviderEvent } from '@/lib/api/generated/data-contracts';
import { V1SandboxProviderEventKind } from '@/lib/api/generated/data-contracts';
import { useMemo } from 'react';

const LEVEL: Record<V1SandboxProviderEventKind, V1LogLineLevel> = {
  [V1SandboxProviderEventKind.HEALTHCHECK_FAILED]: V1LogLineLevel.WARN,
  [V1SandboxProviderEventKind.UNHEALTHY]: V1LogLineLevel.ERROR,
  [V1SandboxProviderEventKind.HEALTHY]: V1LogLineLevel.INFO,
  [V1SandboxProviderEventKind.SANDBOX_CREATED]: V1LogLineLevel.INFO,
  [V1SandboxProviderEventKind.SANDBOX_CREATE_FAILED]: V1LogLineLevel.ERROR,
  [V1SandboxProviderEventKind.TURN_FAILED]: V1LogLineLevel.ERROR,
  [V1SandboxProviderEventKind.SNAPSHOT_FAILED]: V1LogLineLevel.ERROR,
  [V1SandboxProviderEventKind.SANDBOX_DESTROYED]: V1LogLineLevel.INFO,
};

const LABEL: Record<V1SandboxProviderEventKind, string> = {
  [V1SandboxProviderEventKind.HEALTHCHECK_FAILED]: 'Credential check failed',
  [V1SandboxProviderEventKind.UNHEALTHY]: 'Provider unhealthy',
  [V1SandboxProviderEventKind.HEALTHY]: 'Provider healthy',
  [V1SandboxProviderEventKind.SANDBOX_CREATED]: 'Sandbox created',
  [V1SandboxProviderEventKind.SANDBOX_CREATE_FAILED]: 'Sandbox create failed',
  [V1SandboxProviderEventKind.TURN_FAILED]: 'Turn failed',
  [V1SandboxProviderEventKind.SNAPSHOT_FAILED]: 'Snapshot failed',
  [V1SandboxProviderEventKind.SANDBOX_DESTROYED]: 'Sandbox destroyed',
};

const toLogLine = (event: V1SandboxProviderEvent): LogLine => {
  const parts = [LABEL[event.kind]];

  if (event.sandboxId) {
    parts.push(event.sandboxId);
  }

  if (event.message) {
    parts.push(escapeControls(event.message));
  }

  return {
    timestamp: event.createdAt,
    level: LEVEL[event.kind],
    line: parts.join(' · '),
    metadata: event.details,
  };
};

export const EventsLog = ({
  events,
  isLoading,
}: {
  events: V1SandboxProviderEvent[];
  isLoading?: boolean;
}) => {
  const logs = useMemo(() => events.map(toLogLine), [events]);

  return (
    <div className="flex h-[480px] flex-col">
      <LogViewer
        logs={logs}
        isLoading={isLoading}
        showAttempt={false}
        emptyMessage="No events yet."
      />
    </div>
  );
};
