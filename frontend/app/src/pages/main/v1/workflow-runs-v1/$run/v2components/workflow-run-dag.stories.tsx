import type { DagTaskSpec } from './workflow-run-dag.fixtures';
import {
  fanOutFanIn,
  linearChain,
  PENDING,
  withProgress,
} from './workflow-run-dag.fixtures';
import {
  branching18,
  denseJoins26,
  skipBranches13,
  deepSkipChain35,
  longSpanJoins91,
  manyRootsJoin21,
  partlyDisconnected37,
  wideBand22,
} from './workflow-run-dag.production-shapes';
import { dagStory } from './workflow-run-dag.story-harness';
import { V1TaskStatus } from '@/lib/api';
import type { Meta, StoryObj } from '@storybook/react-vite';

const { COMPLETED, RUNNING, QUEUED, FAILED, CANCELLED } = V1TaskStatus;

const meta = {
  title: 'Pages/Runs/WorkflowRunDag',
  parameters: { layout: 'padded' },
} satisfies Meta;

export default meta;

export const SingleTask = dagStory(
  () => [{ name: 'simple', durationMs: 840 }],
  'One task, no edges. The graph has nothing to lay out.',
);

export const LinearChain = dagStory(
  () => [
    { name: 'fetch-user', durationMs: 120 },
    { name: 'enrich-profile', parents: ['fetch-user'], durationMs: 2300 },
    {
      name: 'send-welcome-email',
      parents: ['enrich-profile'],
      status: RUNNING,
    },
  ],
  'Three steps in sequence; the last one is running, so its edge is animated.',
);

export const Diamond = dagStory(
  () => [
    { name: 'start', durationMs: 300 },
    { name: 'resize-thumbnail', parents: ['start'], durationMs: 1800 },
    { name: 'extract-exif', parents: ['start'], durationMs: 400 },
    {
      name: 'store-asset',
      parents: ['resize-thumbnail', 'extract-exif'],
      durationMs: 650,
    },
  ],
  'A fan-out of two and a join.',
);

export const EveryNodeState = dagStory(
  () => [
    { name: 'root', durationMs: 500 },
    { name: 'completed', parents: ['root'], durationMs: 61_000 },
    { name: 'running', parents: ['root'], status: RUNNING },
    { name: 'queued', parents: ['root'], status: QUEUED },
    { name: 'failed', parents: ['root'], status: FAILED, durationMs: 4000 },
    { name: 'cancelled', parents: ['root'], status: CANCELLED },
    { name: 'skipped', parents: ['root'], skipped: true },
    { name: 'pending-no-run-yet', parents: ['running'], status: PENDING },
  ],
  'Every state a node can show side by side: the five task statuses, a skipped task, and a step with no task run yet.',
);

export const LongTaskNames = dagStory(
  () => [
    { name: 'ingest' },
    {
      name: 'normalize-customer-billing-addresses-for-tax-jurisdiction-lookup',
      parents: ['ingest'],
    },
    {
      name: 'compute_quarterly_revenue_recognition_schedule_v2_backfill',
      parents: ['ingest'],
      status: RUNNING,
    },
    {
      name: 'publish',
      parents: [
        'normalize-customer-billing-addresses-for-tax-jurisdiction-lookup',
        'compute_quarterly_revenue_recognition_schedule_v2_backfill',
      ],
      status: PENDING,
    },
  ],
  'Names longer than the node truncate at 160px; the full name is only in the tooltip.',
);

export const DisconnectedTasks = dagStory(
  () =>
    Array.from({ length: 12 }, (_, i) => ({
      name: `independent-task-${i}`,
      status: i % 4 === 0 ? RUNNING : COMPLETED,
    })),
  'A workflow of 12 tasks with no dependencies: dagre stacks them in one column.',
);

export const ChildSpawning = dagStory(
  () => [
    { name: 'load-batch', durationMs: 900 },
    {
      name: 'fanout-children',
      parents: ['load-batch'],
      status: RUNNING,
      spawnedChildren: 250,
    },
    {
      name: 'bulk-fanout-10k',
      parents: ['load-batch'],
      durationMs: 184_000,
      spawnedChildren: 10_000,
    },
    {
      name: 'collect-child-results',
      parents: ['fanout-children', 'bulk-fanout-10k'],
      status: PENDING,
    },
  ],
  'Two tasks spawn child runs (250 and 10,000). The node receives `childWorkflowsCount` but does not render it, so spawning is invisible in the graph.',
);

export const SpawnsOtherDags = dagStory(
  () => [
    { name: 'plan-tenant-migration', durationMs: 2100 },
    {
      name: 'run-dag:schema-migration',
      parents: ['plan-tenant-migration'],
      durationMs: 45_000,
      spawnedChildren: 1,
    },
    {
      name: 'run-dag:backfill-per-shard',
      parents: ['run-dag:schema-migration'],
      status: RUNNING,
      spawnedChildren: 64,
    },
    {
      name: 'run-dag:verify-checksums',
      parents: ['run-dag:schema-migration'],
      status: FAILED,
      durationMs: 12_000,
      spawnedChildren: 1,
    },
    {
      name: 'cutover',
      parents: ['run-dag:backfill-per-shard', 'run-dag:verify-checksums'],
      status: PENDING,
    },
  ],
  'An orchestrator DAG whose tasks each trigger another DAG workflow. Nested DAGs are not drawn; each looks like a plain task.',
);

