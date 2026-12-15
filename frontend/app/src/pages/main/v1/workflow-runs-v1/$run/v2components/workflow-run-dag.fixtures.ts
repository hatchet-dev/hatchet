import type {
  V1TaskEvent,
  V1TaskSummary,
  WorkflowRunShapeForWorkflowRunDetails,
} from '@/lib/api';
import { V1TaskEventType, V1TaskStatus, V1WorkflowType } from '@/lib/api';

// A task with no run yet: the engine creates downstream tasks only once their
// parents finish, so the shape lists steps that have no task summary.
export const PENDING = 'PENDING' as const;

export type DagTaskSpec = {
  name: string;
  parents?: string[];
  status?: V1TaskStatus | typeof PENDING;
  durationMs?: number;
  skipped?: boolean;
  spawnedChildren?: number;
};

export type DagFixture = {
  shape: WorkflowRunShapeForWorkflowRunDetails;
  taskRuns: V1TaskSummary[];
  taskEvents: V1TaskEvent[];
};

const TENANT_ID = '00000000-0000-4000-8000-000000000001';
const WORKFLOW_ID = '00000000-0000-4000-8000-000000000002';
const WORKFLOW_RUN_ID = '00000000-0000-4000-8000-000000000003';
const RUN_START = Date.parse('2026-01-01T12:00:00Z');

const uuid = (kind: number, n: number) =>
  `00000000-0000-4${kind.toString(16).padStart(3, '0')}-8000-${n
    .toString(16)
    .padStart(12, '0')}`;

export function buildDag(specs: DagTaskSpec[]): DagFixture {
  const index = new Map<string, number>();
  specs.forEach((spec, i) => {
    if (index.has(spec.name)) {
      throw new Error(`duplicate task name in DAG fixture: ${spec.name}`);
    }
    for (const parent of spec.parents ?? []) {
      if (!index.has(parent)) {
        throw new Error(
          `DAG fixture task ${spec.name} lists ${parent} as a parent before defining it`,
        );
      }
    }
    index.set(spec.name, i);
  });

  const children = new Map(specs.map((spec) => [spec.name, [] as string[]]));
  const finishedAt = new Map<string, number>();
  const shape: WorkflowRunShapeForWorkflowRunDetails = [];
  const taskRuns: V1TaskSummary[] = [];
  const taskEvents: V1TaskEvent[] = [];

  specs.forEach((spec, i) => {
    const stepId = uuid(1, i);
    for (const parent of spec.parents ?? []) {
      children.get(parent)?.push(stepId);
    }

    const status = spec.status ?? V1TaskStatus.COMPLETED;
    const startedAt = Math.max(
      RUN_START,
      ...(spec.parents ?? []).map((p) => finishedAt.get(p) ?? 0),
    );
    const endedAt = startedAt + (spec.durationMs ?? 1200);
    finishedAt.set(spec.name, endedAt);

    shape.push({
      stepId,
      taskExternalId: uuid(2, i),
      taskName: spec.name,
      childrenStepIds: children.get(spec.name) ?? [],
    });

    if (status === PENDING) {
      return;
    }

    const taskId = uuid(3, i);
    const isTerminal =
      status !== V1TaskStatus.QUEUED && status !== V1TaskStatus.RUNNING;

    taskRuns.push({
      metadata: {
        id: taskId,
        createdAt: new Date(startedAt).toISOString(),
        updatedAt: new Date(endedAt).toISOString(),
      },
      taskExternalId: taskId,
      taskId: i + 1,
      taskInsertedAt: new Date(startedAt).toISOString(),
      displayName: spec.name,
      stepId,
      status,
      createdAt: new Date(startedAt).toISOString(),
      startedAt:
        status === V1TaskStatus.QUEUED || spec.skipped
          ? undefined
          : new Date(startedAt).toISOString(),
      finishedAt:
        isTerminal && !spec.skipped
          ? new Date(endedAt).toISOString()
          : undefined,
      numSpawnedChildren: spec.spawnedChildren ?? 0,
      input: {},
      output: {},
      tenantId: TENANT_ID,
      type: V1WorkflowType.DAG,
      workflowId: WORKFLOW_ID,
      workflowRunExternalId: WORKFLOW_RUN_ID,
    });

    if (spec.skipped) {
      taskEvents.push({
        id: i + 1,
        taskId,
        timestamp: new Date(startedAt).toISOString(),
        eventType: V1TaskEventType.SKIPPED,
        message: 'skip condition met',
      });
    }
  });

  return { shape, taskRuns, taskEvents };
}

export function seededRandom(seed: number) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d_2b_79_f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4_294_967_296;
  };
}

const pad = (n: number, width: number) => n.toString().padStart(width, '0');

