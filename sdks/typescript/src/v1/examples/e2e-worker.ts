/**
 * Shared e2e worker - registers all v1 example workflows for e2e tests.
 * Spawned by jest.e2e-global-setup and killed by jest.e2e-global-teardown.
 * Set HATCHET_CLIENT_WORKER_HEALTHCHECK_ENABLED=true and
 * HATCHET_CLIENT_WORKER_HEALTHCHECK_PORT before running.
 */
import { hatchet } from './hatchet-client';
import { bulkChild, bulkParentWorkflow } from './bulk_fanout/workflow';
import { bulkReplayTest1, bulkReplayTest2, bulkReplayTest3 } from './bulk_operations/workflow';
import { cancellationWorkflow } from './cancellation/cancellation-workflow';
import { taskConditionWorkflow } from './conditions/complex-workflow';
import { concurrencyCancelInProgressWorkflow } from './concurrency_cancel_in_progress/workflow';
import { concurrencyCancelNewestWorkflow } from './concurrency_cancel_newest/workflow';
import { concurrencyCancelQueuedExceptNewestWorkflow } from './concurrency_cancel_queued_except_newest/workflow';
import { concurrencyCancelQueuedExceptOldestWorkflow } from './concurrency_cancel_queued_except_oldest/workflow';
import { concurrencyMultipleKeysWorkflow } from './concurrency_multiple_keys/workflow';
import {
  concurrencySharedMixedWorkflow,
  concurrencySharedWorkflowA,
  concurrencySharedWorkflowB,
} from './concurrency_shared/workflow';
import { concurrencyWorkflowLevelWorkflow } from './concurrency_workflow_level/workflow';
import { dag } from './dag/workflow';
import {
  checkCrm,
  enrichLead,
  notifySales,
  scoreLead,
  sendFollowUp,
  sendNurtureEmail,
  updateCrm,
} from './dag_builder/workflow';
import { dynamicDagGreet, dynamicDagShout, dynamicDagSkipped } from './dynamic_dag/workflow';
import {
  durableWorkflow,
  waitForSleepTwice,
  spawnChildTask,
  durableWithSpawn,
  durableWithBulkSpawn,
  durableSleepEventSpawn,
  durableWithExplicitSpawn,
  durableNonDeterminism,
  durableReplayReset,
  dagChildWorkflow,
  durableSpawnDag,
  waitForEventLookback,
  waitForOrEventLookback,
  waitForTwoEventsSecondPushedFirst,
  errorRaisingTask,
  errorRaisingDurableParent,
} from './durable/workflow';
import { durableEvent, durableEventWithFilter } from './durable_event/workflow';
import {
  evictableSleep,
  evictableWaitForEvent,
  evictableMemoThenWaitForEvent,
  evictableChildSpawn,
  multipleEviction,
  nonEvictableSleep,
  childTask as evictionChildTask,
  bulkChildTask,
  evictableChildBulkSpawn,
} from './durable_eviction/workflow';
import {
  callbackOrderingLeaf,
  callbackOrderingMid,
  callbackOrderingRoot,
} from './durable_callback_ordering/workflow';
import { durableSleep } from './durable_sleep/workflow';
import { progressTask, retryingProgressTask } from './durable-streams/workflow';
import { createLoggingWorkflow } from './logger/workflow';
import { nonRetryableWorkflow } from './non_retryable/workflow';
import { retryAfterExponentialBackoff, retryAfterUpstreamDelay } from './retry_after/workflow';
import { failureWorkflow } from './on_failure/workflow';
import { idempotentTask, idempotentTaskShortWindow } from './idempotency/workflow';
import { lower } from './on_event/workflow';
import { returnExceptionsTask } from './return_exceptions/workflow';
import { runDetailTestWorkflow } from './run_details/workflow';
import { helloWorld, helloWorldDurable } from './simple/e2e-workflows';
import {
  batchSimple,
  batchKeyed,
  batchKeyedFailable,
  batchKeyedInterval,
  batchLarge,
  batchSingle,
  batchOrdered,
  batchBroadcast,
  batchCancel,
  child as batchChild,
  childBatch as batchChildBatch,
  batchChildSpawn,
  batchChildBatchSpawn,
} from './batch_assign/workflow';
import { streamingTask } from './streaming/workflow';
import { dagStream, longStream } from './subscribe_to_stream/workflow';
import { timeoutTask, refreshTimeoutTask } from './timeout/workflow';
import { webhookWorkflow } from './webhooks/workflow';
import {
  childIndexChild,
  childIndexParent,
  childIndexBulkParent,
  scenarioTask,
  orchestratorTask,
} from './child_index/workflow';
import {
  supportAgent,
  triageTicket,
  generateReply,
  escalateTicket,
} from './support_agent/workflow';
import { welcomeEmail } from './welcome_email/workflow';
import { pdfPipeline } from './pdf_pipeline/workflow';

