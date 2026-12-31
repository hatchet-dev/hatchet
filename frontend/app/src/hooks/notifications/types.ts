export type NotificationColor = 'blue' | 'green' | 'yellow' | 'red';

type NotificationBase = {
  color: NotificationColor;
  shortTitle: string;
  title: string;
  message: string;
  timestamp: string;
  dismissKey?: string;
};

export type IncidentNotification = NotificationBase & {
  statusPageUrl: string;
  dismissKey: string;
  url?: never;
  onClick?: never;
};

export type Notification =
  | (NotificationBase & {
      url: string;
      onClick?: never;
      statusPageUrl?: never;
    })
  | (NotificationBase & {
      onClick: () => void;
      url?: never;
      statusPageUrl?: never;
    })
  | IncidentNotification;
