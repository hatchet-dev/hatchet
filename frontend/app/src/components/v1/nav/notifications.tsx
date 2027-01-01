import { Button } from '@/components/v1/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/v1/ui/dropdown-menu';
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from '@/components/v1/ui/tooltip';
import type {
  IncidentNotification,
  Notification,
  NotificationColor,
} from '@/hooks/notifications';
import { useNotifications } from '@/hooks/notifications';
import { useCurrentUser } from '@/hooks/use-current-user';
import { cn } from '@/lib/utils';
import { useNavigate } from '@tanstack/react-router';
import { X } from 'lucide-react';
import { useState } from 'react';
import { RiNotification3Line } from 'react-icons/ri';

const colorToTailwind: Record<NotificationColor, string> = {
  blue: 'bg-blue-500',
  green: 'bg-green-500',
  yellow: 'bg-yellow-500',
  red: 'bg-red-500',
};

const colorPriority: Record<NotificationColor, number> = {
  blue: 0,
  green: 1,
  yellow: 2,
  red: 3,
};

const getMostSevereColor = (notifications: Notification[]): NotificationColor =>
  notifications.reduce<NotificationColor>(
    (worst, n) =>
      colorPriority[n.color] > colorPriority[worst] ? n.color : worst,
    'green',
  );

export function Notifications() {
  const { notifications, dismiss } = useNotifications();
  const { currentUser } = useCurrentUser();
  const navigate = useNavigate();

  return (
    <NotificationsMenu
      notifications={notifications}
      userEmail={currentUser?.email}
      onDismiss={dismiss}
      onNavigate={(url) => navigate({ to: url })}
    />
  );
}

export function NotificationsMenu({
  notifications,
  userEmail,
  onDismiss,
  onNavigate,
}: {
  notifications: Notification[];
  userEmail?: string;
  onDismiss: (dismissKey: string) => void;
  onNavigate: (url: string) => void;
}) {
  const [openIncident, setOpenIncident] = useState<IncidentNotification | null>(
    null,
  );
  const count = notifications.length;
  const mostSevere = count > 0 ? getMostSevereColor(notifications) : null;
  const notificationLabel = `${count} notification${count !== 1 ? 's' : ''}`;
  const ariaLabel = userEmail
    ? `${notificationLabel} for ${userEmail}`
    : notificationLabel;
  const displayTitle =
    count > 0 ? notifications[0].shortTitle : 'Notifications';
  const hasNotifications = count > 0;

  if (!hasNotifications && !openIncident) {
    return null;
  }

  const openNotification = (notification: Notification) => {
    if (notification.statusPageUrl !== undefined) {
      setOpenIncident(notification);
    } else if (notification.onClick) {
      notification.onClick();
    } else {
      onNavigate(notification.url);
    }
  };

  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            variant="icon"
            title={ariaLabel}
            aria-label={ariaLabel}
            data-testid="notifications-button"
            className="relative gap-1.5 rounded-md border border-border px-2.5"
            size="sm"
          >
            <RiNotification3Line className="size-4" />
            <span className="text-xs font-medium leading-none">
              {displayTitle}
            </span>
            {count > 1 && (
              <span className="text-xs font-medium leading-none text-muted-foreground">
                {count}
              </span>
            )}
            {mostSevere && (
              <span
                className={cn(
                  'absolute -top-0.5 -right-0.5 size-2.5 rounded-full border-2 border-background',
                  colorToTailwind[mostSevere],
                )}
              />
            )}
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent className="w-80" align="end">
          {notifications.map((notification, i) => (
            <DropdownMenuItem
              key={`${notification.title}-${notification.timestamp}`}
              variant="interactive"
              className="flex cursor-pointer items-start gap-2 px-3 py-2"
              onClick={() => openNotification(notification)}
            >
              <span
                className={cn(
                  'mt-1.5 size-2 shrink-0 rounded-full',
                  colorToTailwind[notification.color],
                )}
              />
              <div className="min-w-0 flex-1" title={notification.message}>
                <p className="truncate text-sm font-medium">
                  {notification.title}
                </p>
                <p className="truncate text-xs text-muted-foreground">
                  {notification.message}
                </p>
              </div>
              {notification.dismissKey ? (
                <TooltipProvider>
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <button
                        type="button"
                        aria-label={`Dismiss ${notification.title}`}
                        className="mt-0.5 shrink-0 rounded-sm p-0.5 text-muted-foreground hover:text-foreground"
                        // Radix clicks the whole menu item on pointer up when it
                        // didn't see the pointer go down on it.
                        onPointerUp={(event) => event.stopPropagation()}
                        onClick={(event) => {
                          event.preventDefault();
                          event.stopPropagation();
                          if (notification.dismissKey) {
                            onDismiss(notification.dismissKey);
                          }
                        }}
                      >
                        <X className="size-3.5" />
                      </button>
                    </TooltipTrigger>
                    <TooltipContent>Dismiss</TooltipContent>
                  </Tooltip>
                </TooltipProvider>
              ) : null}
            </DropdownMenuItem>
          ))}
        </DropdownMenuContent>
      </DropdownMenu>
      <Dialog
        open={openIncident !== null}
        onOpenChange={(open) => !open && setOpenIncident(null)}
      >
        {openIncident && (
          <DialogContent className="max-h-[90vh] grid-rows-[minmax(0,1fr)_auto]">
            <DialogHeader>
              <DialogTitle className="leading-snug">
                {openIncident.title}
              </DialogTitle>
              <DialogDescription className="overflow-y-auto whitespace-pre-wrap break-words">
                {openIncident.message}
              </DialogDescription>
            </DialogHeader>
            <DialogFooter>
              <Button
                variant="ghost"
                className="sm:mr-auto"
                onClick={() => {
                  onDismiss(openIncident.dismissKey);
                  setOpenIncident(null);
                }}
              >
                Dismiss
              </Button>
              <Button variant="outline" onClick={() => setOpenIncident(null)}>
                Close
              </Button>
              <Button asChild>
                <a
                  href={openIncident.statusPageUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  View status page
                </a>
              </Button>
            </DialogFooter>
          </DialogContent>
        )}
      </Dialog>
    </>
  );
}
