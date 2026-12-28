'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const http = require('node:http');

const feeder = require('./feeder.cjs');

test('isValidToken validates ASCII bounds and 128 KiB cap', () => {
  assert.equal(feeder.isValidToken('v3:abc#0#def'), true);
  assert.equal(feeder.isValidToken(''), false);
  assert.equal(feeder.isValidToken('has space'), false);
  assert.equal(feeder.isValidToken('has\nnewline'), false);
  assert.equal(feeder.isValidToken('a'.repeat(131072)), true);
  assert.equal(feeder.isValidToken('a'.repeat(131073)), false);
});

test('validateSdkVariant rejects domestic/overseas mismatch unless overridden', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'wb-feeder-test-'));
  try {
    const entry = path.join(dir, 'index.cjs');
    fs.writeFileSync(entry, '');
    fs.writeFileSync(path.join(dir, 'turing-sdk-variant.json'), JSON.stringify({ variant: 'overseas' }));

    assert.throws(() => feeder.validateSdkVariant(entry, 109144, false), /variant mismatch/);
    assert.equal(feeder.validateSdkVariant(entry, 400111, false), 'overseas');
    assert.equal(feeder.validateSdkVariant(entry, 109144, true), 'overseas');
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('discoverCNAccounts and pushTokenToGateway interact cleanly with panel API', async () => {
  const received = [];
  const srv = http.createServer((req, res) => {
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', () => {
      const body = Buffer.concat(chunks).toString('utf8');
      received.push({ method: req.method, url: req.url, auth: req.headers.authorization, body });
      res.setHeader('Content-Type', 'application/json');
      if (req.method === 'GET' && req.url === '/panel/api/overview') {
        res.end(JSON.stringify({
          accounts: [
            { uid: 'cn-active-1', realm: 'cn', disabled: false },
            { uid: 'cn-disabled-2', realm: 'cn', disabled: true },
            { uid: 'intl-active-3', realm: 'global', disabled: false },
            { uid: '../bad-uid', realm: 'cn', disabled: false },
          ],
        }));
        return;
      }
      if (req.method === 'PUT' && req.url.includes('/device_token')) {
        res.end(JSON.stringify({ ok: true }));
        return;
      }
      res.statusCode = 404;
      res.end('{}');
    });
  });

  await new Promise((resolve) => srv.listen(0, '127.0.0.1', resolve));
  const { port } = srv.address();
  const base = `http://127.0.0.1:${port}`;
  try {
    const uids = await feeder.discoverCNAccounts(base, '', false);
    assert.deepEqual(uids, ['cn-active-1']);

    await feeder.pushTokenToGateway(base, '', 'cn-active-1', 'v3:unit-test-token', 900);
    await feeder.pushTokenToGateway(base, 'secret-key', '', 'v3:login-default-token', 900);

    assert.equal(received.length, 3);
    assert.equal(received[1].url, '/panel/api/accounts/cn-active-1/device_token');
    assert.equal(received[1].auth, 'Bearer local-feeder');
    assert.deepEqual(JSON.parse(received[1].body), { token: 'v3:unit-test-token', ttl_seconds: 900 });

    assert.equal(received[2].url, '/panel/api/device_token');
    assert.equal(received[2].auth, 'Bearer secret-key');
  } finally {
    await new Promise((resolve) => srv.close(resolve));
  }
});

test('writeFileAtomic writes token cleanly with trailing newline', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'wb-feeder-out-'));
  try {
    const target = path.join(dir, 'sub', 'uid1.txt');
    feeder.writeFileAtomic(target, 'v3:atomic-ok');
    assert.equal(fs.readFileSync(target, 'utf8'), 'v3:atomic-ok\n');
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
