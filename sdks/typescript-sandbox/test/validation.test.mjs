import assert from 'node:assert/strict';
import { once } from 'node:events';
import * as fs from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { test } from 'node:test';
import { ZodError } from 'zod';
import { Sandbox, Files, FilesystemError } from '../dist/index.js';

const offline = {
  config: {},
  workflows: {
    list: async () => {
      throw new Error('network reached');
    },
  },
};

async function rejectsZod(promise, pattern) {
  await assert.rejects(promise, (e) => e instanceof ZodError && pattern.test(e.message));
}

test('sandbox options are validated before any network call', async () => {
  await rejectsZod(Sandbox.create(offline, { resources: { memory: '1073741824' } }), /512Mi/);
  await rejectsZod(Sandbox.create(offline, { resources: {} }), /at least one/);
  await rejectsZod(Sandbox.create(offline, { resources: { vcpu: 1.5 } }), /vcpu/);
  await rejectsZod(Sandbox.create(offline, { egress: { allow: [] } }), /allow-all/);
  await rejectsZod(Sandbox.create(offline, { egress: { allow: ['https://x.com'] } }), /domain/);
  await rejectsZod(
    Sandbox.create(offline, { egress: { allow: ['a.com'], deny: ['b.com'] } }),
    /expected/
  );
  await rejectsZod(Sandbox.create(offline, { egress: 'open' }), /expected/);
  await rejectsZod(Sandbox.create(offline, { id: 'Bad_ID' }), /lowercase/);
  await rejectsZod(Sandbox.create(offline, { idleTimeout: 5 }), /Unrecognized key/);
  await rejectsZod(Sandbox.create(offline, { inheritParentMetadata: true }), /needs from/);
  await rejectsZod(Sandbox.connect(offline, ''), /Too small/);
  await rejectsZod(Sandbox.delete(offline, { metadata: {} }), /sandboxId or a metadata/);
});

test('file operations validate input and parse provider output', async () => {
  let sent;
  const files = new Files(async (fn, input) => {
    sent = { fn, input };
    return {
      entry: {
        name: 'a',
        path: 'a',
        type: 'file',
        size: 1,
        mode: 420,
        permissions: '-rw-r--r--',
        modifiedTime: '2026-11-11T00:00:00Z',
      },
    };
  });
  await rejectsZod(files.download('http://example.com/x', 'a'), /https/);
  await rejectsZod(files.read(''), /Too small/);
  await rejectsZod(files.list('.', { depth: 0 }), /depth/);
  await rejectsZod(files.writeFiles([{ path: 'a', data: 42 }]), /data/);

  const info = await files.getInfo('a');
  assert.ok(info.modifiedTime instanceof Date);

  await files.download('https://example.com/x', 'a', { timeoutMs: 5 });
  assert.equal(sent.fn, '$fs.download');
  assert.deepEqual(sent.input, { url: 'https://example.com/x', path: 'a', timeoutMs: 5 });

  const noEntry = new Files(async () => ({}));
  await rejectsZod(noEntry.rename('a', 'b'), /entry/);
  assert.equal(await noEntry.exists('a'), false);

  const failing = new Files(async () => ({ error: { code: 'not_found', message: 'nope' } }));
  const isNotFound = (e) => e instanceof FilesystemError && e.code === 'not_found';
  await assert.rejects(failing.exists('a'), isNotFound);
  await assert.rejects(failing.rename('a', 'b'), isNotFound);
});

const large = new Uint8Array((2 << 20) + 1).fill(7);
const isInvalidUrl = (e) => e instanceof FilesystemError && e.code === 'invalid_url';

/** Files whose provider answers each call with the next output, and the names of the calls made. */
function scripted(...outputs) {
  const calls = [];
  const files = new Files(async (fn) => {
    calls.push(fn);
    return outputs.shift() ?? {};
  });
  return { files, calls };
}

async function startStore(t) {
  const seen = [];
  const server = createServer(async (req, res) => {
    let length = 0;
    for await (const chunk of req) length += chunk.length;
    seen.push(`${req.method} ${req.url} ${length}`);
    res.writeHead(req.url === '/expired' ? 403 : 200).end('staged');
  });
  await once(server.listen(0, '127.0.0.1'), 'listening');
  t.after(() => server.close());
  return { origin: `http://127.0.0.1:${server.address().port}`, seen };
}

test('staging URLs must be http or https', async (t) => {
  const dir = await fs.mkdtemp(join(tmpdir(), 'hatchet-sandbox-'));
  t.after(() => fs.rm(dir, { recursive: true }));
  const local = join(dir, 'local.txt');
  await fs.writeFile(local, 'local');
  const { href } = pathToFileURL(local);
  const { origin } = await startStore(t);
  const expired = `${origin}/expired`;

  for (const url of [href, 'data:text/plain,a']) {
    // A refused URL ends the call: the valid URL a renewal would return is never asked for.
    const read = scripted({ url, stagedKey: 'k' }, { getUrl: `${origin}/file` });
    await assert.rejects(read.files.read('a'), isInvalidUrl);
    assert.deepEqual(read.calls, ['$fs.read']);
    const write = scripted({ putUrl: url, stagedKey: 'k' }, { putUrl: `${origin}/file` });
    await assert.rejects(write.files.write('a', large), isInvalidUrl);
    assert.deepEqual(write.calls, ['$fs.presign']);

    const renewedRead = scripted({ url: expired, stagedKey: 'k' }, { getUrl: url });
    await assert.rejects(renewedRead.files.read('a'), isInvalidUrl);
    const renewedWrite = scripted({ putUrl: expired, stagedKey: 'k' }, { putUrl: url });
    await assert.rejects(renewedWrite.files.write('a', large), isInvalidUrl);
  }
  assert.equal(await fs.readFile(local, 'utf8'), 'local');
});

test('staged files travel over http and an expired URL is renewed once', async (t) => {
  const { origin, seen } = await startStore(t);
  const file = `${origin.replace('http:', 'HTTP:')}/file`;
  const expired = `${origin}/expired`;

  const read = scripted({ url: expired, stagedKey: 'k' }, { getUrl: file });
  assert.equal(await read.files.read('a'), 'staged');
  assert.deepEqual(read.calls, ['$fs.read', '$fs.presign']);

  const write = scripted({ putUrl: expired, stagedKey: 'k' }, { putUrl: file, stagedKey: 'k2' });
  await write.files.writeFiles([{ path: 'a', data: large }]);
  assert.deepEqual(write.calls, ['$fs.presign', '$fs.presign', '$fs.write']);
  assert.deepEqual(seen, [
    'GET /expired 0',
    'GET /file 0',
    `PUT /expired ${large.length}`,
    `PUT /file ${large.length}`,
  ]);
});
