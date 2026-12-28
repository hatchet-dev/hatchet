import os

from examples.affinity_workers.worker import affinity_worker_workflow
from examples.batch_assign.worker import (
    batch_broadcast,
    batch_cancel,
    batch_child_batch_spawn,
    batch_child_spawn,
    batch_keyed,
    batch_keyed_failable,
    batch_keyed_interval,
    batch_large,
    batch_ordered,
    batch_simple,
    batch_single,
    child,
    child_batch,
)
from examples.bug_tests.dag_cancel_if_missing_output_key.worker import (
    cancel_if_missing_output_key_dag,
)
from examples.bug_tests.dag_parent_returns_none.worker import parent_returns_none_dag
from examples.bug_tests.dag_replay_child_reads_parent_output.worker import (
    dag_replay_child_reads_parent_output,
)
from examples.bug_tests.dag_replay_twice.worker import dag_replay_twice
from examples.bug_tests.durable_callback_ordering.worker import (
    callback_ordering_leaf,
    callback_ordering_mid,
    callback_ordering_root,
)
from examples.bug_tests.durable_child_key_duplicate_child.worker import (
    child_child_key_bug,
    durable_parent_child_key_bug,
)
from examples.bug_tests.durable_dag_child.worker import (
    dag_spawning_dag,
    diamond_dag,
    durable_spawner_dag,
    mixed_spawner_dag,
    multi_spawner_dag,
    parent_dag,
    spawned_child,
    spawned_child_dag,
)
from examples.bug_tests.durable_dag_idempotency_hang.worker import (
    durable_dag_idempotency_hang_bug_repro_wf,
    durable_dag_status_based_idempotency_wf,
)
from examples.bug_tests.durable_dag_replay_satisfied_order_gap.worker import replay_gap
from examples.bug_tests.durable_detached_child_replay.worker import (
    detached_child,
    reads_detached_child_result,
)
from examples.bug_tests.durable_evict_timeout.worker import evictable_durable
from examples.bug_tests.durable_replay_child_input_key_order.worker import (
    durable_replay_child_input_key_order,
    key_order_child_echoes_input,
    key_order_child_returns_dict,
)
from examples.bug_tests.durable_spawn_index_collision.worker import (
    durable_spawn_index_collision,
    spawn_index_child_a,
    spawn_index_child_b,
)
from examples.bug_tests.durable_stream_reconnect_mid_wait.worker import (
    durable_stream_reconnect_mid_wait,
)
from examples.bug_tests.payload_bug_on_replay.worker import (
    payload_initial_cancel_bug_workflow,
)
from examples.bug_tests.root_task_conditions.worker import (
    root_task_condition_workflows,
)
from examples.bug_tests.test_durable_event_wait_scopes.worker import scope_waiter
from examples.bug_tests.workflow_pause.worker import workflow_pause_concurrency_bug_task
from examples.bulk_fanout.worker import bulk_child_wf, bulk_parent_wf
from examples.bulk_operations.worker import (
    bulk_replay_test_1,
    bulk_replay_test_2,
    bulk_replay_test_3,
)
from examples.cancellation.worker import cancellation_workflow
from examples.concurrency_cancel_in_progress.worker import (
    concurrency_cancel_in_progress_workflow,
)
from examples.concurrency_cancel_in_progress_task_level.worker import (
    concurrency_cancel_in_progress_task_level_workflow,
)
from examples.concurrency_cancel_newest.worker import concurrency_cancel_newest_workflow
from examples.concurrency_cancel_newest_task_level.worker import (
    concurrency_cancel_newest_task_level_workflow,
)
from examples.concurrency_cancel_queued_except_newest.worker import (
    concurrency_cancel_queued_except_newest_workflow,
)
from examples.concurrency_cancel_queued_except_newest_with_parent_concurrency.worker import (
    concurrency_cancel_queued_except_newest_with_parent_concurrency_workflow,
)
from examples.concurrency_cancel_queued_except_oldest.worker import (
    concurrency_cancel_queued_except_oldest_workflow,
)
from examples.concurrency_cancel_queued_except_oldest_with_parent_concurrency.worker import (
    concurrency_cancel_queued_except_oldest_with_parent_concurrency_workflow,
)
from examples.concurrency_limit.worker import concurrency_limit_workflow
from examples.concurrency_limit_rr.worker import concurrency_limit_rr_workflow
from examples.concurrency_multiple_keys.worker import concurrency_multiple_keys_workflow
from examples.concurrency_shared.worker import (
    task_a as concurrency_shared_task_a,
)
from examples.concurrency_shared.worker import (
    task_b as concurrency_shared_task_b,
)
from examples.concurrency_shared.worker import (
    task_chain as concurrency_shared_task_chain,
)
from examples.concurrency_shared.worker import (
    task_mixed as concurrency_shared_task_mixed,
)
from examples.concurrency_workflow_level.worker import (
    concurrency_workflow_level_workflow,
)
from examples.conditions.worker import (
    cancel_if_event_workflow,
    cancel_if_or_workflow,
    cancel_if_sleep_workflow,
    cancel_if_workflow,
    skip_if_or_workflow,
    skip_if_sleep_workflow,
    task_condition_workflow,
    wait_for_event_only_workflow,
)
from examples.cron.cron_input import cron_input_example_send_greeting
from examples.dag.worker import dag_workflow
from examples.dag_builder.worker import (
    check_crm,
    look_up_company,
    notify_sales,
    send_follow_up_email,
    send_welcome_email,
    update_crm,
)
from examples.dataclasses.worker import say_hello
from examples.dedupe.worker import dedupe_child_wf, dedupe_parent_wf
from examples.dependency_injection.worker import (
    async_task_with_dependencies,
    di_workflow,
    durable_async_task_with_dependencies,
    failing_task_with_async_transaction,
    failing_task_with_exception_swallowing_dependency,
    failing_task_with_sync_transaction,
    failing_task_with_transaction_entered_before_exception_swallowing_dependency,
    sync_task_with_dependencies,
    task_with_shared_dependency,
    task_with_type_aliases,
)
from examples.dict_input.worker import say_hello_unsafely
from examples.durable.worker import (
    child_with_dict_input,
    dag_child_workflow,
    durable_child_key_dedup_replay,
    durable_non_determinism,
    durable_replay_reset,
    durable_sleep_event_spawn,
    durable_spawn_dag,
    durable_spawn_many_dags,
    durable_spawn_with_changed_child_input,
    durable_with_bulk_spawn,
    durable_with_spawn,
    durable_workflow,
    error_raising_durable_parent,
    error_raising_task,
    memo_now_caching,
    memo_task,
    spawn_child_task,
    wait_for_event_lookback,
    wait_for_or_event_lookback,
    wait_for_sleep_twice,
    wait_for_two_events_second_pushed_first,
)
from examples.durable_event.worker import (
    durable_event_task,
    durable_event_task_with_filter,
)
from examples.durable_eviction.worker import (
    branch_child,
    concurrent_branches,
    evictable_child_bulk_spawn,
    evictable_child_spawn,
    evictable_memo_then_wait_for_event,
    evictable_sleep,
    evictable_wait_for_event,
    multiple_eviction,
    non_evictable_sleep,
)
from examples.durable_eviction.worker import (
    bulk_child_task as eviction_bulk_child_task,
)
from examples.durable_eviction.worker import (
    child_task as eviction_child_task,
)
from examples.durable_streams.worker import (
    durable_streams_progress,
    durable_streams_retrying_progress,
)
from examples.dynamic_dag.worker import (
    dynamic_dag_greet,
    dynamic_dag_shout,
    dynamic_dag_skipped,
)
from examples.events.worker import event_workflow
from examples.fanout.worker import child_wf, parent_wf
from examples.fanout_sync.worker import sync_fanout_child, sync_fanout_parent
from examples.idempotency.worker import (
    idempotent_status_based_task,
    idempotent_status_based_task_with_retries,
    idempotent_task,
    idempotent_task_short_window,
)
from examples.lifespans.simple import lifespan, lifespan_task
from examples.logger.workflow import logging_workflow
from examples.non_retryable.worker import non_retryable_workflow
from examples.on_failure.worker import on_failure_wf, on_failure_wf_with_details
from examples.opentelemetry_instrumentation.worker import (
    otel_simple_task,
    otel_spawn_parent,
    otel_workflow,
)
from examples.pdf_pipeline.worker import pdf_pipeline
from examples.rate_limit_pause.worker import rate_limit_pause_task
from examples.retry_after.worker import (
    retry_after_exponential_backoff,
    retry_after_overrides_backoff,
    retry_after_upstream_delay,
)
from examples.return_exceptions.worker import (
    exception_parsing_workflow,
    return_exceptions_task,
)
from examples.run_details.worker import run_detail_test_workflow
from examples.serde.worker import serde_workflow
from examples.simple.worker import simple, simple_durable
from examples.support_agent.worker import (
    escalate_ticket,
    generate_reply,
    support_agent,
    triage_ticket,
)
from examples.timeout.worker import refresh_timeout_wf, timeout_wf
from examples.webhook_with_scope.worker import (
    webhook_with_scope,
    webhook_with_static_payload,
)
from examples.webhooks.worker import webhook
from examples.welcome_email.worker import welcome_email
from examples.workflow_pause.worker import pausable_workflow
from hatchet_sdk import Hatchet, WorkerLabel

