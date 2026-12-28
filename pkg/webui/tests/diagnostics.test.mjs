import test from 'node:test';
import assert from 'node:assert/strict';
import {API, APIError} from '../static/js/core.js';

test('API failures surface safe validation reason and correlated request ID', async () => {
  const api = new API('/', async () => ({
    ok: false,
    status: 400,
    text: async () => JSON.stringify({error: {
      code: 'invalid_request',
      reason: 'insecure_upstream_disabled',
      message: 'Remote ws:// requires --allow-insecure-upstream.',
      requestId: 'request-123'
    }})
  }));
  await assert.rejects(api.request('hosts'), error => {
    assert(error instanceof APIError);
    assert.equal(error.status, 400);
    assert.equal(error.code, 'invalid_request');
    assert.equal(error.reason, 'insecure_upstream_disabled');
    assert.equal(error.requestId, 'request-123');
    assert.match(error.message, /--allow-insecure-upstream/);
    assert.match(error.message, /\(request request-123\)/);
    return true;
  });
});

test('legacy error envelopes remain supported without request IDs', async () => {
  const api = new API('/', async () => ({ok: false, status: 503, text: async () => '{"error":{"message":"Unavailable"}}'}));
  await assert.rejects(api.request('hosts'), error => error.message === 'Unavailable' && error.requestId === '');
});
