# Changelog

All notable changes to `@hatchet-dev/pi-durable`.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Each release reads its notes from the matching section here.

## [0.3.0] - 2026-12-31

### Changed

- Needs pi-durable, pi-ai and chord `~1.12.0` (was `~1.5.0`), and `@hatchet-dev/typescript-sdk` 1.46.0 or newer: the session's streams are read with `streams.subscribe()`, which replaces the deprecated `streams.events()`. A session stored by 0.2.0 opens with 0.3.0; pi-durable does not promise the reverse, so a session should not go back to 0.2.0 once 0.3.0 wrote it.
- `SandboxEnv.flushDir`, which pi-durable 1.8 requires, fails with `not_supported`, as `flushFile` does.

### Fixed

- When recording the sandbox's snapshot after a tool that changes the workspace failed, the failure replaced the tool's result or error. The tool now keeps its result, and the failure is a warning on the call.
- `SandboxEnv` refused workspace paths whose name starts with `..`, such as `/workspace/..notes`, as outside the workspace.

## [0.2.0] - 2026-11-20

### Added

- `openHatchetStorage` (experimental), a pi-durable `Storage` kept in a Hatchet durable stream topic, so a session fails over to any worker. It refuses to open a topic whose oldest messages are past retention, or one two owners wrote. The e2e suite runs pi-durable's storage conformance suite against it, and the session flow on both SQLite and Hatchet storage.

## [0.1.0] - 2026-11-16

### Added

- `defineSessionTask` hosts one pi-durable session per Hatchet task run, with concurrency on the session id so a session has one owner at a time, retries that move the session to a new worker after a crash, and a scheduled run for the session's next wake-up.
- `SessionClient` creates and wakes sessions, sends `input`, `fork` and `abort` messages to a session's inbox stream, and reads its `SessionView` stream.
- `sandboxCoding()` installs pi's read, write, edit and bash tools, and `sandboxEnvs()` runs each conversation's tool calls in its own Hatchet sandbox. A fork starts from the sandbox snapshot taken at the fork point.
- `SandboxEnv`, a pi-durable `ExecutionEnv` backed by a Hatchet sandbox. `PI_SANDBOX_TESTS=1 pnpm test` runs pi-durable's `ExecutionEnv` conformance suite against it on a real sandbox.
- Needs `@hatchet-dev/sandbox` 0.1.5 or newer: commands run through `Sandbox.exec`, on whichever sandbox task the tenant serves. Aborting a command stops waiting for it, but the command runs on in the sandbox until it ends or times out.
