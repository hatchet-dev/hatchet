import type { Notification, NotificationColor } from './types';
import useControlPlane from '@/hooks/use-control-plane';
import { queries } from '@/lib/api';
import type { UserIncident } from '@/lib/api/generated/control-plane/data-contracts';
import { useQuery } from '@tanstack/react-query';
import { useMemo } from 'react';

const ONE_MINUTE_MS = 60_000;

const statusToColor: Record<UserIncident['status'], NotificationColor> = {
  downtime: 'red',
  degraded: 'yellow',
  maintenance: 'blue',
};

const statusToShortTitle: Record<UserIncident['status'], string> = {
  downtime: 'Outage',
  degraded: 'Degraded service',
  maintenance: 'Maintenance',
};

export const useIncidentNotifications = () => {
  const { isControlPlaneEnabled } = useControlPlane();

  const incidentsQuery = useQuery({
    ...queries.controlPlane.incidents(),
    refetchInterval: ONE_MINUTE_MS,
    enabled: isControlPlaneEnabled,
  });

  const notifications = useMemo(
    () =>
      (incidentsQuery.data?.rows ?? []).map((incident): Notification => ({
        color: statusToColor[incident.status],
        shortTitle: statusToShortTitle[incident.status],
        title: incident.title,
        message: incident.message,
        timestamp: incident.updatedAt,
        dismissKey: `incident:${incident.id}:${incident.latestUpdateId}`,
        onClick: () =>
          window.open(incident.statusPageUrl, '_blank', 'noopener'),
      })),
    [incidentsQuery.data],
  );

  return {
    notifications,
    isLoading: incidentsQuery.isLoading,
  };
};
