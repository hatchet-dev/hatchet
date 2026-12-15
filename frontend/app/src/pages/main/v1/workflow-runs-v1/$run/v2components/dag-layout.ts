import type { WorkflowRunShapeForWorkflowRunDetails } from '@/lib/api';
import dagre from 'dagre';

const DAG_NODE_WIDTH = 230;
const DAG_NODE_HEIGHT = 70;

export type DagLayoutGraph = {
  nodeIds: string[];
  edges: [source: string, target: string][];
};

export type DagPositions = Map<string, { x: number; y: number }>;

export function toLayoutGraph(
  shape: WorkflowRunShapeForWorkflowRunDetails,
): DagLayoutGraph {
  const nodeIds = shape.map((item) => item.stepId);
  const known = new Set(nodeIds);
  const edges: [string, string][] = [];
  for (const item of shape) {
    for (const childId of item.childrenStepIds) {
      if (known.has(childId)) {
        edges.push([item.stepId, childId]);
      }
    }
  }
  return { nodeIds, edges };
}

export function layoutDag({ nodeIds, edges }: DagLayoutGraph): DagPositions {
  const graph = new dagre.graphlib.Graph();
  graph.setDefaultEdgeLabel(() => ({}));
  graph.setGraph({ rankdir: 'LR' });

  for (const id of nodeIds) {
    graph.setNode(id, { width: DAG_NODE_WIDTH, height: DAG_NODE_HEIGHT });
  }
  for (const [source, target] of edges) {
    graph.setEdge(source, target);
  }

  dagre.layout(graph);

  const positions: DagPositions = new Map();
  for (const id of nodeIds) {
    const { x, y } = graph.node(id);
    positions.set(id, {
      x: x - DAG_NODE_WIDTH / 2,
      y: y - DAG_NODE_HEIGHT / 2,
    });
  }
  return positions;
}
