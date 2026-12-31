# Changelog

All notable changes to `@hatchet-dev/sandbox`, the TypeScript SDK.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Each release reads its notes from the matching section here.

## [Unreleased]

## [0.1.9] - 2026-12-31

### Changed

- The staging URLs a provider returns for files over 2 MiB must be `http` or `https`. `file://` staging URLs are no longer accepted: `files.read`, `files.write` and `files.writeFiles` reject any other scheme with a `FilesystemError` of code `invalid_url`, without asking the provider for another URL. Brickie's default `--store` is a local directory, so files over 2 MiB now need an object store.

## [0.1.8] - 2026-12-08

### Added

- `grant` on `create` lets code inside the sandbox call Hatchet as the given session, for the `workflows` named, up to `maxRuns` times. The sandbox receives a `HATCHET_CLIENT_TOKEN` scoped to the grant, and the `withAuth` handler on the tools worker receives the session. The create must run inside a task, the access is revoked when the sandbox is killed or deleted and refused once that task's run ends. Vercel and Freestyle do not take environment variables at create yet and fail the create when `grant` is set. `@hatchet-dev/sandbox/wire` exports the `grant` schema.

## [0.1.7] - 2026-11-30

### Added

- `egress` on `create` sets the sandbox's outbound network policy. `'allow-all'` and `'deny-all'` set the whole policy, `{ allow: [...] }` denies everything but its entries and `{ deny: [...] }` allows everything but its entries. An entry is a domain such as `'example.com'` or `'*.example.com'`, an IP address, or a CIDR. The policy replaces the provider's default and is applied again whenever the sandbox is restored from a snapshot. Daytona, Modal and Freestyle only take allow lists, Freestyle only takes IPs and CIDRs, and deny lists take IPs and CIDRs on every provider. A provider that cannot express the policy fails the create with its own message. A self-hosted Brickie cluster ignores `egress` and `resources`, since its network policies and machine sizes come from the cluster's Helm values. `@hatchet-dev/sandbox/wire` exports the `egress` schema.

### Fixed

- A failed sandbox task rejected with the Hatchet SDK's bare array of error strings, so `err.message` was `undefined`. Every call now rejects with an `Error` whose `message` joins those strings and whose `cause` holds the original value.

## [0.1.6] - 2026-11-16

### Added

- `Sandbox.metadata` holds the sandbox's metadata as the operator stored it, which the provider's metadata seeds and the `metadata` given to `create` overrides, plus `hatchet.sandbox.provider`. Every task run of the sandbox carries it as run metadata, so runs can be filtered by any key in the dashboard. It comes from the `$create` and `$connect` results, so an operator that predates them leaves it empty. `hatchet.sandbox.delete` tags each deletion run with the deleted sandbox's metadata the same way.

## [0.1.5] - 2026-11-11

### Added

- `@hatchet-dev/sandbox/wire` exports the Zod schemas and types of the sandbox task protocol, `turnInput`, `turnResult`, `commandOutput`, `sandboxInfo`, `resources` and `metadata`. It imports nothing but `zod`, so code that spawns the sandbox task itself, such as a serverless durable task on an edge runtime where the main entry cannot load, can share the wire types instead of writing its own.

### Changed

- Every option the SDK accepts is now checked with Zod before a task is sent. Unknown option keys, an empty sandbox ID, path, or command, a non-positive `idleTimeoutMs`, `timeoutMs`, or `depth`, a sandbox `id` outside lowercase letters, digits, and hyphens, `inheritParentMetadata` without `from`, and a `download` or `upload` URL that is not https are rejected with a `ZodError`. The `resources` and `delete` checks that already existed throw a `ZodError` instead of a plain `Error`. Provider responses are checked the same way, so a malformed result fails the call instead of surfacing later as a missing field. `zod` 4 is a dependency of the package.

## [0.1.4] - 2026-11-09

### Fixed