export const WaitForEvent = dagStory(
  () => [
    { name: 'order-placed', durationMs: 200 },
    { name: 'charge-card', parents: ['order-placed'], durationMs: 1400 },
    {
      name: 'wait-for:shipment.dispatched',
      parents: ['charge-card'],
      status: QUEUED,
    },
    {
      name: 'wait-for:sleep-72h-or-refund.requested',
      parents: ['charge-card'],
      status: QUEUED,
    },
    {
      name: 'notify-customer',
      parents: ['wait-for:shipment.dispatched'],
      status: PENDING,
    },
    {
      name: 'close-order',
      parents: ['notify-customer', 'wait-for:sleep-72h-or-refund.requested'],
      status: PENDING,
    },
  ],
  'Tasks gated by `wait_for` user-event and sleep conditions. A waiting task looks the same as any queued task; the condition is not shown.',
);

export const ConditionalBranches = dagStory(
  () => [
    { name: 'start', durationMs: 300 },
    { name: 'wait_for_sleep', parents: ['start'], durationMs: 10_000 },
    {
      name: 'skip_with_multiple_parents',
      parents: ['start', 'wait_for_sleep'],
      skipped: true,
    },
    { name: 'skip_on_event', parents: ['start'], skipped: true },
    { name: 'left_branch', parents: ['wait_for_sleep'], skipped: true },
    { name: 'right_branch', parents: ['wait_for_sleep'], durationMs: 800 },
    { name: 'wait_for_event', parents: ['start'], durationMs: 60_000 },
    { name: 'wait_for_or_groups', parents: ['start'], durationMs: 30_000 },
    {
      name: 'sum',
      parents: [
        'start',
        'wait_for_sleep',
        'wait_for_event',
        'skip_on_event',
        'left_branch',
        'right_branch',
      ],
      status: RUNNING,
    },
  ],
  'The shape of the SDK `conditions` example: `skip_if` branches (one side skipped), `wait_for` sleep/event/or-groups, and a sum over all of them. Edges carry no condition.',
);

export const FailurePropagation = dagStory(
  () => [
    { name: 'extract', durationMs: 4000 },
    {
      name: 'transform',
      parents: ['extract'],
      status: FAILED,
      durationMs: 900,
    },
    { name: 'validate', parents: ['transform'], status: CANCELLED },
    { name: 'load', parents: ['validate'], status: CANCELLED },
    { name: 'audit-log', parents: ['extract'], durationMs: 300 },
    { name: 'notify', parents: ['load', 'audit-log'], status: PENDING },
  ],
  'One failed task with its downstream tasks cancelled, next to a sibling branch that finished.',
);

export const EtlPipeline = dagStory(() => {
  const sources = ['postgres', 'stripe', 'hubspot', 's3-logs', 'salesforce'];
  return [
    { name: 'schedule-window', durationMs: 150 },
    ...sources.map((s) => ({
      name: `extract-${s}`,
      parents: ['schedule-window'],
      durationMs: 20_000,
    })),
    ...sources.map((s) => ({
      name: `clean-${s}`,
      parents: [`extract-${s}`],
      durationMs: 8000,
      status: s === 'salesforce' ? RUNNING : COMPLETED,
    })),
    {
      name: 'join-entities',
      parents: sources.map((s) => `clean-${s}`),
      status: PENDING,
    },
    ...['metrics', 'cohorts', 'funnels'].map((m) => ({
      name: `build-${m}`,
      parents: ['join-entities'],
      status: PENDING,
    })),
    {
      name: 'publish-warehouse',
      parents: ['build-metrics', 'build-cohorts', 'build-funnels'],
      status: PENDING,
    },
    {
      name: 'refresh-dashboards',
      parents: ['build-metrics', 'build-funnels'],
      status: PENDING,
    },
    {
      name: 'notify-slack',
      parents: ['publish-warehouse', 'refresh-dashboards'],
      status: PENDING,
    },
  ] satisfies DagTaskSpec[];
}, 'A 20-task ETL run: five sources extracted and cleaned in parallel, joined, three models built and published.');