const workflows = [
  bulkChild,
  bulkParentWorkflow,
  bulkReplayTest1,
  bulkReplayTest2,
  bulkReplayTest3,
  cancellationWorkflow,
  taskConditionWorkflow,
  concurrencyCancelInProgressWorkflow,
  concurrencyCancelNewestWorkflow,
  concurrencyCancelQueuedExceptNewestWorkflow,
  concurrencyCancelQueuedExceptOldestWorkflow,
  concurrencyMultipleKeysWorkflow,
  concurrencySharedWorkflowA,
  concurrencySharedWorkflowB,
  concurrencySharedMixedWorkflow,
  concurrencyWorkflowLevelWorkflow,
  dag,
  dynamicDagGreet,
  dynamicDagShout,
  dynamicDagSkipped,
  enrichLead,
  checkCrm,
  scoreLead,
  notifySales,
  sendFollowUp,
  sendNurtureEmail,
  updateCrm,
  durableWorkflow,
  waitForSleepTwice,
  spawnChildTask,
  durableWithSpawn,
  durableWithBulkSpawn,
  durableSleepEventSpawn,
  durableWithExplicitSpawn,
  durableNonDeterminism,
  durableReplayReset,
  dagChildWorkflow,
  durableSpawnDag,
  waitForEventLookback,
  waitForOrEventLookback,
  waitForTwoEventsSecondPushedFirst,
  errorRaisingTask,
  errorRaisingDurableParent,
  durableEvent,
  durableEventWithFilter,
  callbackOrderingLeaf,
  callbackOrderingMid,
  callbackOrderingRoot,
  durableSleep,
  progressTask,
  retryingProgressTask,
  evictableSleep,
  evictableWaitForEvent,
  evictableMemoThenWaitForEvent,
  evictableChildSpawn,
  multipleEviction,
  nonEvictableSleep,
  evictionChildTask,
  bulkChildTask,
  evictableChildBulkSpawn,
  createLoggingWorkflow(hatchet),
  nonRetryableWorkflow,
  retryAfterUpstreamDelay,
  retryAfterExponentialBackoff,
  failureWorkflow,
  idempotentTask,
  idempotentTaskShortWindow,
  lower,
  returnExceptionsTask,
  runDetailTestWorkflow,
  helloWorld,
  helloWorldDurable,
  streamingTask,
  dagStream,
  longStream,
  timeoutTask,
  refreshTimeoutTask,
  webhookWorkflow,
  childIndexChild,
  childIndexParent,
  childIndexBulkParent,
  scenarioTask,
  orchestratorTask,
  supportAgent,
  triageTicket,
  generateReply,
  escalateTicket,
  welcomeEmail,
  pdfPipeline,
  batchSimple,
  batchKeyed,
  batchKeyedFailable,
  batchKeyedInterval,
  batchLarge,
  batchSingle,
  batchOrdered,
  batchBroadcast,
  batchCancel,
  batchChild,
  batchChildBatch,
  batchChildSpawn,
  batchChildBatchSpawn,
];

async function main() {
  const worker = await hatchet.worker('e2e-test-worker', {
    workflows,
    slots: 100,
  });

  void worker.start();
  await worker.waitUntilReady(30_000);
  console.log('[e2e-worker] Worker registered and ready');

  await new Promise(() => {});
}

main().catch((err) => {
  console.error('e2e-worker failed:', err);
  process.exit(1);
});
