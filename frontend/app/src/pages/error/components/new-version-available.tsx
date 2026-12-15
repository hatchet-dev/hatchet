import { ErrorPageLayout } from './layout';
import { Badge } from '@/components/v1/ui/badge';
import { Button } from '@/components/v1/ui/button';
import { appRoutes } from '@/router';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { CloudDownload, Home } from 'lucide-react';
import { useEffect } from 'react';

export function NewVersionAvailable() {
  const navigate = useNavigate();
  const location = useLocation();

  useEffect(() => {
    const queryParams = new URLSearchParams(
      location.search as Record<string, string>,
    );

    if (!queryParams.has('updated')) {
      queryParams.set('updated', 'true');
      window.location.href = `${location.pathname}?${queryParams.toString()}`;
    }
  }, [location.pathname, location.search]);

  return (
    <ErrorPageLayout
      icon={<CloudDownload className="size-4" />}
      title="Update available"
      description="A new version of the app is available."
      actions={
        <>
          <Button size="sm" onClick={() => window.location.reload()}>
            Reload
          </Button>
          <Button
            size="sm"
            leftIcon={<Home className="h-4 w-4" />}
            onClick={() => navigate({ to: appRoutes.authenticatedRoute.to })}
            variant="outline"
          >
            Dashboard
          </Button>
        </>
      }
    >
      <div className="flex">
        <Badge variant="secondary" className="font-mono">
          update
        </Badge>
      </div>

      <div className="w-full rounded-md border bg-muted/20 p-3 text-left font-mono text-xs text-muted-foreground">
        <div className="mb-1 text-[10px] uppercase tracking-wide text-muted-foreground/70">
          Path
        </div>
        <div className="break-all text-foreground/90">{location.pathname}</div>
      </div>
    </ErrorPageLayout>
  );
}
