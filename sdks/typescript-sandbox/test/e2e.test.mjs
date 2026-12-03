import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { after, test } from 'node:test';
import { HatchetClient } from '@hatchet-dev/typescript-sdk/v1';
import '../dist/index.js';

const provider = process.env.SANDBOX_PROVIDER;
const template = process.env.SANDBOX_TEMPLATE;
const live = Boolean(process.env.HATCHET_CLIENT_TOKEN && provider);
const opts = { skip: live ? false : 'set HATCHET_CLIENT_TOKEN and SANDBOX_PROVIDER' };

const hatchet = live ? HatchetClient.init() : undefined;
const session = `e2e-${randomUUID().slice(0, 8)}`;
const tags = { suite: 'sandbox-e2e', session };
const log = (...parts) => console.log('   ', provider, ...parts);

after(async () => {
  if (!live) return;
  log('cleanup deleted', await hatchet.sandbox.delete({ metadata: tags }));
});

test('create, exec, files, kill, connect, fork, list, delete', opts, async () => {
  const sandbox = await hatchet.sandbox.create({
    provider,
    template,
    metadata: { ...tags, role: 'parent' },
  });
  log('created', sandbox.sandboxId, 'metadata', sandbox.metadata);
  assert.equal(sandbox.metadata['hatchet.sandbox.provider'], provider);
  assert.equal(sandbox.metadata.role, 'parent');

  const ran = await sandbox.exec('echo out; echo err >&2; exit 3');
  log('exec', ran);
  assert.equal(ran.stdout.trim(), 'out');
  assert.equal(ran.stderr.trim(), 'err');
  assert.equal(ran.exitCode, 3);

  const slow = await sandbox.exec('sleep 20; echo late', { timeoutMs: 2000 });
  log('timeout exit', slow.exitCode, 'stderr', slow.stderr.trim());
  assert.notEqual(slow.exitCode, 0);
  assert.ok(!slow.stdout.includes('late'));

  await sandbox.files.write('a.txt', 'alpha');
  await sandbox.files.write([
    { path: 'nested/deep/b.txt', data: 'bravo' },
    { path: 'nested/c.bin', data: new Uint8Array([0, 1, 2, 255]) },
  ]);
  assert.equal(await sandbox.files.read('a.txt'), 'alpha');
  assert.equal(await sandbox.files.read('nested/deep/b.txt'), 'bravo');
  assert.deepEqual(
    [...(await sandbox.files.read('nested/c.bin', { format: 'bytes' }))],
    [0, 1, 2, 255]
  );

  const entries = await sandbox.files.list('nested', { depth: 2 });
  log(
    'list nested',
    entries.map((e) => `${e.type}:${e.path}`)
  );
  assert.deepEqual(entries.map((e) => e.path).sort(), [
    'nested/c.bin',
    'nested/deep',
    'nested/deep/b.txt',
  ]);
  const info = await sandbox.files.getInfo('a.txt');
  log('getInfo', info);
  assert.equal(info.type, 'file');
  assert.equal(info.size, 5);
  assert.equal(await sandbox.files.exists('a.txt'), true);
  assert.equal(await sandbox.files.exists('missing.txt'), false);

  await sandbox.files.makeDir('made/dir');
  assert.equal((await sandbox.files.getInfo('made/dir')).type, 'dir');
  await sandbox.files.rename('a.txt', 'made/dir/a.txt');
  await sandbox.files.copy('made/dir/a.txt', 'a-copy.txt');
  assert.equal(await sandbox.files.exists('a.txt'), false);
  assert.equal(await sandbox.files.read('a-copy.txt'), 'alpha');
  await sandbox.files.remove('a-copy.txt');
  assert.equal(await sandbox.files.exists('a-copy.txt'), false);
  assert.equal((await sandbox.exec('cat made/dir/a.txt')).stdout, 'alpha');

  await sandbox.kill();
  const [killed] = await hatchet.sandbox.list({ sandboxId: sandbox.sandboxId });
  log('after kill live', killed.live, 'snapshot', killed.latestSnapshot);
  assert.ok(killed.latestSnapshot);

  const back = await hatchet.sandbox.connect(sandbox.sandboxId);
  log('connected metadata', back.metadata);
  assert.equal((await back.exec('cat made/dir/a.txt')).stdout, 'alpha');
  assert.equal(back.metadata.role, 'parent');

  const fork = await hatchet.sandbox.create({
    provider,
    from: killed.latestSnapshot,
    inheritParentMetadata: true,
    metadata: { role: 'fork' },
  });
  log('fork', fork.sandboxId, 'metadata', fork.metadata);
  assert.equal((await fork.exec('cat made/dir/a.txt')).stdout, 'alpha');
  await fork.exec('echo forked > only-here.txt');
  assert.equal(await back.files.exists('only-here.txt'), false);

  const found = await hatchet.sandbox.list({ metadata: tags });
  log(
    'list by tags',
    found.map((s) => `${s.sandboxId}:${s.metadata?.role}:${s.live}`)
  );
  assert.deepEqual(found.map((s) => s.metadata?.role).sort(), ['fork', 'parent']);

  const deleted = await hatchet.sandbox.delete({ metadata: { ...tags, role: 'fork' } });
  log('deleted by tag', deleted);
  assert.deepEqual(deleted, [fork.sandboxId]);
  assert.deepEqual(await hatchet.sandbox.list({ sandboxId: fork.sandboxId }), []);

  await back.delete();
  assert.deepEqual(await hatchet.sandbox.list({ sandboxId: sandbox.sandboxId }), []);
  assert.deepEqual(await hatchet.sandbox.delete({ sandboxId: sandbox.sandboxId }), []);
});

