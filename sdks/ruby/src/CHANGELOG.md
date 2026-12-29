## Hatchet SDK Changelog

All notable changes to Hatchet's Ruby SDK will be documented in this changelog.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.16.0] - 2026-12-29

### Added

- `hatchet.webhooks`, with `list_outbound`, `create_outbound`, and `delete_outbound` for managing outbound webhooks, which send a signed request to a URL when a task in a workflow starts, completes, fails, or is cancelled.

## [0.15.2] - 2026-12-29

### Fixed

- Durable tasks no longer get stuck on replay after the connection to the engine drops before a durable operation, such as a sleep, is acknowledged and the task catches the resulting error. Starting another durable operation in the same invocation now raises a `Hatchet::Error`, so the task fails and can be retried.

## [0.15.1] - 2026-12-24

### Fixed

- `hatchet.dynamic_dag` now raises an `ArgumentError` naming the task and the missing parent when a task's parent is not in the DAG.

## [0.15.0] - 2026-12-21

### Added

- Optional end-to-end payload encryption. Pass `payload_encryptor: Hatchet::PayloadEncryptor.new(key_provider)` to `Hatchet::Client.new` and declare a workflow or standalone task with `encrypt_payloads: true` to encrypt its inputs and its task outputs with AES-256-GCM before they are sent to Hatchet, so the engine only stores ciphertext. The payload format is shared with the Python SDK, so payloads encrypted by either SDK decrypt in the other. Inputs are encrypted when sent through the workflow or task object (`run`, `run_no_wait`, `run_many`, `run_many_no_wait`, `schedule`, `create_cron`). Inputs sent with `runs.create`, `cron.create`, `scheduled.create`, a workflow name string, or the dashboard are sent in plain text, and the worker logs a warning when it runs one. Event payloads are encrypted when pushed with `encrypt_payload: true` on `events.push` and `events.create` (also an `:encrypt_payload` key on each `events.bulk_push` event), and are decrypted for the runs they trigger and for durable tasks waiting on them; event filters and durable event wait expressions cannot reference them. Data keys are generated and unwrapped by a `Hatchet::KeyProvider` subclass you implement, e.g. with your KMS. A worker only decrypts the inputs, parent outputs, and event payloads of tasks in workflows declared with `encrypt_payloads: true`, and fails tasks of other workflows that receive one; any task can read the result of a child it spawned. Output serialization errors of these workflows omit the error message, because failure messages are stored in plain text. Uses the `openssl` standard library, so there is no new dependency.
- `data_key_max_age_seconds` on `Hatchet::PayloadEncryptor`, how long a process can use a data key without going back to the `KeyProvider`, two hours by default. Once access to the wrapping key is revoked, encrypting and decrypting raise within that time.
- `Hatchet::KeyProvider#get_key_name`, which can choose a different key for each run from its input, e.g. one per customer. The name it returns is passed to `generate_data_key`, and a run's task outputs are encrypted with the same key as its input.
- `Hatchet::PayloadDecryptionError`, a `NonRetryableError` raised when a task receives an encrypted payload it may not decrypt, or when a client without a `payload_encryptor` waits for the result of a run with encrypted payloads. Only tasks and waiting for a run's result (`run`, `ref.result`) decrypt payloads; `runs.get`, `runs.get_task_run`, `runs.get_details`, `runs.list`, `runs.get_result`, `runs.poll`, `cron`, `scheduled`, and `events` return encrypted payloads as stored.

### Fixed

- `cron.create` and `Workflow#create_cron` no longer raise `ArgumentError: priority cannot be nil` when no `priority` is given.

## [0.14.1] - 2026-12-15

### Changed

- Regenerated REST and protobuf bindings for `additional_metadata_operator`, `running_filter`, and `idempotency_keys` on `TasksFilter` and `V1TaskFilter`, which select the runs to cancel or replay. `hatchet.runs` doesn't accept them yet.

## [0.14.0] - 2026-12-10

### Added

- `hatchet.dynamic_dag` and `Hatchet::DynamicDagTask`, which build a DAG at runtime out of standalone tasks a worker has already registered, with parents and `wait_for`, `skip_if`, and `cancel_if` conditions. `create` registers the DAG with Hatchet, replacing an existing dynamic DAG with the same name and raising if the name belongs to any other workflow, and returns the DAG with its `workflow_id` set. Save either that `workflow_id`, to fetch the DAG later with `hatchet.dynamic_dags.get`, or `to_json`, to rebuild it later without calling Hatchet with `hatchet.dynamic_dags.from_json`, then run, schedule, or create crons of it like any other workflow. `get_task_output` returns one task's output from a run's result. Requires an engine that supports `CreateDynamicDag` and `GetDynamicDag`.

## [0.13.3] - 2026-12-08

### Changed

