/* eslint-disable require-yield */
import sleep from '@hatchet/util/sleep';
import { DurableListenerClient } from './durable-listener-client';

jest.mock('@hatchet/util/sleep', () => ({
  __esModule: true,
  default: jest.fn(() => Promise.resolve()),
}));

const mockedSleep = jest.mocked(sleep);

function noopLogger() {
  return { info: jest.fn(), warn: jest.fn(), error: jest.fn(), debug: jest.fn() };
}

function mockConfig(): any {
  return { logger: () => noopLogger(), log_level: 'OFF' };
}

async function settle(ms = 50): Promise<void> {
  await new Promise<void>((r) => {
    setTimeout(r, ms);
  });
}

function emptyStream(): AsyncIterable<any> {
  return (async function* empty() {})();
}

function errorStream(err: Error): AsyncIterable<any> {
  return (async function* throwErr() {
    throw err;
  })();
}

function hangingStream(): { stream: AsyncIterable<any>; end: () => void } {
  let resolver!: () => void;
  const gate = new Promise<void>((r) => {
    resolver = r;
  });
  const stream = (async function* hang() {
    await gate;
  })();
  return { stream, end: () => resolver() };
}

function controllableStream() {
  const buffer: any[] = [];
  let waiter: ((v: { response?: any; done?: boolean; error?: Error }) => void) | null = null;
  let ended = false;

  return {
    push(response: any) {
      if (waiter) {
        const w = waiter;
        waiter = null;
        w({ response });
      } else {
        buffer.push(response);
      }
    },
    end() {
      ended = true;
      if (waiter) {
        const w = waiter;
        waiter = null;
        w({ done: true });
      }
    },
    error(err: Error) {
      if (waiter) {
        const w = waiter;
        waiter = null;
        w({ error: err });
      }
    },
    stream: {
      async *[Symbol.asyncIterator]() {
        while (true) {
          if (buffer.length > 0) {
            yield buffer.shift()!;

            continue;
          }
          if (ended) return;
          const result = await new Promise<{ response?: any; done?: boolean; error?: Error }>(
            (r) => {
              waiter = r;
            }
          );
          if (result.error) throw result.error;
          if (result.done) return;
          if (result.response !== undefined) yield result.response;
        }
      },
    },
  };
}