test('egress', opts, async (t) => {
  const kind = (process.env.SANDBOX_PROVIDER_KIND ?? provider).toUpperCase();
  const can = {
    domains: kind !== 'FREESTYLE',
    mixedAllow: kind !== 'DAYTONA' && kind !== 'FREESTYLE',
    denyList: ['ARCHIL', 'E2B', 'VERCEL'].includes(kind),
    denyDomains: kind === 'ARCHIL',
  };
  log('egress capabilities for', kind, can);

  const reach = async (sb, url) => {
    const r = await sb.exec(`curl -sSk -m 10 -o /dev/null ${url}`, { timeoutMs: 30000 });
    log(
      '   ',
      sb.metadata.role,
      url,
      r.exitCode === 0 ? 'reachable' : `blocked (${r.stderr.trim()})`
    );
    return r.exitCode === 0;
  };
  const make = (role, extra) =>
    hatchet.sandbox.create({ provider, template, metadata: { ...tags, role }, ...extra });
  const rejected = async (role, extra, pattern) => {
    await assert.rejects(make(role, extra), (e) => {
      log('   ', role, 'rejected:', e.message);
      assert.ok(e instanceof Error, 'rejection is an Error');
      assert.match(e.message, /could not apply egress \(/);
      assert.match(e.message, new RegExp(provider));
      assert.match(e.message, pattern);
      return true;
    });
  };
  const using = async (role, extra, body) => {
    const sb = await make(role, extra);
    try {
      await body(sb);
    } finally {
      await sb.delete();
    }
  };

  const curl = await make('probe', {});
  const hasCurl = (await curl.exec('command -v curl')).exitCode === 0;
  if (!hasCurl) {
    await curl.delete();
    return t.skip('template has no curl');
  }
  log('   provider default without egress:', await reach(curl, 'https://example.com'));
  await curl.delete();

  await t.test(
    'deny-all blocks https, http and dns, survives kill and connect, forks choose their own',
    async () => {
      const closed = await make('closed', { egress: 'deny-all' });
      try {
        assert.equal((await closed.exec('echo alive')).stdout.trim(), 'alive');
        assert.equal(await reach(closed, 'https://example.com'), false);
        assert.equal(await reach(closed, 'http://example.com'), false);
        assert.equal(await reach(closed, 'https://1.1.1.1'), false);
        await closed.kill();
        const [row] = await hatchet.sandbox.list({ sandboxId: closed.sandboxId });
        assert.ok(row.latestSnapshot);
        const restored = await hatchet.sandbox.connect(closed.sandboxId);
        assert.equal(await reach(restored, 'https://example.com'), false);
        assert.equal(await reach(restored, 'https://1.1.1.1'), false);
        await using(
          'fork-open',
          { from: row.latestSnapshot, egress: 'allow-all' },
          async (fork) => {
            assert.equal(await reach(fork, 'https://example.com'), true);
          }
        );
        await using(
          'fork-closed',
          { from: row.latestSnapshot, egress: 'deny-all' },
          async (fork) => {
            assert.equal(await reach(fork, 'https://example.com'), false);
          }
        );
      } finally {
        await closed.delete();
      }
    }
  );

  await t.test('allow-all opens https and http', async () => {
    await using('open', { egress: 'allow-all' }, async (sb) => {
      assert.equal(await reach(sb, 'https://example.com'), true);
      assert.equal(await reach(sb, 'http://example.com'), true);
      assert.equal(await reach(sb, 'https://1.1.1.1'), true);
    });
  });

  await t.test('allow list with a domain', async () => {
    if (!can.domains)
      return rejected('allow-domain', { egress: { allow: ['example.com'] } }, /not domains/);
    await using('allow-domain', { egress: { allow: ['example.com'] } }, async (sb) => {
      assert.equal(await reach(sb, 'https://example.com'), true);
      assert.equal(await reach(sb, 'https://hatchet.run'), false);
      assert.equal(await reach(sb, 'https://1.1.1.1'), false);
      log('    plain http to the allowed domain:', await reach(sb, 'http://example.com'));
    });
  });

  await t.test('allow list with a wildcard domain', async () => {
    if (!can.domains)
      return rejected('allow-wildcard', { egress: { allow: ['*.github.com'] } }, /not domains/);
    await using('allow-wildcard', { egress: { allow: ['*.github.com'] } }, async (sb) => {
      assert.equal(await reach(sb, 'https://api.github.com'), true);
      assert.equal(await reach(sb, 'https://example.com'), false);
      log('    apex of the wildcard:', await reach(sb, 'https://github.com'));
    });
  });

  await t.test('allow list with a cidr and a bare ip', async () => {
    await using('allow-cidr', { egress: { allow: ['1.1.1.0/24'] } }, async (sb) => {
      assert.equal(await reach(sb, 'https://1.1.1.1'), true);
      assert.equal(await reach(sb, 'https://9.9.9.9'), false);
    });
    await using('allow-ip', { egress: { allow: ['9.9.9.9'] } }, async (sb) => {
      assert.equal(await reach(sb, 'https://9.9.9.9'), true);
      assert.equal(await reach(sb, 'https://1.1.1.1'), false);
    });
  });

  await t.test('allow list mixing a cidr and a domain', async () => {
    const egress = { allow: ['1.1.1.1', 'example.com'] };
    if (!can.domains) return rejected('allow-mixed', { egress }, /not domains/);
    if (!can.mixedAllow) return rejected('allow-mixed', { egress }, /not both/);
    await using('allow-mixed', { egress }, async (sb) => {
      assert.equal(await reach(sb, 'https://1.1.1.1'), true);
      assert.equal(await reach(sb, 'https://example.com'), true);
      assert.equal(await reach(sb, 'https://9.9.9.9'), false);
    });
  });

  await t.test('deny list with an ip', async () => {
    const egress = { deny: ['1.1.1.1'] };
    if (!can.denyList) return rejected('deny-ip', { egress }, /no deny list|only have allow rules/);
    await using('deny-ip', { egress }, async (sb) => {
      assert.equal(await reach(sb, 'https://example.com'), true);
      assert.equal(await reach(sb, 'https://9.9.9.9'), true);
      assert.equal(await reach(sb, 'https://1.1.1.1'), false);
    });
  });

  await t.test('deny list with a domain', async () => {
    const egress = { deny: ['example.com'] };
    if (!can.denyList)
      return rejected('deny-domain', { egress }, /no deny list|only have allow rules/);
    if (!can.denyDomains) return rejected('deny-domain', { egress }, /IPs and CIDRs only/);
    await using('deny-domain', { egress }, async (sb) => {
      assert.equal(await reach(sb, 'https://example.com'), false);
      assert.equal(await reach(sb, 'https://hatchet.run'), true);
    });
  });

  await t.test('egress together with resources', async () => {
    let sb;
    try {
      sb = await make('sized-closed', { egress: 'deny-all', resources: { vcpu: 1 } });
    } catch (e) {
      assert.match(e.message, /could not apply resources/);
      return log('    resources not supported here:', e.message);
    }
    try {
      assert.equal((await sb.exec('nproc')).stdout.trim(), '1');
      assert.equal(await reach(sb, 'https://example.com'), false);
    } finally {
      await sb.delete();
    }
  });
});

test('resources: one vcpu is honoured', opts, async (t) => {
  let small;
  try {
    small = await hatchet.sandbox.create({
      provider,
      template,
      metadata: { ...tags, role: 'small' },
      resources: { vcpu: 1 },
    });
  } catch (e) {
    assert.match(e.message, /could not apply resources/);
    return t.skip(e.message);
  }
  const nproc = await small.exec('nproc');
  log('nproc', nproc.stdout.trim());
  assert.equal(nproc.stdout.trim(), '1');
  await small.delete();
});