- Regenerated protobuf bindings for `requires_auth` on `CreateWorkflowVersionRequest` and `auth_context` on `AssignedAction`, which the engine uses for sandbox run tokens. Nothing in the Ruby SDK reads them yet.

## [0.13.2] - 2026-12-02

### Changed

- Internal names in the durable event listener now say "satisfied entry" instead of "completion", matching the engine. No behavior change.

## [0.13.1] - 2026-11-30

### Added

- Optional field `capabilities` on the `APIToken` and `CreateAPITokenRequest` REST types, the capabilities that limit which REST operations and gRPC procedures an API token can call. Tokens created without it hold `all`.
- `api_token_capability_list` and `tenant_role_list` REST methods, which list the capabilities an API token can hold and the roles a tenant member can hold.

## [0.13.0] - 2026-11-23

### Added

- `max_reassignments_allowed:` option on tasks and durable tasks, the number of times a task can be reassigned to a new worker (when its worker stops heartbeating or never acknowledges the assignment) before it fails instead. Set it to `0` to never reassign a task, for example when re-running it is unsafe or when it crashes its worker. When unset, the server's default limit applies; the server's limit also caps this value. Raises `ArgumentError` for negative values.

### Fixed

- The `Hatchet::BatchTaskConfig` docs no longer say a batch flushes once `group_max_runs` is exceeded. While a group has `group_max_runs` batches running, its ready batches stay buffered. The docs also give the engine defaults: `max_interval_ms` is 1000, measured from when a batch's first item is buffered, and `group_max_runs` is 100.

## [0.12.4] - 2026-11-17

### Fixed

- Triggering a run, bulk triggering and pushing events, one at a time or in bulk, now retry when the engine throttles the call with `RESOURCE_EXHAUSTED` and a `google.rpc.RetryInfo` detail, waiting the delay the server asks for. Other errors, including `RESOURCE_EXHAUSTED` without `RetryInfo`, are raised at once as before. The wait doubles with each retry up to 5 seconds and is extended by a random amount of up to 20%, so that clients throttled together do not all retry at the same moment. At most 5 attempts are made, and a call the server asks to wait longer than 5 seconds fails at once with the server's error.

## [0.12.3] - 2026-11-16

### Fixed

- The REST client accepts the `BATCH_BUFFERED` task event type and the `STREAM_TOPIC`, `STREAM_MESSAGE` and `STREAM_RETENTION` tenant resources, which the engine already returns.

## [0.12.2] - 2026-11-10

### Fixed

- Task `wait_for` and `skip_if` conditions grouped with `Hatchet.or_`, and `Hatchet::ParentCondition`s, were silently dropped at workflow registration, so those tasks ran without waiting or skipping. They are now registered with the engine.
- `Context#was_skipped?` returns true only for a parent the engine marked as skipped, instead of for any parent whose output is missing.

## [0.12.1] - 2026-11-02

### Added

- `TenantEntitlements#sandbox_operator`, the tenant's sandbox entitlement.

## [0.12.0] - 2026-10-26

### Added

- Adds `hatchet.streams`, a client for durable streams: topics that store messages independent of any run, which readers can resume from a cursor. `publish` returns once a message is stored, keeps a client's messages to a topic in call order, and batches publishes queued behind an in-flight request (`batch_timeout:` holds a message to gather more). Payloads over 4 MiB are uploaded over REST, up to 64 MiB. `subscribe` reads a topic from the oldest retained message or a `cursor:`, yielding to a block or returning an `Enumerator`, and resubscribes from the last event read when the connection drops. `reset` starts new readers after the latest message or a given cursor, and `topic_metadata` describes a topic's retained messages.

## [0.11.2] - 2026-10-27

### Changed

- The REST client sends `Accept: application/json` on the Slack OAuth start and callback calls, since the API now declares a `429 Too Many Requests` response on every authenticated operation.

## [0.11.1] - 2026-10-23

### Fixed

