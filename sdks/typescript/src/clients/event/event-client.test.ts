import { DEFAULT_LOGGER } from '@clients/hatchet-client/hatchet-logger';
import { HatchetClient } from '@hatchet/v1';
import { Status } from 'nice-grpc';
import { BulkPutLogRequest, PutLogRequest } from '@hatchet/protoc/events/events';
import { EventClient } from './event-client';
import { mockChannel, mockFactory, mockTransport } from '../../legacy/legacy-client.test';

let client: EventClient;

describe('EventClient', () => {
  it('should create a client', () => {
    const x = new EventClient(
      {
        token:
          'eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJncnBjX2Jyb2FkY2FzdF9hZGRyZXNzIjoiMTI3LjAuMC4xOjgwODAiLCJzZXJ2ZXJfdXJsIjoiaHR0cDovL2xvY2FsaG9zdDo4MDgwIiwic3ViIjoiNzA3ZDA4NTUtODBhYi00ZTFmLWExNTYtZjFjNDU0NmNiZjUyIn0K.abcdef',
        host_port: 'HOST_PORT',
        tls_config: {
          cert_file: 'TLS_CERT_FILE',
          key_file: 'TLS_KEY_FILE',
          ca_file: 'TLS_ROOT_CA_FILE',
          server_name: 'TLS_SERVER_NAME',
        },
        api_url: 'API_URL',
        tenant_id: 'tenantId',
        logger: DEFAULT_LOGGER,
      },
      mockChannel,
      mockFactory,
      new HatchetClient().api,
      mockTransport
    );

    expect(x).toBeDefined();
  });

  beforeEach(() => {
    client = new EventClient(
      {
        token:
          'eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJncnBjX2Jyb2FkY2FzdF9hZGRyZXNzIjoiMTI3LjAuMC4xOjgwODAiLCJzZXJ2ZXJfdXJsIjoiaHR0cDovL2xvY2FsaG9zdDo4MDgwIiwic3ViIjoiNzA3ZDA4NTUtODBhYi00ZTFmLWExNTYtZjFjNDU0NmNiZjUyIn0K.abcdef',
        host_port: 'HOST_PORT',
        tls_config: {
          cert_file: 'TLS_CERT_FILE',
          key_file: 'TLS_KEY_FILE',
          ca_file: 'TLS_ROOT_CA_FILE',
          server_name: 'TLS_SERVER_NAME',
        },
        api_url: 'API_URL',
        tenant_id: 'tenantId',
        logger: DEFAULT_LOGGER,
      },
      mockChannel,
      mockFactory,
      new HatchetClient().api,
      mockTransport
    );
  });

  it('should push events', async () => {
    const clientSpy = jest.spyOn(client.client, 'push').mockResolvedValue({
      tenantId: 'x',
      eventId: 'y',
      key: 'z',
      eventTimestamp: new Date(),
      payload: 'string',
    });

    await client.push('type', { foo: 'bar' });

    expect(clientSpy).toHaveBeenCalledWith({
      key: 'type',
      payload: '{"foo":"bar"}',
      eventTimestamp: expect.any(Date),
    });
  });

  it('should throw an error when push fails', async () => {
    const clientSpy = jest.spyOn(client.client, 'push');
    clientSpy.mockImplementation(() => {
      throw new Error('foo');
    });

    jest.spyOn(client, 'retrier').mockImplementation((fn) => fn());

    await expect(client.push('type', { foo: 'bar' })).rejects.toThrow('foo');
  });

  it('should bulk push events', async () => {
    // Mock the bulkPush method
    const clientSpy = jest.spyOn(client.client, 'bulkPush').mockResolvedValue({
      events: [
        {
          tenantId: 'tenantId',
          eventId: 'y1',
          key: 'z1',
          eventTimestamp: new Date(),
          payload: 'string1',
        },
        {
          tenantId: 'tenantId',
          eventId: 'y2',
          key: 'z2',
          eventTimestamp: new Date(),
          payload: 'string2',
        },
      ],
    });

    // Call bulkPush with an array of events
    const events = [
      { payload: { foo: 'bar1' }, additionalMetadata: { user_id: 'user1' } },
      { payload: { foo: 'bar2' }, additionalMetadata: { user_id: 'user2' } },
    ];
    await client.bulkPush('type', events);

    // Verify the bulkPush method was called with the correct parameters
    expect(clientSpy).toHaveBeenCalledWith({
      events: [
        {
          key: 'type',
          payload: '{"foo":"bar1"}',
          eventTimestamp: expect.any(Date),
          additionalMetadata: '{"user_id":"user1"}',
        },
        {
          key: 'type',
          payload: '{"foo":"bar2"}',
          eventTimestamp: expect.any(Date),
          additionalMetadata: '{"user_id":"user2"}',
        },
      ],
    });
  });

  it('should apply options.priority and options.scope as defaults in bulkPush', async () => {
    const clientSpy = jest.spyOn(client.client, 'bulkPush').mockResolvedValue({
      events: [],
    });

    const events = [
      { payload: { foo: 'bar1' } },
      { payload: { foo: 'bar2' }, priority: 7, scope: 'per-event-scope' },
    ];

    await client.bulkPush('type', events, { priority: 3, scope: 'shared-scope' });

    expect(clientSpy).toHaveBeenCalledWith({
      events: [
        {
          key: 'type',
          payload: '{"foo":"bar1"}',
          eventTimestamp: expect.any(Date),
          priority: 3,
          scope: 'shared-scope',
        },
        {
          key: 'type',
          payload: '{"foo":"bar2"}',
          eventTimestamp: expect.any(Date),
          priority: 7,
          scope: 'per-event-scope',
        },
      ],
    });
  });

  it('should throw an error when bulkPush fails', async () => {
    // Mock the bulkPush method to throw an error
    const clientSpy = jest.spyOn(client.client, 'bulkPush');
    clientSpy.mockImplementation(() => {
      throw new Error('bulk error');
    });

    jest.spyOn(client, 'retrier').mockImplementation((fn) => fn());

    const events = [
      { payload: { foo: 'bar1' }, additionalMetadata: { user_id: 'user1' } },
      { payload: { foo: 'bar2' }, additionalMetadata: { user_id: 'user2' } },
    ];

    // Test that an error is thrown when bulkPush fails
    await expect(client.bulkPush('type', events)).rejects.toThrow('bulk error');
  });

  describe('putLog', () => {
    function gate() {
      let release = () => {};
      const promise = new Promise<void>((resolve) => {
        release = resolve;
      });
      return { promise, release: () => release() };
    }

    function grpcError(code: Status) {
      return Object.assign(new Error(`grpc ${code}`), { code });
    }

    // the first BulkPutLog waits for the gate, so the lines logged meanwhile queue up behind it
    function holdFirstBatch() {
      const inFlight = gate();
      const batches: BulkPutLogRequest[] = [];
      const bulkPutLog = jest.spyOn(client.client, 'bulkPutLog').mockImplementation(async (req) => {
        batches.push(BulkPutLogRequest.fromPartial(req));
        if (batches.length === 1) {
          await inFlight.promise;
        }
        return { rejectedCount: 0, rejectedReason: '' };
      });
      return { batches, bulkPutLog, release: inFlight.release };
    }

    it('returns before the line is sent and batches the lines logged meanwhile', async () => {
      const { batches, release } = holdFirstBatch();

      for (let i = 0; i < 251; i += 1) {
        await client.putLog('run', `line ${i}`, undefined, 2, { i });
      }
      release();
      await client.flushLogs();

      expect(batches.map((b) => b.logs.length)).toEqual([1, 100, 100, 50]);
      expect(batches.flatMap((b) => b.logs.map((l) => l.message))).toEqual(
        Array.from({ length: 251 }, (_, i) => `line ${i}`)
      );
      expect(batches[0].logs[0]).toEqual({
        taskRunExternalId: 'run',
        createdAt: expect.any(Date),
        message: 'line 0',
        level: 'INFO',
        taskRetryCount: 2,
        metadata: '{"i":0}',
      });
    });

    it('keeps a batch under the byte budget, sending a larger line on its own', async () => {
      const { batches, release } = holdFirstBatch();
      const large = { blob: 'x'.repeat(1024 * 1024) };

      await client.putLog('run', 'first');
      await client.putLog('run', 'a', undefined, undefined, large);
      await client.putLog('run', 'b', undefined, undefined, large);
      await client.putLog('run', 'c', undefined, undefined, { blob: 'x'.repeat(4 * 1024 * 1024) });
      await client.putLog('run', 'd', undefined, undefined, large);
      release();
      await client.flushLogs();

      expect(batches.map((b) => b.logs.map((l) => l.message))).toEqual([
        ['first'],
        ['a', 'b'],
        ['c'],
        ['d'],
      ]);
    });

    it('drops lines once the queue is full', async () => {
      const { batches, release } = holdFirstBatch();
      const warn = jest.spyOn(client.logger, 'warn').mockImplementation(() => {});

      for (let i = 0; i < 1_000 + 6; i += 1) {
        await client.putLog('run', `line ${i}`);
      }
      release();
      await client.flushLogs();

      expect(batches.reduce((n, b) => n + b.logs.length, 0)).toEqual(1_000 + 1);
      expect(warn).toHaveBeenCalledWith('log queue is full, dropping log message');
    });

    it('skips a line that is too long', async () => {
      const bulkPutLog = jest.spyOn(client.client, 'bulkPutLog');

      await client.putLog('run', 'x'.repeat(1_001));
      await client.flushLogs();

      expect(bulkPutLog).not.toHaveBeenCalled();
    });

    it('sends one line at a time to an engine without BulkPutLog', async () => {
      const bulkPutLog = jest
        .spyOn(client.client, 'bulkPutLog')
        .mockRejectedValue(grpcError(Status.UNIMPLEMENTED));
      const sent: PutLogRequest[] = [];
      jest.spyOn(client.client, 'putLog').mockImplementation(async (req) => {
        sent.push(PutLogRequest.fromPartial(req));
        return {};
      });

      await client.putLog('run', 'a');
      await client.putLog('run', 'b');
      await client.flushLogs();
      await client.putLog('run', 'c');
      await client.flushLogs();

      expect(bulkPutLog).toHaveBeenCalledTimes(1);
      expect(sent.map((l) => l.message)).toEqual(['a', 'b', 'c']);
    });

    it('does not fall back to PutLog when BulkPutLog fails otherwise', async () => {
      jest.spyOn(client.client, 'bulkPutLog').mockRejectedValue(grpcError(Status.UNAVAILABLE));
      const putLog = jest.spyOn(client.client, 'putLog');
      const warn = jest.spyOn(client.logger, 'warn').mockImplementation(() => {});

      await client.putLog('run', 'a');
      await client.flushLogs();

      expect(putLog).not.toHaveBeenCalled();
      expect(warn).toHaveBeenCalledWith(expect.stringContaining('Could not put logs'));
    });

    it('warns when the engine rejects lines', async () => {
      jest
        .spyOn(client.client, 'bulkPutLog')
        .mockResolvedValue({ rejectedCount: 1, rejectedReason: 'logs[0]: task run not found' });
      const warn = jest.spyOn(client.logger, 'warn').mockImplementation(() => {});

      await client.putLog('run', 'a');
      await client.flushLogs();

      expect(warn).toHaveBeenCalledWith(
        'Hatchet rejected 1 of 1 log lines: logs[0]: task run not found'
      );
    });

    it('stops waiting for a flush after the timeout', async () => {
      const { release } = holdFirstBatch();

      await client.putLog('run', 'a');
      await client.flushLogs(10);

      release();
      await client.flushLogs();
    });
  });
});
