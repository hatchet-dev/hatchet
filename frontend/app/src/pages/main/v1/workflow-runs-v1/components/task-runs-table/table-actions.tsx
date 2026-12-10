import { TaskRunActionButton } from '../../../task-runs-v1/actions';
import { useRunsContext } from '../../hooks/runs-provider';
import { Button } from '@/components/v1/ui/button';
import { Play } from 'lucide-react';

interface TableActionsProps {
  onTriggerWorkflow: () => void;
}

export const TableActions = ({ onTriggerWorkflow }: TableActionsProps) => {
  const {
    display: { hideTriggerRunButton, hideCancelAndReplayButtons },
  } = useRunsContext();

  if (hideTriggerRunButton && hideCancelAndReplayButtons) {
    return null;
  }

  return (
    <div
      role="group"
      aria-label="Run actions"
      className="inline-flex [&>button:first-child]:rounded-l-md [&>button:last-child]:rounded-r-md [&>button:not(:first-child)]:-ml-px [&>button]:rounded-none [&>button]:shadow-none"
    >
      {!hideTriggerRunButton && (
        <Button size="sm" className="gap-2 text-sm" onClick={onTriggerWorkflow}>
          <Play className="size-4" />
          <span className="cq-xl:inline hidden">Trigger Run</span>
        </Button>
      )}
      {!hideCancelAndReplayButtons && (
        <>
          <TaskRunActionButton
            actionType="replay"
            disabled={false}
            showModal
            showLabel
            labelClassName="cq-xl:inline hidden"
          />
          <TaskRunActionButton
            actionType="cancel"
            disabled={false}
            showModal
            showLabel
            labelClassName="cq-xl:inline hidden"
          />
        </>
      )}
    </div>
  );
};