- `resources.memory` and `resources.disk` strings without a unit were read as MiB, so a byte count such as `'1073741824'` asked for a billion MiB. A string now has to carry a unit (`Ki`, `Mi`, `Gi`, `Ti`, `K`, `M`, `G`, `T`) and is rejected otherwise. Pass a number for MiB.

## [0.1.3] - 2026-11-09

### Added

- `create({ resources })` asks the provider for a machine size, `{ vcpu, memory, disk }`. `memory` and `disk` take a number of MiB or a Kubernetes quantity such as `'512Mi'`, `'4Gi'` or `'8G'`, and travel as `memoryMib` and `diskMib` on the wire. A provider that cannot honour a field fails the create with its own message, so plan limits show up as the task error. A provider that does not know the option ignores it. On Hatchet Cloud, Archil sizes the sandbox on create and forks keep the source's size, so `resources` with `from` is rejected there. Daytona and Freestyle resize after create, which on Daytona needs resizing enabled for the organization and on Freestyle can only grow. E2B sizes on the template and rejects the option.

## [0.1.2] - 2026-11-03

### Added

- `create({ provider })` picks the sandbox provider by name when a tenant has more than one. It is sent as the `provider` metadata tag, so providers that already read that tag need no change.
- The SDK works against any sandbox provider. On first use it checks whether the tenant serves the `hatchet-sandbox` task and uses that; otherwise it keeps using `brickie-sandbox`. Existing deployments need no change. A tenant should serve one of the two: turning on `hatchet-sandbox` while durable tasks that already called `brickie-sandbox` are in flight makes those tasks fail on resume with a non-determinism error, so drain them first.
- `HATCHET_SANDBOX_OTEL=false` turns the OpenTelemetry instrumentor off. `BRICKIE_OTEL=false` still works.

### Changed

- The package declares `sideEffects: true` so bundlers keep the import that adds `hatchet.sandbox` to the client.
- Run metadata tags are now `hatchet.sandbox.fn`, `hatchet.sandbox.id`, `hatchet.sandbox.image` and `hatchet.sandbox.from` (were `brickie.fn`, `brickie.sandbox`, `brickie.image`, `brickie.from`). Update any dashboard or run filter that keys on the old names.

### Fixed

- `files.write` of a staged file replayed in a durable task after its signed upload URL expired now asks the provider for a new URL instead of failing with `staging_failed`. For both `write` and `read`, that renewal is a plain task run rather than a durable child, so it does not shift the replayed child sequence.
- `files.write` with several files over 2 MiB converts every input first and then takes staged keys in file order, so a durable replay assigns the same key to the same file.

## [0.1.1] - 2026-10-29

### Added

- `create({ from, inheritParentMetadata: true })` copies the parent sandbox's metadata onto the fork; tags given in `metadata` take precedence.
- `hatchet.sandbox.delete({ sandboxId?, metadata? })` and `sandbox.delete()`: remove sandboxes together with every snapshot and file stored for them. `kill()` keeps snapshots as before.

### Fixed

- `files.read` of a staged file replayed in a durable task after its signed URL expired now asks the provider to sign the same file again instead of failing with `staging_failed`.

## [0.1.0] - 2026-10-27

### Added

- `hatchet.sandbox.create`, `connect`, and `list` on the Hatchet client, by importing `@hatchet-dev/sandbox`.
- `Sandbox.exec` with `timeoutMs`, returning stdout, stderr, exit code, and per-step timings; `Sandbox.kill`.
- `Sandbox.files`: read, write, writeFiles, list, exists, getInfo, makeDir, rename, copy, remove, download, upload. Files over 2 MiB are staged through the provider's object store on presigned URLs.
- `create({ id, template, from, metadata, idleTimeoutMs })` for caller-chosen ids, images, forks, and expiry.
- Every call is a Hatchet task run, and a durable step inside a durable task.
- OpenTelemetry instrumentation, off with `BRICKIE_OTEL=false`.
