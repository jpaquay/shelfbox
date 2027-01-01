package web

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestServiceWorkerClearUserCacheRepliesOnRejectionR85(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const swSource = fs.readFileSync('sw.js', 'utf8');
const swListeners = new Map();
const waitedPromises = [];
const posted = [];

const swCtx = {
  self: {
    location: { origin: 'https://shelfbox.test' },
    addEventListener(type, fn) { swListeners.set(type, fn); },
    skipWaiting: async () => {},
    clients: { claim: async () => {} },
  },
  caches: {
    async keys() { throw new Error('storage unavailable'); },
    async delete() { return true; },
    async open() { throw new Error('storage unavailable'); },
  },
  URL,
  Response,
  Request,
  AbortController,
  setTimeout,
  clearTimeout,
  fetch: async () => new Response('ok', { status: 200 }),
};
vm.runInNewContext(swSource, swCtx, { filename: 'sw.js' });

swListeners.get('message')({
  data: { type: 'CLEAR_USER_CACHE' },
  ports: [{ postMessage(msg) { posted.push(msg); } }],
  waitUntil(p) { waitedPromises.push(p); },
});

assert.equal(waitedPromises.length, 1, 'CLEAR_USER_CACHE must pass promise to waitUntil');
await Promise.all(waitedPromises);
assert.equal(posted.length, 1, 'CLEAR_USER_CACHE must reply once when cache deletion rejects');
assert.equal(posted[0].ok, false, 'CLEAR_USER_CACHE must reply { ok: false } when cache deletion rejects');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node sw CLEAR_USER_CACHE rejection test failed: %v\n%s", err, out.String())
	}
}

func TestImportQueueFlushBreaksOn429RateLimitR85(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue } from './import_queue.js';

const mem = new Map();
const storage = {
  getItem: (k) => (mem.has(k) ? mem.get(k) : null),
  setItem: (k, v) => { mem.set(k, String(v)); },
  removeItem: (k) => { mem.delete(k); },
};
const q = createOfflineQueue({ indexedDB: null, storage });

await q.enqueue({ csv: '9780140449136\n' }, 1, 'uid-r85');
await q.enqueue({ csv: '9780306406157\n' }, 1, 'uid-r85');
await q.enqueue({ csv: '9780201633610\n' }, 1, 'uid-r85');

let calls = 0;
const res = await q.flush({
  expectedOwnerUid: 'uid-r85',
  isOnline: () => true,
  apiFn: async () => {
    calls += 1;
    const err = new Error('Too many bulk import requests');
    err.status = 429;
    err.code = 'RATE_LIMITED';
    throw err;
  },
});

assert.equal(calls, 1, 'flush must stop immediately after 429 instead of hammering remaining batches');
assert.equal(res.flushed, 0);
assert.equal(res.remaining, 3);
const after = await q.list('uid-r85');
assert.equal(after.length, 3);
assert.equal(after[0].attempts, 1);
assert.equal(after[1].attempts, 0);
assert.equal(after[2].attempts, 0);
assert.equal(after[0].status, 'queued');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue 429 test failed: %v\n%s", err, out.String())
	}
}

func TestVoiceEnsureSessionReadyAndAuthSDKRetryGuardsR85(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

const authSrc = fs.readFileSync('auth.js', 'utf8');
assert.ok(
  authSrc.includes('firebaseModulesPromise = null;'),
  'auth.js loadFirebaseAuthSDK must clear cached promise on import failure',
);

const voiceSrc = fs.readFileSync('voice.js', 'utf8');
const idx = voiceSrc.indexOf('async function ensureSessionReady()');
assert.ok(idx >= 0, 'ensureSessionReady must exist in voice.js');
const bodySlice = voiceSrc.slice(idx, idx + 400);
assert.ok(
  bodySlice.includes('const gen = voiceStateGen;')
    && bodySlice.includes('await refreshVoiceStatus();')
    && bodySlice.includes('if (gen !== voiceStateGen)'),
  'ensureSessionReady must guard voiceStateGen across await refreshVoiceStatus()',
);
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node voice/auth guard test failed: %v\n%s", err, out.String())
	}

	// Ensure no accidental literal secret prefixes in this test file or new Go fixtures.
	if strings.Contains(script, "AIza"+"Sy") || strings.Contains(script, "gh"+"p_") || strings.Contains(script, "s"+"k-") {
		t.Fatalf("unexpected secret prefix in test script")
	}
}
