import { useWorkflowDetails } from '../../hooks/use-workflow-details';
import type { NodeData } from './step-run-node';
import stepRunNode from './step-run-node';
import { useDagLayout } from './use-dag-layout';
import { useTheme } from '@/components/hooks/use-theme';
import { Skeleton } from '@/components/v1/ui/skeleton';
import type {
  V1TaskEvent,
  V1TaskSummary,
  WorkflowRunShapeForWorkflowRunDetails,
} from '@/lib/api';
import { V1TaskEventType, V1TaskStatus } from '@/lib/api';
import { useMemo } from 'react';
import type { Node, Edge } from 'reactflow';
import ReactFlow, { Position, MarkerType, BezierEdge } from 'reactflow';
import 'reactflow/dist/style.css';

const connectionLineStyleDark = { stroke: '#fff' };
const connectionLineStyleLight = { stroke: '#000' };

const nodeTypes = {
  stepNode: stepRunNode,
};

const edgeTypes = {
  smoothstep: BezierEdge,
};

export const WorkflowRunDag = ({
  shape,
  taskRuns,
  taskEvents,
  setSelectedTaskRunId,
}: {
  shape: WorkflowRunShapeForWorkflowRunDetails;
  taskRuns: V1TaskSummary[];
  taskEvents: V1TaskEvent[];
  setSelectedTaskRunId: (id: string) => void;
}) => {
  const { theme } = useTheme();
  const positions = useDagLayout(shape);

  const skippedTaskIds = useMemo(() => {
    const ids = new Set<string>();
    for (const event of taskEvents) {
      if (event.eventType === V1TaskEventType.SKIPPED) {
        ids.add(event.taskId);
      }
    }
    return ids;
  }, [taskEvents]);

  const taskRunByStepId = useMemo(() => {
    const byStepId = new Map<string, V1TaskSummary>();
    for (const taskRun of taskRuns) {
      if (taskRun.stepId && !byStepId.has(taskRun.stepId)) {
        byStepId.set(taskRun.stepId, taskRun);
      }
    }
    return byStepId;
  }, [taskRuns]);

  const stepIds = useMemo(
    () => new Set(shape.map((item) => item.stepId)),
    [shape],
  );

  const stepIdsWithParent = useMemo(
    () => new Set(shape.flatMap((item) => item.childrenStepIds)),
    [shape],
  );

  const edges: Edge[] = useMemo(
    () =>
      (
        shape.flatMap((shapeItem) =>
          shapeItem.childrenStepIds.map((childId) => {
            const childTaskRun = taskRunByStepId.get(childId);

            if (!stepIds.has(childId)) {
              return null;
            }

            return {
              id: `${shapeItem.stepId}-${childId}`,
              source: shapeItem.stepId,
              target: childId,
              animated: childTaskRun?.status === V1TaskStatus.RUNNING,
              style:
                theme === 'dark'
                  ? connectionLineStyleDark
                  : connectionLineStyleLight,
              markerEnd: {
                type: MarkerType.ArrowClosed,
              },
              type: 'smoothstep',
            };
          }),
        ) || []
      ).filter(Boolean) as Edge[],
    [shape, theme, taskRunByStepId, stepIds],
  );

  const nodes: Node[] = useMemo(
    () =>
      positions
        ? shape.map((shapeItem) => {
            const hasParent = stepIdsWithParent.has(shapeItem.stepId);
            const hasChild = stepIds.has(shapeItem.stepId);

            const task = taskRunByStepId.get(shapeItem.stepId);

            const data: NodeData = {
              taskRun: task,
              graphVariant:
                hasParent && hasChild
                  ? 'default'
                  : hasChild
                    ? 'output_only'
                    : 'input_only',
              onClick: () => task && setSelectedTaskRunId(task.metadata.id),
              childWorkflowsCount: task?.numSpawnedChildren || 0,
              taskName: shapeItem.taskName,
              isSkipped: task ? skippedTaskIds.has(task.metadata.id) : false,
            };

            return {
              id: shapeItem.stepId,
              type: 'stepNode',
              position: positions.get(shapeItem.stepId) ?? { x: 0, y: 0 },
              targetPosition: Position.Left,
              sourcePosition: Position.Right,
              data,
              selectable: true,
            };
          })
        : [],
    [
      positions,
      shape,
      stepIds,
      stepIdsWithParent,
      taskRunByStepId,
      setSelectedTaskRunId,
      skippedTaskIds,
    ],
  );

  if (!positions) {
    return (
      <Skeleton
        role="status"
        aria-label="Laying out workflow graph"
        className="h-[300px] w-full"
      />
    );
  }

  return (
    <div className="h-[300px] w-full">
      <ReactFlow
        nodes={nodes}
        edges={edges}
        nodeTypes={nodeTypes}
        edgeTypes={edgeTypes}
        fitView
        onlyRenderVisibleElements
        proOptions={{
          hideAttribution: true,
        }}
        onNodeClick={(_, node) => {
          const task = taskRuns.find((t) => t.stepId === node.id);

          if (task) {
            setSelectedTaskRunId(task.metadata.id);
          }
        }}
        maxZoom={1}
        connectionLineStyle={
          theme === 'dark' ? connectionLineStyleDark : connectionLineStyleLight
        }
        snapToGrid={true}
      />
    </div>
  );
};

const WorkflowRunVisualizer = ({
  setSelectedTaskRunId,
}: {
  setSelectedTaskRunId: (id: string) => void;
}) => {
  const { shape, taskRuns, taskEvents, isLoading, isError } =
    useWorkflowDetails();

  if (isLoading || isError) {
    return null;
  }

  return (
    <WorkflowRunDag
      shape={shape}
      taskRuns={taskRuns}
      taskEvents={taskEvents}
      setSelectedTaskRunId={setSelectedTaskRunId}
    />
  );
};

export default WorkflowRunVisualizer;
