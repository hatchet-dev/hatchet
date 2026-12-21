import type { DagFixture, DagTaskSpec } from './workflow-run-dag.fixtures';
import { buildDag } from './workflow-run-dag.fixtures';
import { WorkflowRunDag } from './workflow-run-visualizer-v2';
import { isKeyOf } from '@/lib/utils';
import type { StoryObj } from '@storybook/react-vite';
import type { ProfilerOnRenderCallback, RefObject } from 'react';
import { Profiler, useEffect, useMemo, useRef, useState } from 'react';
import { expect, fn, waitFor } from 'storybook/test';

type RenderStats = {
  timeToGraphMs: number | null;
  longestMainThreadBlockMs: number;
  commits: number;
  commitMs: number;
  domNodes: number;
  domEdges: number;
};

function createStatsStore() {
  const startedAt = performance.now();
  const stats: RenderStats = {
    timeToGraphMs: null,
    longestMainThreadBlockMs: 0,
    commits: 0,
    commitMs: 0,
    domNodes: 0,
    domEdges: 0,
  };
  return {
    startedAt,
    recordCommit: (durationMs: number) => {
      stats.commits += 1;
      stats.commitMs += durationMs;
    },
    recordLongTask: (durationMs: number) => {
      stats.longestMainThreadBlockMs = Math.max(
        stats.longestMainThreadBlockMs,
        durationMs,
      );
    },
    recordDom: (domNodes: number, domEdges: number) => {
      if (stats.timeToGraphMs === null && domNodes > 0) {
        stats.timeToGraphMs = performance.now() - startedAt;
      }
      stats.domNodes = domNodes;
      stats.domEdges = domEdges;
    },
    snapshot: (): RenderStats => ({ ...stats }),
  };
}

type StatsStore = ReturnType<typeof createStatsStore>;

const onSelectTaskRun = fn().mockName('setSelectedTaskRunId');

function ProfiledDag({
  fixture,
  stats,
}: {
  fixture: DagFixture;
  stats: StatsStore;
}) {
  const onRender: ProfilerOnRenderCallback = (_id, _phase, actualDuration) =>
    stats.recordCommit(actualDuration);

  return (
    <Profiler id="workflow-run-dag" onRender={onRender}>
      <WorkflowRunDag
        shape={fixture.shape}
        taskRuns={fixture.taskRuns}
        taskEvents={fixture.taskEvents}
        setSelectedTaskRunId={onSelectTaskRun}
      />
    </Profiler>
  );
}

function useDomCounts(
  container: RefObject<HTMLDivElement | null>,
  stats: StatsStore,
) {
  useEffect(() => {
    let frame = 0;
    const tick = () => {
      const root = container.current;
      if (root) {
        stats.recordDom(
          root.querySelectorAll('.react-flow__node').length,
          root.querySelectorAll('.react-flow__edge').length,
        );
      }
      frame = requestAnimationFrame(tick);
    };
    frame = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(frame);
  }, [container, stats]);
}

function useLongTasks(stats: StatsStore) {
  useEffect(() => {
    if (!PerformanceObserver.supportedEntryTypes.includes('longtask')) {
      return;
    }
    const observer = new PerformanceObserver((list) => {
      for (const entry of list.getEntries()) {
        if (entry.startTime + entry.duration >= stats.startedAt) {
          stats.recordLongTask(entry.duration);
        }
      }
    });
    // Buffered, because main-thread layout runs during the first render,
    // before this effect subscribes. That render's task starts before
    // `startedAt`, so tasks are kept when they end inside the window.
    observer.observe({ type: 'longtask', buffered: true });
    return () => observer.disconnect();
  }, [stats]);
}

const ms = (value: number | null) =>
  value === null ? '…' : `${value.toFixed(0)} ms`;

function StatsBar({
  fixture,
  stats,
  container,
}: {
  fixture: DagFixture;
  stats: StatsStore;
  container: RefObject<HTMLDivElement | null>;
}) {
  const [snapshot, setSnapshot] = useState(stats.snapshot);
  useDomCounts(container, stats);
  useLongTasks(stats);

  useEffect(() => {
    const id = window.setInterval(() => {
      const next = stats.snapshot();
      setSnapshot((prev) =>
        Object.keys(next).every((k) => isKeyOf(next, k) && prev[k] === next[k])
          ? prev
          : next,
      );
    }, 250);
    return () => window.clearInterval(id);
  }, [stats]);

  const edgeCount = fixture.shape.reduce(
    (sum, item) => sum + item.childrenStepIds.length,
    0,
  );

  return (
    <dl
      data-testid="dag-stats"
      className="flex flex-wrap gap-x-6 gap-y-1 font-mono text-xs text-muted-foreground"
    >
      <Stat label="nodes" value={fixture.shape.length} />
      <Stat label="edges" value={edgeCount} />
      <Stat label="task runs" value={fixture.taskRuns.length} />
      <Stat label="time to graph" value={ms(snapshot.timeToGraphMs)} />
      <Stat
        label="longest main-thread block"
        value={ms(snapshot.longestMainThreadBlockMs)}
      />
      <Stat
        label="in DOM"
        value={`${snapshot.domNodes} nodes / ${snapshot.domEdges} edges`}
      />
      <Stat
        label="React commits"
        value={`${snapshot.commits} (${snapshot.commitMs.toFixed(0)} ms)`}
      />
    </dl>
  );
}

function Stat({ label, value }: { label: string; value: string | number }) {
  return (
    <div className="flex gap-1">
      <dt>{label}:</dt>
      <dd className="text-foreground">{value}</dd>
    </div>
  );
}

function DagStory({ build }: { build: () => DagFixture }) {
  const fixture = useMemo(() => build(), [build]);
  const [stats] = useState(createStatsStore);
  const container = useRef<HTMLDivElement>(null);

  return (
    <div className="flex flex-col gap-3">
      <StatsBar fixture={fixture} stats={stats} container={container} />
      <div ref={container} className="rounded-md border">
        <ProfiledDag fixture={fixture} stats={stats} />
      </div>
    </div>
  );
}

export function dagStory(
  specs: () => DagTaskSpec[],
  description: string,
  { layoutFinishes = true }: { layoutFinishes?: boolean } = {},
): StoryObj {
  const build = () => buildDag(specs());
  return {
    render: () => <DagStory build={build} />,
    parameters: { docs: { description: { story: description } } },
    play: async ({ canvas, canvasElement }) => {
      if (!layoutFinishes) {
        await expect(
          canvas.getByRole('status', { name: 'Laying out workflow graph' }),
        ).toBeVisible();
        return;
      }
      await waitFor(
        () =>
          expect(
            canvasElement.querySelector('.react-flow__node'),
          ).not.toBeNull(),
        { timeout: 10_000 },
      );
    },
  };
}