export function withProgress(
  specs: DagTaskSpec[],
  {
    frontierDepth = Infinity,
    failureRate = 0,
    seed = 1,
  }: { frontierDepth?: number; failureRate?: number; seed?: number } = {},
): DagTaskSpec[] {
  const random = seededRandom(seed);
  const depth = new Map<string, number>();
  const failedUpstream = new Set<string>();

  return specs.map((spec) => {
    const d = Math.max(
      0,
      ...(spec.parents ?? []).map((p) => (depth.get(p) ?? 0) + 1),
    );
    depth.set(spec.name, d);
    const durationMs = 200 + Math.floor(random() * 30_000);

    if (spec.parents?.some((p) => failedUpstream.has(p))) {
      failedUpstream.add(spec.name);
      return { ...spec, status: V1TaskStatus.CANCELLED, durationMs: 0 };
    }
    if (d < frontierDepth) {
      if (d > 0 && random() < failureRate) {
        failedUpstream.add(spec.name);
        return { ...spec, status: V1TaskStatus.FAILED, durationMs };
      }
      return { ...spec, status: V1TaskStatus.COMPLETED, durationMs };
    }
    if (d === frontierDepth) {
      return { ...spec, status: V1TaskStatus.RUNNING, durationMs };
    }
    return { ...spec, status: PENDING };
  });
}

export function linearChain(length: number): DagTaskSpec[] {
  const width = String(length).length;
  return Array.from({ length }, (_, i) => ({
    name: `step-${pad(i, width)}`,
    parents: i === 0 ? [] : [`step-${pad(i - 1, width)}`],
  }));
}

export function fanOutFanIn(width: number): DagTaskSpec[] {
  const w = String(width).length;
  const shards = Array.from({ length: width }, (_, i) => `shard-${pad(i, w)}`);
  return [
    { name: 'partition-input' },
    ...shards.map((name) => ({ name, parents: ['partition-input'] })),
    { name: 'aggregate-results', parents: shards },
  ];
}

export function mapReduceTree(groups: number, perGroup: number): DagTaskSpec[] {
  const specs: DagTaskSpec[] = [{ name: 'plan' }];
  const reducers: string[] = [];
  for (let g = 0; g < groups; g++) {
    const mapper = `map-${pad(g, 2)}`;
    specs.push({ name: mapper, parents: ['plan'] });
    const workers: string[] = [];
    for (let w = 0; w < perGroup; w++) {
      const worker = `work-${pad(g, 2)}-${pad(w, 2)}`;
      specs.push({ name: worker, parents: [mapper] });
      workers.push(worker);
    }
    const reducer = `reduce-${pad(g, 2)}`;
    specs.push({ name: reducer, parents: workers });
    reducers.push(reducer);
  }
  specs.push({ name: 'final-reduce', parents: reducers });
  return specs;
}

export function denseLayered({
  layers,
  width,
  fanIn,
  lookback = 2,
  seed = 7,
}: {
  layers: number;
  width: number;
  fanIn: number;
  lookback?: number;
  seed?: number;
}): DagTaskSpec[] {
  const random = seededRandom(seed);
  const specs: DagTaskSpec[] = [];
  const ranks: string[][] = [];
  for (let l = 0; l < layers; l++) {
    const rank: string[] = [];
    for (let i = 0; i < width; i++) {
      const name = `L${pad(l, 2)}-n${pad(i, 3)}`;
      const pool = ranks.slice(Math.max(0, l - lookback)).flat();
      const parents = new Set<string>();
      while (pool.length > 0 && parents.size < Math.min(fanIn, pool.length)) {
        parents.add(pool[Math.floor(random() * pool.length)]);
      }
      specs.push({ name, parents: [...parents] });
      rank.push(name);
    }
    ranks.push(rank);
  }
  return specs;
}

export function conditionalStages(
  stages: number,
  { completedStages = stages, seed = 3 } = {},
): DagTaskSpec[] {
  const random = seededRandom(seed);
  const specs: DagTaskSpec[] = [{ name: 'intake' }];
  let previous = 'intake';
  for (let s = 0; s < stages; s++) {
    const p = `s${pad(s, 2)}`;
    const done = s < completedStages;
    const current = s === completedStages;
    const takeApprove = random() > 0.3;
    const gateStatus = done
      ? V1TaskStatus.COMPLETED
      : current
        ? V1TaskStatus.QUEUED
        : PENDING;

    specs.push(
      { name: `${p}-check-policy`, parents: [previous], status: gateStatus },
      {
        name: `${p}-await-review-event`,
        parents: [`${p}-check-policy`],
        status: gateStatus,
        durationMs: 3_600_000 * (1 + Math.floor(random() * 30)),
      },
      {
        name: `${p}-sleep-cooldown`,
        parents: [`${p}-check-policy`],
        status: gateStatus,
        durationMs: 900_000,
      },
      {
        name: `${p}-on-approved`,
        parents: [`${p}-await-review-event`],
        status: done ? V1TaskStatus.COMPLETED : PENDING,
        skipped: done && !takeApprove,
      },
      {
        name: `${p}-on-rejected`,
        parents: [`${p}-await-review-event`],
        status: done ? V1TaskStatus.COMPLETED : PENDING,
        skipped: done && takeApprove,
      },
      {
        name: `${p}-merge`,
        parents: [
          `${p}-on-approved`,
          `${p}-on-rejected`,
          `${p}-sleep-cooldown`,
        ],
        status: done ? V1TaskStatus.COMPLETED : PENDING,
      },
    );
    previous = `${p}-merge`;
  }
  specs.push({
    name: 'finalize',
    parents: [previous],
    status: completedStages >= stages ? V1TaskStatus.COMPLETED : PENDING,
  });
  return specs;
}
