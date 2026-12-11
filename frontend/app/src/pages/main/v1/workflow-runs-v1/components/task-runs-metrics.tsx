import { useRunsContext } from '../hooks/runs-provider';
import { Button } from '@/components/v1/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/v1/ui/dropdown-menu';
import { ChartColumn, EllipsisVertical } from 'lucide-react';

export const RunsMoreMenu = () => {
  const {
    actions: { setShowQueueMetrics },
  } = useRunsContext();

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="sm"
          className="px-2 data-[state=open]:bg-muted"
          aria-label="More options"
        >
          <EllipsisVertical className="size-4" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem onClick={() => setShowQueueMetrics(true)}>
          <ChartColumn className="mr-2 size-4" />
          Queue metrics
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
