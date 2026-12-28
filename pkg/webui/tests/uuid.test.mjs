import test from 'node:test';
import assert from 'node:assert/strict';
import {webcrypto} from 'node:crypto';
import {API, randomID} from '../static/js/core.js';

const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

test('ID generation uses native randomUUID when available', () => {
  const provider = {randomUUID() { assert.equal(this, provider); return 'native-id'; }};
  assert.equal(randomID(provider), 'native-id');
});

test('LAN HTTP fallback produces valid cryptographic UUID v4 IDs', () => {
  const provider = {getRandomValues: webcrypto.getRandomValues.bind(webcrypto)};
  const ids = new Set();
  for (let i = 0; i < 100; i++) {
    const id = randomID(provider);
    assert.match(id, uuidV4);
    assert(!ids.has(id));
    ids.add(id);
  }
  assert.equal(randomID({randomUUID: null, getRandomValues: bytes => bytes.fill(255)}), 'ffffffff-ffff-4fff-bfff-ffffffffffff');
});

test('missing random facilities fail clearly instead of using Math.random', () => {
  assert.throws(() => randomID(null), /Secure random generation is unavailable/);
  assert.throws(() => randomID({}), /supported browser or HTTPS/);
});

test('host registration and other POSTs work without crypto.randomUUID', async () => {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, 'crypto');
  Object.defineProperty(globalThis, 'crypto', {configurable: true, value: {getRandomValues: webcrypto.getRandomValues.bind(webcrypto)}});
  try {
    const requests = [];
    const api = new API('/', async (url, init) => {
      requests.push({url, init});
      return {ok: true, status: 201, text: async () => '{"id":"registered"}'};
    });
    api.csrf = 'csrf-token';
    const body = {id: 'bridge', endpoint: 'ws://192.0.2.1/ahp'};
    assert.deepEqual(await api.request('hosts', 'POST', body), {id: 'registered'});
    await api.request('hosts/bridge/connect', 'POST', {});
    await api.request('hosts/bridge/sessions', 'POST', {}, 'explicit-key');
    assert.match(requests[0].init.headers['Idempotency-Key'], uuidV4);
    assert.match(requests[1].init.headers['Idempotency-Key'], uuidV4);
    assert.notEqual(requests[0].init.headers['Idempotency-Key'], requests[1].init.headers['Idempotency-Key']);
    assert.equal(requests[2].init.headers['Idempotency-Key'], 'explicit-key');
    assert.equal(requests[0].init.headers['X-CSRF-Token'], 'csrf-token');
    assert.deepEqual(JSON.parse(requests[0].init.body), body);
    assert(!requests[0].url.includes('Idempotency'));
  } finally {
    if (descriptor) Object.defineProperty(globalThis, 'crypto', descriptor);
    else delete globalThis.crypto;
  }
});
