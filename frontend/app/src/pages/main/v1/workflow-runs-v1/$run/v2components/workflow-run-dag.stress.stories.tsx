import {
  conditionalStages,
  denseLayered,
  fanOutFanIn,
  linearChain,
  mapReduceTree,
  withProgress,
} from './workflow-run-dag.fixtures';
import { dagStory } from './workflow-run-dag.story-harness';
import type { Meta, StoryObj } from '@storybook/react-vite';

// Hidden from the sidebar unless the `stress` tag filter is on: these are
// synthetic graphs far larger than production DAGs, and some lay out slowly.
// Only stories covering a distinct layout path are tested.
const meta = {
  title: 'Pages/Runs/WorkflowRunDag/Stress tests',
  tags: ['stress', '!test'],
  parameters: { layout: 'padded' },
} satisfies Meta;

export default meta;
type Story = StoryObj<typeof meta>;

export const FanOut500: Story = {
  ...dagStory(
    () =>
      withProgress(fanOutFanIn(500), {
        frontierDepth: 1,
        failureRate: 0.02,
      }),
    '500-wide fan-out: one dagre rank holding 500 nodes and 1,000 edges converging on two points.',
  ),
  name: '⚠️ Fan out 500',
};

export const MapReduce20x20: Story = {
  ...dagStory(
    () =>
      withProgress(mapReduceTree(20, 20), {
        frontierDepth: 2,
        failureRate: 0.01,
        seed: 11,
      }),
    'A two-level map-reduce: 20 mappers of 20 workers each, a reduce per group, then a final reduce (442 tasks).',
  ),
  name: '⚠️ Map reduce 20x20',
};

export const LongChain300: Story = {
  ...dagStory(
    () => withProgress(linearChain(300), { frontierDepth: 120 }),
    '300 sequential steps: about 69,000px of width.',
  ),
  name: '⚠️ Long chain 300',
  tags: ['test'],
};

export const LongConditionalWorkflow: Story = {
  ...dagStory(
    () => conditionalStages(30, { completedStages: 18 }),
    '30 approval stages (182 tasks). Each stage waits on a review event and a cooldown sleep, then branches with one side skipped. Stage 18 is waiting on its event.',
  ),
  name: '⚠️ Long conditional workflow',
};

export const DenseLayered: Story = {
  ...dagStory(
    () =>
      withProgress(denseLayered({ layers: 15, width: 20, fanIn: 3 }), {
        frontierDepth: 9,
      }),
    '15 ranks of 20 tasks, each with 3 random parents from the two ranks before it: 300 nodes and about 850 crossing edges. This stresses dagre’s crossing minimisation.',
  ),
  name: '⚠️ Dense layered',
};

export const FanOut2000: Story = {
  ...dagStory(
    () =>
      withProgress(fanOutFanIn(2000), {
        frontierDepth: 1,
        failureRate: 0.01,
      }),
    '2,000-wide fan-out: 2,002 nodes and 4,000 edges.',
  ),
  name: '⚠️ Fan out 2000',
};

export const LongChain1000: Story = {
  ...dagStory(
    () => withProgress(linearChain(1000), { frontierDepth: 400 }),
    '1,000 sequential steps.',
  ),
  name: '⚠️ Long chain 1000',
  tags: ['test'],
};

export const ExtremeDenseLayered: Story = {
  ...dagStory(
    () =>
      withProgress(
        denseLayered({ layers: 40, width: 50, fanIn: 3, lookback: 3 }),
        { frontierDepth: 25 },
      ),
    '40 ranks of 50 tasks with 3 random parents from the last three ranks: 2,000 nodes and about 6,000 edges. Layout takes minutes in the worker while the page stays responsive.',
    { layoutFinishes: false },
  ),
  name: '⚠️ Extreme dense layered',
};