- [Durable tasks](https://docs.hatchet.run/v1/durable-tasks) no longer stall after the worker's durable stream reconnects in the middle of a wait. The worker now reports the last completion it received in its status requests, so the engine resumes delivery from there instead of holding later completions until the task is evicted and replayed.

## [0.11.0] - 2026-10-14

### Added

- Adds `hatchet.rate_limits.pause(key:, until_time:)` and `Context#pause_rate_limit(key, until_time:)`, which keep queued runs that consume a rate limit key from starting until a given time.

## [0.10.0] - 2026-10-08

### Added

- Adds `RetryAfterError`, which allows for custom retry strategies.

## [0.9.0] - 2026-09-23

### Added

- Added `pause` and `unpause` methods to the workflows client (`hatchet.workflows.pause(workflow_id, queue_ttl:)`) and to workflows (`workflow.pause(queue_ttl:)`). `queue_ttl` is how long runs stay queued while the workflow is paused, in seconds or as a duration string, and the behavior (`QUEUE` or `DROP`) for cron and scheduled runs triggered while paused can optionally be set, both defaulting to `QUEUE`.

## [0.8.1] - 2026-10-05

### Fixed

- [Durable tasks](https://docs.hatchet.run/v1/durable-tasks) with many concurrent waits no longer flood the engine with worker status requests. The durable listener sent one worker status request per wait, each listing every pending wait, which was quadratic in the number of waits; each request now lists only the waits registered since the previous one.
- The periodic worker status request lists only waits that have been pending for more than two seconds, is sent every five seconds instead of every second, and is split into requests of at most 10,000 entries so it stays under the gRPC message size limit.

## [0.8.0] - 2026-09-02

### Added

- Added support for tenant-scoped shared concurrency strategies: declare a `ConcurrencyExpression` with `is_tenant_scoped: true` and a `name`, and every task declaring the same name (across workflows) consumes the same concurrency limit. Re-declaring a name updates the strategy in place, and tenant-scoped entries mix freely with workflow-scoped entries in one chain.
- `max_runs` on `ConcurrencyExpression` now accepts an `Integer` or a `String`: a string is a CEL expression over task input computing the max runs for each concurrency group, so different groups (e.g. pricing tiers) can have different limits.


## [0.7.0] - 2026-08-26

### Changed

- Adds support for `CANCEL_QUEUED_EXCEPT_NEWEST` and `CANCEL_QUEUED_EXCEPT_OLDEST` concurrency strategies.


## [0.6.0] - 2026-07-23

### Changed

- Adds beta `batch_task` methods to both tasks and workflows, allowing for dynamic batching based on either time or batch size.


## [0.5.0] - 2026-07-22

### Added

- Adds support for terminal status-based idempotency keys, which are released when the task holding the key reaches a terminal state (either completed, cancelled, or having failed and exhausted all retries).

## [0.4.0] - 2026-06-03

### Added

- Adds support for defining **idempotency keys** on workflows and standalone tasks via an `idempotency` option, which ensures that they're only run once in a provided time window, based on a CEL expression. Triggers that collide with an existing run raise an `IdempotencyCollisionError` containing the existing run's ID.

## [0.3.1] - 2026-06-12

### Fixed

- Fixed an issue where errors raised by child tasks spawned inside a durable parent task were not propagated back to the parent. The parent can now catch the child's error and handle it gracefully.

## [0.3.0] - 2026-04-28

### Added

- Durable execution primitives for Ruby workers, including `Hatchet::DurableContext`.
- Durable eviction support via `Hatchet::EvictionPolicy` and worker-side eviction management/cache.
- Engine-version gating helpers (`Hatchet::MinEngineVersion`, semver parsing/comparison utilities).
- Durable eviction examples for Ruby (`worker` and `push_event`) in both SDK and top-level examples.
- New exception and type-surface additions for durable features.

### Changed

- Worker runtime and runner internals to support durable replay, event waits, and eviction lifecycle behavior.
- gRPC dispatcher/admin clients and generated contracts to align with durable execution and eviction flows.
- Task/workflow definitions and worker object wiring to expose durable/eviction configuration in the public API.
- RBS signatures expanded across durable context, eviction policy/manager/cache, worker runner, task/workflow, and gRPC clients.
- Test coverage expanded with focused specs for durable context, eviction manager/cache, listener behavior, runner integration, and engine version helpers.

## [0.2.0] - 2026-03-03

### Added

- Adds `desired_worker_labels` support to `trigger_workflow` and `bulk_trigger_workflow` to allow dynamically routing task runs to a specific worker at trigger time
- Cron expressions now support an optional leading seconds field (6-part expressions), e.g. `30 * * * * *` to trigger at 30 seconds past every minute.

## [0.1.1] - 2026-02-27

### Changed

- Updated internal dependencies to address security advisories.

## [0.1.0] - 2025-02-15

- Initial release of the Ruby SDK for Hatchet
- Task orchestration with simple tasks, DAGs, and child/fanout workflows
- Durable execution with durable tasks, durable events, and durable sleep
- Concurrency control (limit, round-robin, cancel in progress, cancel newest, multiple keys, workflow-level)
- Rate limiting
- Event-driven workflows
- Cron and scheduled workflows
- Retries with configurable backoff strategies
- Timeout management with refresh support
- On-failure and on-success callbacks
- Streaming support
- Webhook integration
- Bulk operations (fanout, replay)
- Priority scheduling
- Sticky and affinity worker assignment
- Deduplication
- Manual slot release
- Dependency injection
- Unit testing helpers
- Logging integration
- Run detail inspection
- RBS type signatures for IDE support
- REST and gRPC client support
