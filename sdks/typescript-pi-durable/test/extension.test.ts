import { BACKGROUND_CONTEXT } from '@earendil-works/chord/context';
import type { ToolDiagnostic, ToolRegistration } from '@earendil-works/pi-durable';
import type { HatchetClient } from '@hatchet-dev/typescript-sdk/v1';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { recordingSnapshot } from '../src/extension.js';
import { SandboxEnv } from '../src/sandbox-env.js';

describe('recordingSnapshot', () => {
  const failingList = {
    sandbox: {
      list: async () => {
        throw new Error('list failed');
      },
    },
  } as unknown as HatchetClient;

  afterEach(() => {
    vi.restoreAllMocks();
  });

  function run(execute: () => Promise<unknown>) {
    const diagnostics: ToolDiagnostic[] = [];
    const tool = recordingSnapshot({ name: 'bash', execute } as unknown as ToolRegistration);
    const api = {
      env: new SandboxEnv(failingList, 'sb', { template: 'node:24-alpine' }),
      diagnostic: (diagnostic: ToolDiagnostic) => diagnostics.push(diagnostic),
    };
    const pending = tool.execute({} as never, api as never, BACKGROUND_CONTEXT);
    return { pending, diagnostics };
  }

  it("keeps the tool's result when the snapshot cannot be recorded", async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const result = { output: [{ type: 'text', text: 'ok' }] };
    const { pending, diagnostics } = run(async () => result);
    expect(await pending).toBe(result);
    expect(diagnostics).toEqual([
      {
        severity: 'warn',
        message: 'Could not record the sandbox snapshot; a fork may use an older snapshot.',
      },
    ]);
    expect(warn).toHaveBeenCalledWith(
      expect.any(String),
      expect.objectContaining({ message: 'list failed' })
    );
  });

  it("keeps the tool's error when the snapshot cannot be recorded", async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const { pending } = run(async () => {
      throw new Error('tool failed');
    });
    await expect(pending).rejects.toThrow('tool failed');
  });
});
