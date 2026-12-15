import type { DagLayoutGraph, DagPositions } from './dag-layout';
import { layoutDag, toLayoutGraph } from './dag-layout';
import type { DagLayoutWorkerApi } from './dag-layout.worker';
import type { WorkflowRunShapeForWorkflowRunDetails } from '@/lib/api';
import { wrap } from 'comlink';
import { useEffect, useMemo, useState } from 'react';

// Starting a worker costs more than laying out a small graph, and would flash
// the skeleton on every ordinary run page.
const MAIN_THREAD_MAX_ELEMENTS = 300;

const toError = (error: unknown) =>
  error instanceof Error ? error : new Error(String(error));

// Layout reruns whenever `shape` changes identity. React Query's structural
// sharing keeps it identical across polls while the DAG is unchanged.
export function useDagLayout(
  shape: WorkflowRunShapeForWorkflowRunDetails,
): DagPositions | null {
  const graph = useMemo(() => toLayoutGraph(shape), [shape]);
  const runOnMainThread =
    graph.nodeIds.length + graph.edges.length <= MAIN_THREAD_MAX_ELEMENTS;

  const mainThreadPositions = useMemo(
    () => (runOnMainThread ? layoutDag(graph) : null),
    [runOnMainThread, graph],
  );

  const [workerResult, setWorkerResult] = useState<{
    graph: DagLayoutGraph;
    positions?: DagPositions;
    error?: Error;
  } | null>(null);

  useEffect(() => {
    if (runOnMainThread) {
      return;
    }

    const worker = new Worker(
      new URL('./dag-layout.worker.ts', import.meta.url),
      { type: 'module' },
    );
    let settled = false;
    const settle = (result: { positions?: DagPositions; error?: Error }) => {
      if (settled) {
        return;
      }
      settled = true;
      worker.terminate();
      setWorkerResult({ graph, ...result });
    };

    // Workers get a smaller stack than the main thread, and dagre recurses
    // once per rank, so a long chain can overflow only in the worker. Any
    // worker failure, including a script that never loads (which never
    // answers a Comlink call), retries the layout on the main thread.
    const fallBackToMainThread = () => {
      if (settled) {
        return;
      }
      try {
        settle({ positions: layoutDag(graph) });
      } catch (error) {
        settle({ error: toError(error) });
      }
    };
    worker.addEventListener('error', fallBackToMainThread);
    wrap<DagLayoutWorkerApi>(worker)
      .layoutDag(graph)
      .then((positions) => settle({ positions }), fallBackToMainThread);

    return () => {
      settled = true;
      worker.terminate();
    };
  }, [runOnMainThread, graph]);

  if (mainThreadPositions) {
    return mainThreadPositions;
  }
  if (workerResult?.graph !== graph) {
    return null;
  }
  if (workerResult.error) {
    throw workerResult.error;
  }
  return workerResult.positions ?? null;
}