hatchet = Hatchet()


def main() -> None:
    worker = hatchet.worker(
        "e2e-test-worker",
        slots=250,
        labels=[
            WorkerLabel(
                key="pytest-process", value=os.getenv("PYTEST_XDIST_WORKER", "main")
            )
        ],
        workflows=[
            affinity_worker_workflow,
            durable_streams_progress,
            durable_streams_retrying_progress,
            batch_simple,
            batch_keyed,
            batch_keyed_interval,
            batch_keyed_failable,
            batch_large,
            batch_single,
            batch_ordered,
            batch_broadcast,
            batch_child_spawn,
            batch_child_batch_spawn,
            child_batch,
            child,
            batch_cancel,
            bulk_child_wf,
            bulk_parent_wf,
            concurrency_limit_workflow,
            concurrency_limit_rr_workflow,
            concurrency_multiple_keys_workflow,
            dag_workflow,
            dedupe_child_wf,
            dedupe_parent_wf,
            durable_workflow,
            child_wf,
            event_workflow,
            parent_wf,
            on_failure_wf,
            on_failure_wf_with_details,
            logging_workflow,
            timeout_wf,
            refresh_timeout_wf,
            task_condition_workflow,
            skip_if_sleep_workflow,
            skip_if_or_workflow,
            cancel_if_event_workflow,
            cancel_if_sleep_workflow,
            cancel_if_or_workflow,
            wait_for_event_only_workflow,
            cron_input_example_send_greeting,
            cancellation_workflow,
            sync_fanout_parent,
            sync_fanout_child,
            non_retryable_workflow,
            retry_after_upstream_delay,
            retry_after_exponential_backoff,
            retry_after_overrides_backoff,
            concurrency_workflow_level_workflow,
            concurrency_cancel_newest_workflow,
            concurrency_cancel_in_progress_workflow,
            concurrency_shared_task_a,
            concurrency_shared_task_b,
            concurrency_shared_task_mixed,
            concurrency_shared_task_chain,
            concurrency_cancel_queued_except_newest_workflow,
            concurrency_cancel_queued_except_oldest_workflow,
            concurrency_cancel_queued_except_newest_with_parent_concurrency_workflow,
            concurrency_cancel_queued_except_oldest_with_parent_concurrency_workflow,
            concurrency_cancel_newest_task_level_workflow,
            concurrency_cancel_in_progress_task_level_workflow,
            di_workflow,
            payload_initial_cancel_bug_workflow,
            cancel_if_missing_output_key_dag,
            parent_returns_none_dag,
            dag_replay_twice,
            dag_replay_child_reads_parent_output,
            run_detail_test_workflow,
            lifespan_task,
            simple,
            simple_durable,
            bulk_replay_test_1,
            bulk_replay_test_2,
            bulk_replay_test_3,
            webhook,
            webhook_with_scope,
            webhook_with_static_payload,
            return_exceptions_task,
            exception_parsing_workflow,
            wait_for_sleep_twice,
            spawn_child_task,
            durable_with_spawn,
            durable_with_bulk_spawn,
            durable_sleep_event_spawn,
            durable_event_task,
            durable_event_task_with_filter,
            async_task_with_dependencies,
            sync_task_with_dependencies,
            durable_async_task_with_dependencies,
            task_with_type_aliases,
            task_with_shared_dependency,
            failing_task_with_sync_transaction,
            failing_task_with_async_transaction,
            failing_task_with_exception_swallowing_dependency,
            failing_task_with_transaction_entered_before_exception_swallowing_dependency,
            say_hello,
            say_hello_unsafely,
            dynamic_dag_greet,
            dynamic_dag_shout,
            dynamic_dag_skipped,
            look_up_company,
            check_crm,
            notify_sales,
            send_welcome_email,
            send_follow_up_email,
            update_crm,
            serde_workflow,
            durable_spawn_dag,
            dag_child_workflow,
            durable_non_determinism,
            child_with_dict_input,
            durable_spawn_with_changed_child_input,
            durable_replay_reset,
            memo_task,
            evictable_sleep,
            evictable_wait_for_event,
            evictable_memo_then_wait_for_event,
            evictable_child_spawn,
            evictable_child_bulk_spawn,
            multiple_eviction,
            non_evictable_sleep,
            eviction_child_task,
            eviction_bulk_child_task,
            concurrent_branches,
            branch_child,
            memo_now_caching,
            wait_for_event_lookback,
            wait_for_or_event_lookback,
            wait_for_two_events_second_pushed_first,
            otel_simple_task,
            otel_spawn_parent,
            otel_workflow,
            pdf_pipeline,
            support_agent,
            triage_ticket,
            generate_reply,
            escalate_ticket,
            welcome_email,
            durable_parent_child_key_bug,
            child_child_key_bug,
            durable_spawn_index_collision,
            spawn_index_child_a,
            durable_replay_child_input_key_order,
            key_order_child_returns_dict,
            key_order_child_echoes_input,
            spawn_index_child_b,
            durable_child_key_dedup_replay,
            durable_spawn_many_dags,
            idempotent_task,
            idempotent_task_short_window,
            idempotent_status_based_task,
            idempotent_status_based_task_with_retries,
            error_raising_durable_parent,
            error_raising_task,
            cancel_if_workflow,
            pausable_workflow,
            scope_waiter,
            parent_dag,
            spawned_child,
            spawned_child_dag,
            dag_spawning_dag,
            diamond_dag,
            multi_spawner_dag,
            durable_spawner_dag,
            mixed_spawner_dag,
            evictable_durable,
            durable_stream_reconnect_mid_wait,
            replay_gap,
            detached_child,
            reads_detached_child_result,
            callback_ordering_leaf,
            callback_ordering_mid,
            callback_ordering_root,
            workflow_pause_concurrency_bug_task,
            *root_task_condition_workflows,
            rate_limit_pause_task,
            durable_dag_idempotency_hang_bug_repro_wf,
            durable_dag_status_based_idempotency_wf,
        ],
        lifespan=lifespan,
    )

    worker.start()


if __name__ == "__main__":
    main()