export const MlTrainingPipeline = dagStory(() => {
  const folds = Array.from({ length: 8 }, (_, i) => i);
  return [
    { name: 'fetch-dataset', durationMs: 95_000 },
    { name: 'split-k-folds', parents: ['fetch-dataset'], durationMs: 4000 },
    ...folds.map((f) => ({
      name: `train-fold-${f}`,
      parents: ['split-k-folds'],
      durationMs: 1_800_000 + f * 60_000,
      status: f === 5 ? FAILED : COMPLETED,
    })),
    ...folds.map((f) => ({
      name: `evaluate-fold-${f}`,
      parents: [`train-fold-${f}`],
      status: f === 5 ? CANCELLED : COMPLETED,
      durationMs: 40_000,
    })),
    {
      name: 'select-best-model',
      parents: folds.map((f) => `evaluate-fold-${f}`),
      durationMs: 1000,
    },
    {
      name: 'export-onnx',
      parents: ['select-best-model'],
      durationMs: 30_000,
    },
    {
      name: 'export-torchscript',
      parents: ['select-best-model'],
      durationMs: 25_000,
    },
    {
      name: 'deploy-canary',
      parents: ['export-onnx', 'export-torchscript'],
      durationMs: 120_000,
    },
    {
      name: 'wait-for:canary.approved',
      parents: ['deploy-canary'],
      status: QUEUED,
    },
    {
      name: 'promote-to-prod',
      parents: ['wait-for:canary.approved'],
      status: PENDING,
    },
    {
      name: 'rollback-canary',
      parents: ['wait-for:canary.approved'],
      status: PENDING,
    },
  ] satisfies DagTaskSpec[];
}, 'Eight-fold training with one failed fold, model export, and a canary deploy waiting on an approval event.');

export const ProductionBranching18 = dagStory(
  () => withProgress(branching18, { frontierDepth: 5 }),
  'The structure of a production DAG with task names replaced: 18 tasks, 23 edges, 8 ranks deep, a root with no dependants, a 6-way fan-out and joins of up to 3 parents.',
);

export const ProductionSingleTaskSpawner = dagStory(
  () => [
    { name: 'scheduled-dispatch', status: RUNNING, spawnedChildren: 25_000 },
  ],
  'A production pattern: a single-task workflow that spawns tens of thousands of standalone child tasks. The DAG view shows one node and no sign of the children.',
);

export const ProductionDenseJoins26 = dagStory(
  () => withProgress(denseJoins26, { frontierDepth: 4 }),
  'The structure of a production DAG with task names replaced: 26 tasks, 42 edges, joins of up to 10 parents and edges that skip up to 6 ranks.',
);

export const ProductionSkipBranches13 = dagStory(
  () => withProgress(skipBranches13),
  'The structure of a production DAG with task names replaced: 13 tasks carrying 11 `skip_if` conditions on their parents. Which tasks are skipped is illustrative.',
);

export const ProductionManyRootsJoin21 = dagStory(
  () => withProgress(manyRootsJoin21, { frontierDepth: 1 }),
  'The structure of a production DAG with task names replaced: 18 independent tasks that all feed one 19-parent join, so most edges skip a rank.',
);

export const ProductionWideBand22 = dagStory(
  () => withProgress(wideBand22, { frontierDepth: 1 }),
  'The structure of a production DAG with task names replaced: 3 roots fan out to a 15-wide band, which joins back through tasks with up to 20 parents.',
);

export const ProductionDeepSkipChain35 = dagStory(
  () => withProgress(deepSkipChain35, { frontierDepth: 14 }),
  'The structure of a production DAG with task names replaced: 35 tasks over 25 ranks with 8 `skip_if` conditions. Which tasks are skipped is illustrative.',
);

export const ProductionPartlyDisconnected37 = dagStory(
  () => withProgress(partlyDisconnected37, { frontierDepth: 2 }),
  'The structure of a production DAG with task names replaced: 37 tasks with 15 roots, 8 of which have no edges at all.',
);

export const ProductionLongSpanJoins91 = dagStory(
  () => withProgress(longSpanJoins91, { frontierDepth: 10 }),
  'The structure of a production DAG with task names replaced: 91 tasks, 115 edges, 12 roots, a 33-parent join and edges that skip up to 18 ranks.',
);

export const FanOut50 = dagStory(
  () =>
    withProgress(fanOutFanIn(50), {
      frontierDepth: 1,
      failureRate: 0.05,
    }),
  'One task fans out to 50 shards that join back into one. The column is far taller than the 300px viewport.',
);

export const LongChain50 = dagStory(
  () => withProgress(linearChain(50), { frontierDepth: 31 }),
  '50 sequential steps, 31 done and one running. The graph is wide and short; fitView stops zooming out at React Flow’s default minZoom of 0.5, so most of it is off-screen.',
);

const replaceWorker = (value: unknown) =>
  Object.defineProperty(globalThis, 'Worker', {
    value,
    configurable: true,
    writable: true,
  });

class UnloadableWorker extends EventTarget {
  constructor() {
    super();
    setTimeout(() => this.dispatchEvent(new Event('error')));
  }
  postMessage() {}
  terminate() {}
}

export const WorkerUnavailable: StoryObj = {
  ...dagStory(
    () => withProgress(fanOutFanIn(200), { frontierDepth: 1 }),
    'Large enough to use the worker, whose script fails to load: layout falls back to the main thread.',
  ),
  tags: ['test-only'],
  beforeEach: () => {
    const { Worker } = globalThis;
    replaceWorker(UnloadableWorker);
    return () => {
      replaceWorker(Worker);
    };
  },
};
