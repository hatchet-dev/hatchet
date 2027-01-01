import { useBillingUsageNotifications } from './billing-usage';
import {
  isLimitNotificationDismissed,
  useDismissedLimitNotifications,
} from './dismissed';
import { useIncidentNotifications } from './incidents';
import { useInviteNotifications } from './invites';
import { useOnboardingNotifications } from './onboarding';
import { useResourceLimitNotifications } from './resource-limits';
import type { Notification } from './types';
import { useMemo } from 'react';

export type {
  IncidentNotification,
  Notification,
  NotificationColor,
} from './types';

const sortNewestFirst = (notifications: Notification[]) =>
  [...notifications].sort((a, b) => (b.timestamp > a.timestamp ? 1 : -1));

export const useNotifications = () => {
  const resourceLimits = useResourceLimitNotifications();
  const billingUsage = useBillingUsageNotifications();
  const incidents = useIncidentNotifications();
  const invites = useInviteNotifications();
  const onboarding = useOnboardingNotifications();
  const { dismissed, dismiss } = useDismissedLimitNotifications();

  const notifications = useMemo(
    () =>
      // Onboarding is timestamped now and billing usage at the period end, so a
      // single sort by time would put them above an ongoing outage.
      [
        ...sortNewestFirst(incidents.notifications),
        ...sortNewestFirst([
          ...resourceLimits.notifications,
          ...billingUsage.notifications,
          ...invites.notifications,
          ...onboarding.notifications,
        ]),
      ].filter((n) => !isLimitNotificationDismissed(dismissed, n.dismissKey)),
    [
      incidents.notifications,
      resourceLimits.notifications,
      billingUsage.notifications,
      invites.notifications,
      onboarding.notifications,
      dismissed,
    ],
  );

  return {
    notifications,
    dismiss,
    isLoading:
      incidents.isLoading ||
      resourceLimits.isLoading ||
      billingUsage.isLoading ||
      invites.isLoading ||
      onboarding.isLoading,
  };
};