function makeDeferred<T = any>() {
  let resolve!: (v: T) => void;
  let reject!: (r: any) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe('DurableListenerClient reconnection', () => {
  let grpcClient: any;
  let listener: DurableListenerClient;
  const openStreams: { end: () => void }[] = [];

  function tracked(s: ReturnType<typeof hangingStream>) {
    openStreams.push(s);
    return s;
  }

  beforeEach(() => {
    jest.clearAllMocks();
    grpcClient = { durableTask: jest.fn() };
    const factory = { create: jest.fn(() => grpcClient) };
    listener = new DurableListenerClient(mockConfig(), {} as any, factory as any);
  });

  afterEach(async () => {
    await listener.stop();
    for (const s of openStreams) s.end();
    openStreams.length = 0;
    await settle(10);
  });

  // ── reconnection on stream EOF ──

  describe('reconnects on stream EOF', () => {
    it('opens a new stream after the first stream ends', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? emptyStream() : h.stream));

      await listener.start('w1');
      await settle();

      expect(grpcClient.durableTask).toHaveBeenCalledTimes(2);
    });

    it('sleeps DEFAULT_RECONNECT_INTERVAL before reconnecting', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? emptyStream() : h.stream));

      await listener.start('w1');
      await settle();

      expect(mockedSleep).toHaveBeenCalledWith(3000);
    });
  });

  // ── reconnection on stream error ──

  describe('reconnects on stream error', () => {
    it('opens a new stream after a non-abort error', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() =>
        ++call === 1 ? errorStream(new Error('network reset')) : h.stream
      );

      await listener.start('w1');
      await settle();

      expect(grpcClient.durableTask).toHaveBeenCalledTimes(2);
    });

    it('sleeps before reconnecting on error', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() =>
        ++call === 1 ? errorStream(new Error('fail')) : h.stream
      );

      await listener.start('w1');
      await settle();

      expect(mockedSleep).toHaveBeenCalledWith(3000);
    });
  });

  // ── no reconnect when stopped ──

  describe('does not reconnect when stopped', () => {
    it('does not open a new stream after stop()', async () => {
      const h = tracked(hangingStream());
      grpcClient.durableTask.mockReturnValue(h.stream);

      await listener.start('w1');
      await listener.stop();
      await settle();

      expect(grpcClient.durableTask).toHaveBeenCalledTimes(1);
    });
  });

  // ── multiple sequential reconnects ──

  describe('multiple sequential reconnects', () => {
    it('recovers through several consecutive EOFs', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call <= 3 ? emptyStream() : h.stream));

      await listener.start('w1');
      await settle(150);

      expect(grpcClient.durableTask.mock.calls.length).toBeGreaterThanOrEqual(4);
    });

    it('recovers through several consecutive errors', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() =>
        ++call <= 3 ? errorStream(new Error(`err-${call}`)) : h.stream
      );

      await listener.start('w1');
      await settle(150);

      expect(grpcClient.durableTask.mock.calls.length).toBeGreaterThanOrEqual(4);
    });
  });

  // ── log severity escalation ──

  describe('log severity escalation', () => {
    it('is silent on the 1st EOF, warns on the 2nd, then escalates to error', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      // MAX_TRANSIENT_LISTENER_RETRIES is 3: 1st EOF silent, 2nd warn, 3rd+ error.
      grpcClient.durableTask.mockImplementation(() => (++call <= 4 ? emptyStream() : h.stream));

      await listener.start('w1');
      await settle(150);

      const { warn, error } = listener.logger as unknown as {
        warn: jest.Mock;
        error: jest.Mock;
      };
      const warnMessages = warn.mock.calls
        .map((c) => c[0])
        .filter((m) => /disconnected \(EOF\)/.test(m));
      const errorMessages = error.mock.calls
        .map((c) => c[0])
        .filter((m) => /disconnected \(EOF\)/.test(m));

      expect(warnMessages.length).toBe(1);
      expect(errorMessages.length).toBeGreaterThanOrEqual(2);
    });

    it('is silent on the 1st connection error, warns on the 2nd, then escalates to error', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      const connErr = () => Object.assign(new Error('unavailable'), { code: 14 }); // Status.UNAVAILABLE
      grpcClient.durableTask.mockImplementation(() =>
        ++call <= 4 ? errorStream(connErr()) : h.stream
      );

      await listener.start('w1');
      await settle(150);

      const { warn, error } = listener.logger as unknown as {
        warn: jest.Mock;
        error: jest.Mock;
      };
      const warnMessages = warn.mock.calls
        .map((c) => c[0])
        .filter((m) => /durable event listener/.test(m));
      const errorMessages = error.mock.calls
        .map((c) => c[0])
        .filter((m) => /durable event listener/.test(m));

      expect(warnMessages.length).toBe(1);
      expect(errorMessages.length).toBeGreaterThanOrEqual(2);
    });

    it('logs a genuine application error as error immediately, even on the first failure', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() =>
        ++call === 1 ? errorStream(new Error('boom')) : h.stream
      );

      await listener.start('w1');
      await settle();

      const { error } = listener.logger as unknown as { error: jest.Mock };
      const errorMessages = error.mock.calls
        .map((c) => c[0])
        .filter((m) => /durable event listener/.test(m));

      expect(errorMessages.length).toBe(1);
    });
  });

  // ── worker re-registration ──

  describe('worker re-registration on reconnect', () => {
    it('enqueues a registerWorker request for each connection', async () => {
      const registrations: any[] = [];
      const h = tracked(hangingStream());
      let call = 0;

      grpcClient.durableTask.mockImplementation((reqIter: AsyncIterable<any>) => {
        call++;
        (async () => {
          const iter = reqIter[Symbol.asyncIterator]();
          const first = await iter.next();
          if (!first.done) registrations.push(first.value);
        })();
        return call === 1 ? emptyStream() : h.stream;
      });

      await listener.start('w1');
      await settle(100);

      expect(registrations.length).toBeGreaterThanOrEqual(2);
      for (const reg of registrations) {
        expect(reg).toHaveProperty('registerWorker');
        expect(reg.registerWorker.workerId).toBe('w1');
      }
    });

    it('sends requests enqueued during the reconnect delay on the new stream, after registerWorker', async () => {
      const secondStreamRequests: any[] = [];
      const h = tracked(hangingStream());
      let call = 0;

      mockedSleep.mockImplementationOnce(async () => {
        (listener as any)._enqueueRequest({ evictInvocation: { durableTaskExternalId: 'task-1' } });
      });

      grpcClient.durableTask.mockImplementation((reqIter: AsyncIterable<any>) => {
        call++;
        if (call === 2) {
          (async () => {
            for await (const req of reqIter) secondStreamRequests.push(req);
          })();
        }
        return call === 1 ? emptyStream() : h.stream;
      });

      await listener.start('w1');
      await settle(100);

      expect(secondStreamRequests[0]).toHaveProperty('registerWorker');
      expect(secondStreamRequests).toContainEqual({
        evictInvocation: { durableTaskExternalId: 'task-1' },
      });
    });
  });

  // ── _failPendingAcks correctness ──

  describe('_failPendingAcks', () => {
    beforeEach(async () => {
      const h = tracked(hangingStream());
      grpcClient.durableTask.mockReturnValue(h.stream);
      await listener.start('w1');
    });

    it('rejects all pending event acks and clears the map', () => {
      const l = listener as any;
      const d = makeDeferred();
      l._pendingEventAcks.set('task:1', d);

      l._failPendingAcks(new Error('disconnected'));

      expect(l._pendingEventAcks.size).toBe(0);
      return expect(d.promise).rejects.toThrow('disconnected');
    });

    it('preserves pending callbacks (server-side state survives reconnection)', () => {
      const l = listener as any;
      const d = makeDeferred();
      // Swallow the rejection that stop() will produce in afterEach
      d.promise.catch(() => {});
      l._pendingCallbacks.set('task:1:0:1', d);

      l._failPendingAcks(new Error('disconnected'));

      expect(l._pendingCallbacks.size).toBe(1);
      expect(l._pendingCallbacks.get('task:1:0:1')).toBe(d);
    });

    it('rejects all pending eviction acks and clears the map', () => {
      const l = listener as any;
      const d = makeDeferred();
      l._pendingEvictionAcks.set('task:1', d);

      l._failPendingAcks(new Error('disconnected'));

      expect(l._pendingEvictionAcks.size).toBe(0);
      return expect(d.promise).rejects.toThrow('disconnected');
    });

    it('preserves ordered satisfied entries (server-side state survives reconnection)', () => {
      const l = listener as any;
      const queue = {
        pending: [
          {
            key: 'task:1:0:1',
            result: { durableTaskExternalId: 'task', nodeId: 1, payload: {} },
          },
        ],
        delivered: new Set(['task:1:0:1']),
      };
      l._orderedSatisfiedEntries.set('task:1', queue);

      l._failPendingAcks(new Error('disconnected'));

      expect(l._orderedSatisfiedEntries.size).toBe(1);
      expect(l._orderedSatisfiedEntries.get('task:1')).toBe(queue);
    });
  });

  // ── _failAllPending correctness (used on stop) ──

  describe('_failAllPending', () => {
    beforeEach(async () => {
      const h = tracked(hangingStream());
      grpcClient.durableTask.mockReturnValue(h.stream);
      await listener.start('w1');
    });

    it('rejects pending callbacks and clears the map', () => {
      const l = listener as any;
      const d = makeDeferred();
      l._pendingCallbacks.set('task:1:0:1', d);

      l._failAllPending(new Error('stopped'));

      expect(l._pendingCallbacks.size).toBe(0);
      return expect(d.promise).rejects.toThrow('stopped');
    });

    it('clears ordered satisfied entries', () => {
      const l = listener as any;
      l._orderedSatisfiedEntries.set('task:1', {
        pending: [
          {
            key: 'task:1:0:1',
            result: { durableTaskExternalId: 'task', nodeId: 1, payload: {} },
          },
        ],
        delivered: new Set(['task:1:0:1']),
      });

      l._failAllPending(new Error('stopped'));

      expect(l._orderedSatisfiedEntries.size).toBe(0);
    });

    it('also rejects pending event acks and eviction acks', () => {
      const l = listener as any;
      const ackD = makeDeferred();
      const evD = makeDeferred();
      l._pendingEventAcks.set('task:1', ackD);
      l._pendingEvictionAcks.set('task:1', evD);

      l._failAllPending(new Error('stopped'));

      expect(l._pendingEventAcks.size).toBe(0);
      expect(l._pendingEvictionAcks.size).toBe(0);
      return Promise.all([
        expect(ackD.promise).rejects.toThrow('stopped'),
        expect(evD.promise).rejects.toThrow('stopped'),
      ]);
    });
  });

  // ── pending state rejected on stream disconnect ──

  describe('pending state is rejected on stream disconnect', () => {
    it('rejects pending event acks when stream ends (EOF)', async () => {
      const ctrl = controllableStream();
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? ctrl.stream : h.stream));

      await listener.start('w1');
      await settle();

      const d = makeDeferred();
      (listener as any)._pendingEventAcks.set('task:1', d);

      const assertion = expect(d.promise).rejects.toThrow('durable stream disconnected');
      ctrl.end();
      await settle();
      await assertion;
    });

    it('sends no further event for an invocation whose event was never acknowledged', async () => {
      const ctrl = controllableStream();
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? ctrl.stream : h.stream));
      await listener.start('w1');
      await settle();

      const spawn = listener.sendEvent('task', 1, {
        kind: 'runChildren',
        triggerOpts: [{ name: 'child' }] as any,
      });
      const spawnAssertion = expect(spawn).rejects.toThrow('durable stream disconnected');
      ctrl.end();
      await settle();
      await spawnAssertion;

      const memo = { kind: 'memo' as const, memoKey: new Uint8Array() };
      const outcome = await Promise.race([
        listener.sendEvent('task', 1, memo).catch((e: Error) => e.message),
        settle().then(() => 'sent'),
      ]);
      expect(outcome).toContain('never acknowledged');

      const nextInvocationOutcome = await Promise.race([
        listener.sendEvent('task', 2, memo).catch((e: Error) => e.message),
        settle().then(() => 'sent'),
      ]);
      expect(nextInvocationOutcome).toBe('sent');
    });

    it('preserves pending callbacks when stream ends (EOF)', async () => {
      const ctrl = controllableStream();
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? ctrl.stream : h.stream));

      await listener.start('w1');
      await settle();

      const d = makeDeferred();
      // Swallow the rejection that stop() will produce in afterEach
      d.promise.catch(() => {});
      (listener as any)._pendingCallbacks.set('task:1:0:1', d);

      ctrl.end();
      await settle();

      expect((listener as any)._pendingCallbacks.size).toBe(1);
      expect((listener as any)._pendingCallbacks.get('task:1:0:1')).toBe(d);
    });

    it('rejects pending eviction acks when stream ends (EOF)', async () => {
      const ctrl = controllableStream();
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? ctrl.stream : h.stream));

      await listener.start('w1');
      await settle();

      const d = makeDeferred();
      (listener as any)._pendingEvictionAcks.set('task:1', d);

      const assertion = expect(d.promise).rejects.toThrow('durable stream disconnected');
      ctrl.end();
      await settle();
      await assertion;
    });

    it('rejects pending event acks when stream errors', async () => {
      const ctrl = controllableStream();
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? ctrl.stream : h.stream));

      await listener.start('w1');
      await settle();

      const d = makeDeferred();
      (listener as any)._pendingEventAcks.set('task:1', d);

      const assertion = expect(d.promise).rejects.toThrow('durable stream error');
      ctrl.error(new Error('transport failure'));
      await settle();
      await assertion;
    });
  });

  // ── satisfied entry ordering ──

  describe('satisfied entry ordering', () => {
    function entryCompleted(nodeId: number, invocationCount = 1, branchId = 0) {
      return {
        entryCompleted: {
          ref: { durableTaskExternalId: 'task', invocationCount, branchId, nodeId },
          isFailure: false,
          errorMessage: undefined,
          payload: new TextEncoder().encode(JSON.stringify({ node: nodeId })),
        },
      };
    }

    beforeEach(async () => {
      const h = tracked(hangingStream());
      grpcClient.durableTask.mockReturnValue(h.stream);
      await listener.start('w1');
    });

    it('resolves a satisfied entry that arrived before its waiter registered', async () => {
      const l = listener as any;
      l._handleResponse(entryCompleted(1));

      const result = await listener.waitForCallback('task', 1, 0, 1);

      expect(result.payload).toEqual({ node: 1 });
      expect(l._orderedSatisfiedEntries.get('task:1').pending).toHaveLength(0);
    });

    it('holds a later satisfied entry until every earlier one has been consumed', async () => {
      const l = listener as any;
      l._handleResponse(entryCompleted(1));
      l._handleResponse(entryCompleted(2));

      let secondResolved = false;
      const second = listener.waitForCallback('task', 1, 0, 2).then((r) => {
        secondResolved = true;
        return r;
      });
      await settle(10);
      expect(secondResolved).toBe(false);

      const first = await listener.waitForCallback('task', 1, 0, 1);
      expect(first.payload).toEqual({ node: 1 });
      expect((await second).payload).toEqual({ node: 2 });
    });

    it('resumes waiters in release order even when the head waiter registers last', async () => {
      const l = listener as any;
      l._handleResponse(entryCompleted(1));
      l._handleResponse(entryCompleted(2));

      const resumed: number[] = [];
      const second = listener.waitForCallback('task', 1, 0, 2).then(() => resumed.push(2));
      const first = listener.waitForCallback('task', 1, 0, 1).then(() => resumed.push(1));

      await Promise.all([first, second]);
      expect(resumed).toEqual([1, 2]);
    });

    it('resolves a re-delivered satisfied entry directly to its waiter', async () => {
      const l = listener as any;
      l._handleResponse(entryCompleted(1));
      await listener.waitForCallback('task', 1, 0, 1);

      l._handleResponse(entryCompleted(2));
      const secondWait = listener.waitForCallback('task', 1, 0, 1);
      l._handleResponse(entryCompleted(1));

      const result = await secondWait;
      expect(result.payload).toEqual({ node: 1 });
      expect(l._orderedSatisfiedEntries.get('task:1').pending).toHaveLength(1);
    });

    it('does not let a non-blocking consumer registered first stall later waiters', async () => {
      const l = listener as any;
      listener.consumeCallbackWithoutBlocking('task', 1, 0, 1);

      l._handleResponse(entryCompleted(1));
      l._handleResponse(entryCompleted(2));

      const result = await listener.waitForCallback('task', 1, 0, 2);
      expect(result.payload).toEqual({ node: 2 });
    });

    it('unblocks the queue when a non-blocking consumer registers after its satisfied entry arrived', async () => {
      const l = listener as any;
      l._handleResponse(entryCompleted(1));
      l._handleResponse(entryCompleted(2));

      const waiter = listener.waitForCallback('task', 1, 0, 2);
      listener.consumeCallbackWithoutBlocking('task', 1, 0, 1);

      const result = await waiter;
      expect(result.payload).toEqual({ node: 2 });
    });
  });

  describe('worker status', () => {
    function nextEventLoopIteration(): Promise<void> {
      return new Promise<void>((resolve) => {
        setImmediate(resolve);
      });
    }

    function takeWorkerStatusRequests(l: any): any[] {
      const statusRequests = l._requestQueue.filter((r: any) => r.workerStatus);
      l._requestQueue.length = 0;
      return statusRequests;
    }

    async function registerWaiters(taskId: string, waiterCount: number): Promise<void> {
      for (let nodeId = 0; nodeId < waiterCount; nodeId++) {
        void listener.waitForCallback(taskId, 1, 0, nodeId);
      }
      await nextEventLoopIteration();
    }

    beforeEach(async () => {
      const h = tracked(hangingStream());
      grpcClient.durableTask.mockReturnValue(h.stream);
      await listener.start('w1');
      takeWorkerStatusRequests(listener);
    });

    it('sends one request for waiters registered in the same event loop iteration', async () => {
      await registerWaiters('task-1', 500);

      const statusRequests = takeWorkerStatusRequests(listener);

      expect(statusRequests).toHaveLength(1);
      expect(statusRequests[0].workerStatus.waitingEntries).toHaveLength(500);
    });

    it('lists only the newly registered waiters on later registrations', async () => {
      await registerWaiters('task-1', 300);
      takeWorkerStatusRequests(listener);

      await registerWaiters('task-2', 50);
      const statusRequests = takeWorkerStatusRequests(listener);

      expect(statusRequests).toHaveLength(1);
      const { waitingEntries } = statusRequests[0].workerStatus;
      expect(waitingEntries).toHaveLength(50);
      expect(new Set(waitingEntries.map((e: any) => e.durableTaskExternalId))).toEqual(
        new Set(['task-2'])
      );
    });

    it('skips recently registered waiters on the periodic resend', async () => {
      const l = listener as any;
      await registerWaiters('task-1', 10);
      takeWorkerStatusRequests(l);

      l._enqueueWorkerStatusForLongPendingWaiters();
      expect(takeWorkerStatusRequests(l)).toEqual([]);

      l._waitingSince.set('task-1:1:0:3', Date.now() - 60_000);
      l._enqueueWorkerStatusForLongPendingWaiters();
      const statusRequests = takeWorkerStatusRequests(l);

      expect(statusRequests).toHaveLength(1);
      expect(statusRequests[0].workerStatus.waitingEntries).toEqual([
        { durableTaskExternalId: 'task-1', invocationCount: 1, branchId: 0, nodeId: 3 },
      ]);
    });

    it('splits a status with many waiters across requests', async () => {
      const l = listener as any;
      await registerWaiters('task-1', 25);
      takeWorkerStatusRequests(l);

      l._enqueueWorkerStatusFor([...l._pendingCallbacks.keys()], 10);

      expect(
        takeWorkerStatusRequests(l).map((r: any) => r.workerStatus.waitingEntries.length)
      ).toEqual([10, 10, 5]);
    });
  });

  describe('run children', () => {
    beforeEach(async () => {
      const h = tracked(hangingStream());
      grpcClient.durableTask.mockReturnValue(h.stream);
      await listener.start('w1');
    });

    it('sends children in requests of at most 100 and merges the acks in order', async () => {
      const l = listener as any;
      const triggerOpts = Array.from({ length: 250 }, (_, i) => ({ name: `child-${i}` }));

      const ackPromise = listener.sendEvent('task', 1, {
        kind: 'runChildren',
        triggerOpts: triggerOpts as any,
      });

      const requestSizes: number[] = [];
      let nextNodeId = 0;
      for (let requestIndex = 0; requestIndex < 3; requestIndex++) {
        const request = l._requestQueue.find((r: any) => r.triggerRuns);
        l._requestQueue.length = 0;
        requestSizes.push(request.triggerRuns.triggerOpts.length);

        l._handleResponse({
          triggerRunsAck: {
            durableTaskExternalId: 'task',
            invocationCount: 1,
            runEntries: request.triggerRuns.triggerOpts.map((opt: any) => ({
              nodeId: nextNodeId++,
              branchId: 0,
              workflowRunExternalId: opt.name,
            })),
          },
        });
        await settle(0);
      }

      const ack = await ackPromise;

      expect(requestSizes).toEqual([100, 100, 50]);
      expect(ack.runEntries.map((e) => e.nodeId)).toEqual(triggerOpts.map((_, i) => i));
      expect(ack.runEntries.map((e) => e.workflowRunExternalId)).toEqual(
        triggerOpts.map((opt) => opt.name)
      );
    });
  });

  // ── listener remains operational after reconnect ──

  describe('listener state after reconnect', () => {
    it('is still running after reconnect', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? emptyStream() : h.stream));

      await listener.start('w1');
      await settle();

      expect((listener as any)._running).toBe(true);
    });

    it('creates a fresh AbortController for the new stream', async () => {
      const h = tracked(hangingStream());
      let call = 0;
      grpcClient.durableTask.mockImplementation(() => (++call === 1 ? emptyStream() : h.stream));

      await listener.start('w1');
      await settle();

      const abort = (listener as any)._receiveAbort as AbortController;
      expect(abort).toBeDefined();
      expect(abort.signal.aborted).toBe(false);
    });
  });
});
