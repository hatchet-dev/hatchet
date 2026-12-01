import { ErrorPageLayout } from './layout';
import { Badge } from '@/components/v1/ui/badge';
import { Button } from '@/components/v1/ui/button';
import { appRoutes } from '@/router';
import { useLocation, useNavigate } from '@tanstack/react-router';
import type { NavigateOptions } from '@tanstack/react-router';
import type { LucideIcon } from 'lucide-react';
import { FileQuestion, Home, Undo2 } from 'lucide-react';
import type { ReactNode } from 'react';
import { useState } from 'react';

export function ResourceNotFound({
  resource,
  description,
  primaryAction,
}: {
  resource: string;
  description?: ReactNode;
  primaryAction?: {
    label: string;
    navigate?: NavigateOptions;
    icon?: LucideIcon;
    actionOverride?: () => void;
  };
}) {
  const navigate = useNavigate();
  const location = useLocation();
  const Icon = primaryAction?.icon ?? Home;
  const [spinning, setSpinning] = useState(false);

  const handleButtonClick = () => {
    if (!primaryAction) {
      navigate({
        to: appRoutes.authenticatedRoute.to,
        replace: true,
      });
      return;
    }

    const override = primaryAction.actionOverride;
    if (override) {
      setSpinning(true);
      override();
      return;
    }

    if (primaryAction.navigate) {
      navigate({
        ...primaryAction.navigate,
        replace: primaryAction.navigate.replace ?? true,
      });

      return;
    }

    navigate({
      to: appRoutes.authenticatedRoute.to,
      replace: true,
    });
    return;
  };

  return (
    <ErrorPageLayout
      icon={<FileQuestion className="size-4" />}
      title={`${resource} not found`}
      description={
        description ??
        `The ${resource.toLowerCase()} you're looking for doesn't exist.`
      }
      actions={
        <>
          <Button
            size="sm"
            leftIcon={
              <Icon
                className="h-4 w-4"
                style={
                  spinning ? { animation: 'spin 0.5s linear 1' } : undefined
                }
                onAnimationEnd={() => setSpinning(false)}
              />
            }
            onClick={handleButtonClick}
          >
            {primaryAction?.label ?? 'Dashboard'}
          </Button>
          <Button
            size="sm"
            leftIcon={<Undo2 className="h-4 w-4" />}
            onClick={() => window.history.back()}
            variant="outline"
          >
            Go back
          </Button>
        </>
      }
    >
      <div className="flex">
        <Badge variant="secondary" className="font-mono">
          404
        </Badge>
      </div>
      <div className="w-full rounded-md border bg-muted/20 p-3 text-left font-mono text-xs text-muted-foreground">
        <div className="mb-1 text-[10px] uppercase tracking-wide text-muted-foreground/70">
          Requested path
        </div>
        <div className="break-all text-foreground/90">{location.pathname}</div>
      </div>
    </ErrorPageLayout>
  );
}
